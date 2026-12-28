package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"github.com/Keita-0025/patto/apps/api/internal/call"
	"github.com/Keita-0025/patto/apps/api/internal/room"
	"github.com/Keita-0025/patto/apps/api/internal/safety"
)

const (
	maxWSMessageBytes = 128 * 1024
	wsWriteWait       = 5 * time.Second
	wsPongWait        = 60 * time.Second
	wsPingPeriod      = 25 * time.Second
	wsSendQueueSize   = 64
	callIssueTimeout  = 5 * time.Second
)

type clientConn struct {
	id       uint64
	userID   string
	remoteIP string
	ws       *websocket.Conn
	sendCh   chan []byte
	ctx      context.Context
	cancel   context.CancelFunc

	mu     sync.Mutex
	closed bool
}

func (c *clientConn) enqueue(msg []byte) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return false
	}
	select {
	case c.sendCh <- msg:
		return true
	default:
		return false
	}
}

func (c *clientConn) close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	c.closed = true
	if c.cancel != nil {
		c.cancel()
	}
	close(c.sendCh)
}

func (c *clientConn) closeAndDrop() {
	c.close()
	_ = c.ws.Close()
}

type Hub struct {
	store        *InMemoryStore
	callProvider call.Provider
	upgrader     websocket.Upgrader

	turnRateMu      sync.Mutex
	turnUserLimiter *safety.RateLimiter
	turnRoomLimiter *safety.RateLimiter

	mu                sync.RWMutex
	conns             map[string]*clientConn
	turnstileVerifier TurnstileVerifier
	nextConnID        atomic.Uint64
}

func NewHub(store *InMemoryStore, provider call.Provider) *Hub {
	return &Hub{
		store:             store,
		callProvider:      provider,
		turnUserLimiter:   safety.NewRateLimiter(defaultTurnUserRateLimit, defaultTurnRateWindow),
		turnRoomLimiter:   safety.NewRateLimiter(defaultTurnRoomRateLimit, defaultTurnRateWindow),
		conns:             make(map[string]*clientConn),
		turnstileVerifier: NewNoopTurnstileVerifier(),
		upgrader: websocket.Upgrader{
			ReadBufferSize:  4096,
			WriteBufferSize: 4096,
			CheckOrigin:     isAllowedOrigin,
		},
	}
}

func (h *Hub) SetTurnstileVerifier(v TurnstileVerifier) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if v == nil {
		h.turnstileVerifier = NewNoopTurnstileVerifier()
		return
	}
	h.turnstileVerifier = v
}

func (h *Hub) getTurnstileVerifier() TurnstileVerifier {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.turnstileVerifier
}

func (h *Hub) SetCallProvider(p call.Provider) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.callProvider = p
}

func (h *Hub) getCallProvider() call.Provider {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.callProvider
}

func (h *Hub) SetTurnRateLimiters(userLimiter, roomLimiter *safety.RateLimiter) {
	h.turnRateMu.Lock()
	defer h.turnRateMu.Unlock()
	h.turnUserLimiter = userLimiter
	h.turnRoomLimiter = roomLimiter
}

func extractRequestHost(rawHost string) string {
	host, _, err := net.SplitHostPort(rawHost)
	if err == nil {
		return strings.ToLower(host)
	}
	return strings.Trim(strings.ToLower(strings.TrimSpace(rawHost)), "[]")
}

func isAllowedOrigin(r *http.Request) bool {
	origins := r.Header.Values("Origin")
	if len(origins) == 0 {
		return true
	}
	if len(origins) > 1 {
		return false
	}
	origin := strings.TrimSpace(origins[0])
	if origin == "" {
		return true
	}
	parsed, err := url.Parse(origin)
	if err != nil {
		return false
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return false
	}
	if parsed.User != nil || parsed.Path != "" || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" {
		return false
	}
	host := strings.ToLower(parsed.Hostname())
	if host == "" {
		return false
	}
	if host == "localhost" || host == "127.0.0.1" || host == "::1" {
		return true
	}
	reqHost := extractRequestHost(r.Host)
	return reqHost != "" && host == reqHost
}

func (h *Hub) ServeWS(w http.ResponseWriter, r *http.Request) {
	ws, err := h.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}

	userID := resolveGuestUserID(r.URL.Query().Get("userId"))
	connCtx, connCancel := context.WithCancel(context.Background())
	conn := &clientConn{
		id:       h.nextConnID.Add(1),
		userID:   userID,
		remoteIP: extractClientIP(r.RemoteAddr),
		ws:       ws,
		sendCh:   make(chan []byte, wsSendQueueSize),
		ctx:      connCtx,
		cancel:   connCancel,
	}

	h.register(conn)

	go h.writeLoop(conn)
	if raw, marshalErr := marshalEnvelope(eventSessionReady, sessionReadyPayload{UserID: userID}); marshalErr == nil {
		conn.enqueue(raw)
	}

	h.readLoop(conn)
}

func (h *Hub) register(conn *clientConn) {
	var prev *clientConn
	h.store.RegisterConn(conn.userID, conn.id, func() {
		h.mu.Lock()
		prev = h.conns[conn.userID]
		h.conns[conn.userID] = conn
		h.mu.Unlock()
	}, h.sendEvent)

	if prev != nil {
		prev.closeAndDrop()
	}
}

func (h *Hub) unregister(conn *clientConn) {
	h.store.CleanupConn(conn.userID, conn.id, func() {
		h.mu.Lock()
		if current, ok := h.conns[conn.userID]; ok && current.id == conn.id {
			delete(h.conns, conn.userID)
		}
		h.mu.Unlock()
	}, h.sendEvent)

	conn.close()
}

func (h *Hub) isActiveConn(conn *clientConn) bool {
	h.mu.RLock()
	current, ok := h.conns[conn.userID]
	h.mu.RUnlock()
	return ok && current.id == conn.id
}

func (h *Hub) isConnected(userID string) bool {
	h.mu.RLock()
	_, ok := h.conns[userID]
	h.mu.RUnlock()
	return ok
}

func (h *Hub) writeLoop(conn *clientConn) {
	ticker := time.NewTicker(wsPingPeriod)
	defer func() {
		ticker.Stop()
		_ = conn.ws.Close()
	}()
	for {
		select {
		case msg, ok := <-conn.sendCh:
			_ = conn.ws.SetWriteDeadline(time.Now().Add(wsWriteWait))
			if !ok {
				_ = conn.ws.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
				return
			}
			if err := conn.ws.WriteMessage(websocket.TextMessage, msg); err != nil {
				return
			}
		case <-ticker.C:
			_ = conn.ws.SetWriteDeadline(time.Now().Add(wsWriteWait))
			if err := conn.ws.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}

func (h *Hub) readLoop(conn *clientConn) {
	defer h.unregister(conn)

	conn.ws.SetReadLimit(maxWSMessageBytes)
	_ = conn.ws.SetReadDeadline(time.Now().Add(wsPongWait))
	conn.ws.SetPongHandler(func(string) error {
		return conn.ws.SetReadDeadline(time.Now().Add(wsPongWait))
	})

	for {
		msgType, data, err := conn.ws.ReadMessage()
		if err != nil {
			return
		}
		_ = conn.ws.SetReadDeadline(time.Now().Add(wsPongWait))
		if msgType != websocket.TextMessage {
			continue
		}
		if !h.isActiveConn(conn) {
			return
		}
		h.handleRawMessage(conn, data)
	}
}

func (h *Hub) sendEvent(userID string, eventType string, payload any) {
	raw, err := marshalEnvelope(eventType, payload)
	if err != nil {
		return
	}
	h.mu.RLock()
	conn, ok := h.conns[userID]
	h.mu.RUnlock()
	if !ok {
		return
	}
	if !conn.enqueue(raw) {
		conn.closeAndDrop()
	}
}

func (h *Hub) sendError(userID string, code string, message string) {
	h.sendEvent(userID, eventError, errorPayload{
		Code:    code,
		Message: message,
	})
}

func (h *Hub) handleRawMessage(conn *clientConn, data []byte) {
	userID := conn.userID
	var env envelope
	if err := json.Unmarshal(data, &env); err != nil || env.Type == "" {
		h.sendError(userID, "invalid_json", "不正なメッセージ形式です")
		return
	}

	switch env.Type {
	case eventMatchJoin:
		h.handleMatchJoin(conn, env.Payload)
	case eventMatchCancel:
		h.handleMatchCancel(userID)
	case eventChatSend:
		h.handleChatSend(userID, env.Payload)
	case eventCallRequest:
		h.handleCallRequest(userID, env.Payload)
	case eventCallAccept:
		h.handleCallAccept(userID, env.Payload)
	case eventCallReject:
		h.handleCallReject(userID, env.Payload)
	case eventCallEnd:
		h.handleCallEnd(userID, env.Payload)
	case eventWebRTCOffer:
		h.handleWebRTCOffer(userID, env.Payload)
	case eventWebRTCAnswer:
		h.handleWebRTCAnswer(userID, env.Payload)
	case eventWebRTCICE:
		h.handleWebRTCICE(userID, env.Payload)
	case eventRoomLeave:
		h.handleRoomLeave(userID, env.Payload)
	case eventUserBlock:
		h.handleUserBlock(userID, env.Payload)
	case eventUserReport:
		h.handleUserReport(userID, env.Payload)
	default:
		h.sendError(userID, "unknown_event", "未対応のイベントです")
	}
}

func (h *Hub) handleMatchJoin(conn *clientConn, raw json.RawMessage) {
	userID := conn.userID
	var payload matchJoinPayload
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &payload); err != nil {
			h.sendError(userID, "invalid_payload", "ニックネームの形式が不正です")
			return
		}
	}

	if payload.TurnstileToken != "" && !isValidTurnstileTokenFormat(payload.TurnstileToken) {
		h.sendError(userID, "turnstile_failed", "ボット対策の確認に失敗しました")
		return
	}

	if verifier := h.getTurnstileVerifier(); verifier != nil {
		baseCtx := conn.ctx
		if baseCtx == nil {
			baseCtx = context.Background()
		}
		verifyCtx, cancel := context.WithTimeout(baseCtx, turnstileVerifyTimeout)
		verifyErr := verifier.Verify(verifyCtx, payload.TurnstileToken, conn.remoteIP)
		cancel()
		if !h.isActiveConn(conn) {
			return
		}
		if verifyErr != nil {
			h.sendError(userID, "turnstile_failed", "ボット対策の確認に失敗しました")
			return
		}
	}

	if _, err := h.store.JoinQueue(userID, payload.Nickname, h.isConnected, h.sendEvent); err != nil {
		h.sendDomainError(userID, err)
	}
}

func (h *Hub) handleMatchCancel(userID string) {
	h.store.CancelQueue(userID, h.sendEvent)
}

func (h *Hub) handleChatSend(userID string, raw json.RawMessage) {
	var payload chatSendPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		h.sendError(userID, "invalid_payload", "メッセージ形式が不正です")
		return
	}
	if _, err := h.store.ValidateChat(userID, payload.RoomID, payload.Text, h.sendEvent); err != nil {
		h.sendDomainError(userID, err)
	}
}

func (h *Hub) handleCallRequest(userID string, raw json.RawMessage) {
	var payload roomActionPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		h.sendError(userID, "invalid_payload", "通話リクエストの形式が不正です")
		return
	}
	if _, err := h.store.RequestCall(userID, payload.RoomID, h.sendEvent); err != nil {
		h.sendDomainError(userID, err)
	}
}

func (h *Hub) handleCallAccept(userID string, raw json.RawMessage) {
	var payload roomActionPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		h.sendError(userID, "invalid_payload", "通話承諾の形式が不正です")
		return
	}
	res, err := h.store.BeginAcceptCall(userID, payload.RoomID)
	if err != nil {
		h.sendDomainError(userID, err)
		return
	}

	go func() {
		provider := h.getCallProvider()
		if provider == nil {
			if h.store.AbortAcceptCall(res.RoomID, res.CallID, h.sendEvent) {
				h.sendError(userID, "call_provider_failed", "通話サーバーの準備に失敗しました")
			}
			return
		}

		if allowed, _ := h.allowTurnCredentialsPairRate(res.CallerID, res.CalleeID, res.RoomID, h.store.Now()); !allowed {
			if h.store.AbortAcceptCall(res.RoomID, res.CallID, h.sendEvent) {
				h.sendError(userID, "rate_limit_exceeded", "通話サーバーの準備回数上限に達しました")
			}
			return
		}

		ctx, cancel := context.WithTimeout(context.Background(), callIssueTimeout)
		defer cancel()

		callerCreds, errCaller := provider.IssueCredentials(ctx, res.RoomID, res.CallerID)
		calleeCreds, errCallee := provider.IssueCredentials(ctx, res.RoomID, res.CalleeID)
		if errCaller != nil || errCallee != nil ||
			call.ValidateSessionCredentials(callerCreds) != nil ||
			call.ValidateSessionCredentials(calleeCreds) != nil {
			if h.store.AbortAcceptCall(res.RoomID, res.CallID, h.sendEvent) {
				h.sendError(userID, "call_provider_failed", "通話サーバーの準備に失敗しました")
			}
			return
		}
		h.store.CompleteAcceptCall(res.RoomID, res.CallID, callerCreds, calleeCreds, h.sendEvent)
	}()
}

func (h *Hub) handleCallReject(userID string, raw json.RawMessage) {
	var payload roomActionPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		h.sendError(userID, "invalid_payload", "通話拒否の形式が不正です")
		return
	}
	if _, err := h.store.RejectCall(userID, payload.RoomID, h.sendEvent); err != nil {
		h.sendDomainError(userID, err)
	}
}

func (h *Hub) handleCallEnd(userID string, raw json.RawMessage) {
	var payload roomActionPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		h.sendError(userID, "invalid_payload", "通話終了の形式が不正です")
		return
	}
	if _, err := h.store.EndCall(userID, payload.RoomID, h.sendEvent); err != nil {
		h.sendDomainError(userID, err)
	}
}

func (h *Hub) handleWebRTCOffer(userID string, raw json.RawMessage) {
	var payload sdpPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		h.sendError(userID, "invalid_payload", "Offer の形式が不正です")
		return
	}
	roomID, peerID, err := h.store.PrepareOffer(userID, payload.RoomID, payload.SDP)
	if err != nil {
		h.sendDomainError(userID, err)
		return
	}
	h.sendEvent(peerID, eventWebRTCOffer, sdpPayload{
		RoomID: roomID,
		SDP:    payload.SDP,
	})
}

func (h *Hub) handleWebRTCAnswer(userID string, raw json.RawMessage) {
	var payload sdpPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		h.sendError(userID, "invalid_payload", "Answer の形式が不正です")
		return
	}
	roomID, peerID, err := h.store.PrepareAnswer(userID, payload.RoomID, payload.SDP)
	if err != nil {
		h.sendDomainError(userID, err)
		return
	}
	h.sendEvent(peerID, eventWebRTCAnswer, sdpPayload{
		RoomID: roomID,
		SDP:    payload.SDP,
	})
}

func (h *Hub) handleWebRTCICE(userID string, raw json.RawMessage) {
	var payload icePayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		h.sendError(userID, "invalid_payload", "ICE candidate の形式が不正です")
		return
	}
	roomID, peerID, err := h.store.PrepareICE(userID, payload.RoomID, payload.Candidate)
	if err != nil {
		h.sendDomainError(userID, err)
		return
	}
	h.sendEvent(peerID, eventWebRTCICE, icePayload{
		RoomID:        roomID,
		Candidate:     payload.Candidate,
		SDPMid:        payload.SDPMid,
		SDPMLineIndex: payload.SDPMLineIndex,
	})
}

func (h *Hub) handleRoomLeave(userID string, raw json.RawMessage) {
	var payload roomActionPayload
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &payload); err != nil {
			h.sendError(userID, "invalid_payload", "退室リクエストの形式が不正です")
			return
		}
	}
	res, ok := h.store.LeaveRoom(userID, payload.RoomID, h.sendEvent)
	if !ok {
		h.sendEvent(userID, eventRoomLeft, roomActionPayload{RoomID: payload.RoomID})
		return
	}
	h.sendEvent(userID, eventRoomLeft, roomActionPayload{RoomID: res.RoomID})
}

func (h *Hub) handleUserBlock(userID string, raw json.RawMessage) {
	var payload roomActionPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		h.sendError(userID, "invalid_payload", "ブロックリクエストの形式が不正です")
		return
	}
	res, err := h.store.BlockPeer(userID, payload.RoomID, h.sendEvent)
	if err != nil {
		h.sendDomainError(userID, err)
		return
	}
	h.sendEvent(userID, eventUserBlocked, roomActionPayload{RoomID: res.RoomID})
}

func (h *Hub) handleUserReport(userID string, raw json.RawMessage) {
	var payload userReportPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		h.sendError(userID, "invalid_payload", "通報リクエストの形式が不正です")
		return
	}
	rec, err := h.store.ReportPeer(userID, payload.RoomID, payload.Reason)
	if err != nil {
		h.sendDomainError(userID, err)
		return
	}
	h.sendEvent(userID, eventUserReported, roomActionPayload{RoomID: rec.RoomID})
}

func (h *Hub) sendDomainError(userID string, err error) {
	switch {
	case errors.Is(err, errUserBanned):
		h.sendError(userID, "banned", "利用が制限されています")
	case errors.Is(err, errNotInRoom), errors.Is(err, errRoomMismatch):
		h.sendError(userID, "not_in_room", "チャットルームに参加していません")
	case errors.Is(err, errInteractionBlock):
		h.sendError(userID, "blocked", "この相手とはやり取りできません")
	case errors.Is(err, room.ErrEmptyMessage):
		h.sendError(userID, "empty_message", "メッセージを入力してください")
	case errors.Is(err, room.ErrMessageTooLong):
		h.sendError(userID, "message_too_long", "メッセージは500文字以内で入力してください")
	case errors.Is(err, call.ErrNonRelayCandidate),
		errors.Is(err, call.ErrEmptyCandidate),
		errors.Is(err, call.ErrInvalidCandidateFormat):
		h.sendError(userID, "invalid_ice_candidate", "relay 以外の ICE candidate は拒否されました")
	case errors.Is(err, call.ErrInvalidSDP):
		h.sendError(userID, "invalid_sdp", "不正な SDP です")
	case errors.Is(err, call.ErrInvalidTransition),
		errors.Is(err, call.ErrUnauthorizedActor),
		errors.Is(err, errCallNotActive):
		h.sendError(userID, "invalid_call_state", "現在の通話状態では実行できません")
	case errors.Is(err, safety.ErrEmptyReportReason):
		h.sendError(userID, "empty_report_reason", "通報理由を入力してください")
	case errors.Is(err, safety.ErrReportReasonTooLong):
		h.sendError(userID, "report_reason_too_long", "通報理由は300文字以内で入力してください")
	default:
		h.sendError(userID, "internal_error", "処理に失敗しました")
	}
}
