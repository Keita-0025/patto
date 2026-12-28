package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-lambda-go/events"

	"github.com/Keita-0025/patto/apps/api/internal/adapter/apigw"
	"github.com/Keita-0025/patto/apps/api/internal/adapter/ddb"
	"github.com/Keita-0025/patto/apps/api/internal/adapter/turnstile"
	"github.com/Keita-0025/patto/apps/api/internal/call"
	"github.com/Keita-0025/patto/apps/api/internal/matching"
	"github.com/Keita-0025/patto/apps/api/internal/room"
	"github.com/Keita-0025/patto/apps/api/internal/safety"
)

const (
	routeConnect    = "$connect"
	routeDisconnect = "$disconnect"
	routeDefault    = "$default"

	routePathHealthz = "/healthz"
	routePathTurn    = "/api/turn-credentials"

	maxMatchAttempts  = 5
	matchQueueScanMax = 50
	maxSDPMidBytes    = 64
	maxSDPMLineIndex  = 1024
)

var (
	ErrUnknownEvent      = errors.New("lambda: unsupported event payload")
	errUserBanned        = errors.New("user is banned")
	errNotInRoom         = errors.New("user is not in active room")
	errRoomMismatch      = errors.New("room id does not match active room")
	errInteractionBlock  = errors.New("interaction blocked between participants")
	errCallNotActive     = errors.New("call signaling not allowed in current state")
	errNotifierMissing   = errors.New("apigw notifier is unavailable")
	errBodyTooLarge      = errors.New("request body exceeds size limit")
	errUnsupportedType   = errors.New("unsupported content type")
	errInvalidJSONFormat = errors.New("invalid json payload")
)

type EventNotifier interface {
	SendEvent(ctx context.Context, connectionID string, eventType string, payload any) error
}

var _ EventNotifier = (*apigw.Notifier)(nil)

type NotifierResolver func(endpoint string) (EventNotifier, error)

type HandlerConfig struct {
	Store            LambdaStore
	Turn             call.Provider
	Turnstile        turnstile.Verifier
	Notifier         EventNotifier
	NotifierResolver NotifierResolver
	AllowedOrigins   []string
	TurnUserLimiter  *safety.RateLimiter
	TurnRoomLimiter  *safety.RateLimiter
	Clock            func() time.Time
	NewID            func() string
	Logger           *slog.Logger
}

type Handler struct {
	store            LambdaStore
	turn             call.Provider
	turnstile        turnstile.Verifier
	notifier         EventNotifier
	notifierResolver NotifierResolver
	allowedOrigins   map[string]struct{}

	turnRateMu      sync.Mutex
	turnUserLimiter *safety.RateLimiter
	turnRoomLimiter *safety.RateLimiter

	clock  func() time.Time
	newID  func() string
	logger *slog.Logger
}

func NewHandlerFromApp(app *App, logger *slog.Logger) (*Handler, error) {
	if app == nil {
		return nil, fmt.Errorf("%w: app is required", ErrInvalidConfig)
	}
	store, err := newDDBLambdaStore(app.Store, app.DDBClient, app.Clock)
	if err != nil {
		return nil, err
	}
	var fixedNotifier EventNotifier
	if app.Notifier != nil {
		fixedNotifier = app.Notifier
	}
	resolver := func(endpoint string) (EventNotifier, error) {
		return app.NotifierForEndpoint(endpoint)
	}
	return NewHandler(HandlerConfig{
		Store:            store,
		Turn:             app.Turn,
		Turnstile:        app.Turnstile,
		Notifier:         fixedNotifier,
		NotifierResolver: resolver,
		AllowedOrigins:   app.Config.AllowedOrigins,
		TurnUserLimiter:  app.TurnUserLimiter,
		TurnRoomLimiter:  app.TurnRoomLimiter,
		Clock:            app.Clock,
		NewID:            generateUUIDv4,
		Logger:           logger,
	})
}

func NewHandler(cfg HandlerConfig) (*Handler, error) {
	if cfg.Store == nil {
		return nil, fmt.Errorf("%w: store is required", ErrInvalidConfig)
	}

	allowed := make(map[string]struct{}, len(cfg.AllowedOrigins))
	for _, raw := range cfg.AllowedOrigins {
		norm, err := normalizeOrigin(raw)
		if err != nil {
			return nil, fmt.Errorf("%w: %s: %w", ErrInvalidConfig, EnvAllowedOrigins, err)
		}
		allowed[norm] = struct{}{}
	}

	verifier := cfg.Turnstile
	if verifier == nil {
		verifier = turnstile.NewNoopVerifier()
	}
	userLimiter := cfg.TurnUserLimiter
	if userLimiter == nil {
		userLimiter = safety.NewRateLimiter(DefaultTurnRateLimitUser, DefaultTurnRateWindow)
	}
	roomLimiter := cfg.TurnRoomLimiter
	if roomLimiter == nil {
		roomLimiter = safety.NewRateLimiter(DefaultTurnRateLimitRoom, DefaultTurnRateWindow)
	}
	clock := cfg.Clock
	if clock == nil {
		clock = time.Now
	}
	newID := cfg.NewID
	if newID == nil {
		newID = generateUUIDv4
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.NewJSONHandler(io.Discard, nil))
	}

	return &Handler{
		store:            cfg.Store,
		turn:             cfg.Turn,
		turnstile:        verifier,
		notifier:         cfg.Notifier,
		notifierResolver: cfg.NotifierResolver,
		allowedOrigins:   allowed,
		turnUserLimiter:  userLimiter,
		turnRoomLimiter:  roomLimiter,
		clock:            clock,
		newID:            newID,
		logger:           logger,
	}, nil
}

type eventProbe struct {
	RequestContext struct {
		RouteKey string          `json:"routeKey"`
		HTTP     json.RawMessage `json:"http"`
	} `json:"requestContext"`
}

func (h *Handler) Handle(ctx context.Context, raw json.RawMessage) (any, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, ErrUnknownEvent
	}

	var probe eventProbe
	if err := json.Unmarshal(trimmed, &probe); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnknownEvent, err)
	}

	// API Gateway HTTP API v2 includes both requestContext.http and requestContext.routeKey,
	// so check requestContext.http first to avoid misrouting HTTP events as WebSocket events.
	httpMeta := bytes.TrimSpace(probe.RequestContext.HTTP)
	if len(httpMeta) > 0 && !bytes.Equal(httpMeta, []byte("null")) && httpMeta[0] == '{' {
		var httpReq events.APIGatewayV2HTTPRequest
		if err := json.Unmarshal(trimmed, &httpReq); err != nil {
			return nil, fmt.Errorf("%w: decode http v2 event: %w", ErrUnknownEvent, err)
		}
		if strings.TrimSpace(httpReq.RequestContext.HTTP.Method) == "" {
			return nil, ErrUnknownEvent
		}
		return h.HandleHTTP(ctx, httpReq), nil
	}

	if strings.TrimSpace(probe.RequestContext.RouteKey) != "" {
		var wsReq events.APIGatewayWebsocketProxyRequest
		if err := json.Unmarshal(trimmed, &wsReq); err != nil {
			return nil, fmt.Errorf("%w: decode websocket event: %w", ErrUnknownEvent, err)
		}
		return h.HandleWebSocket(ctx, wsReq), nil
	}

	return nil, ErrUnknownEvent
}

func (h *Handler) HandleWebSocket(ctx context.Context, req events.APIGatewayWebsocketProxyRequest) events.APIGatewayProxyResponse {
	switch req.RequestContext.RouteKey {
	case routeConnect:
		return h.handleWSConnect(ctx, req)
	case routeDisconnect:
		return h.handleWSDisconnect(ctx, req)
	case routeDefault:
		return h.handleWSDefault(ctx, req)
	default:
		return wsResponse(http.StatusBadRequest, "unsupported route")
	}
}

func (h *Handler) handleWSConnect(ctx context.Context, req events.APIGatewayWebsocketProxyRequest) events.APIGatewayProxyResponse {
	connID := strings.TrimSpace(req.RequestContext.ConnectionID)
	if connID == "" {
		return wsResponse(http.StatusBadRequest, "missing connection id")
	}

	if !h.validateWSConnectOrigin(req.Headers, req.MultiValueHeaders) {
		return wsResponse(http.StatusForbidden, "origin not allowed")
	}

	if len(req.MultiValueQueryStringParameters["userId"]) > 1 {
		return wsResponse(http.StatusBadRequest, "invalid userId")
	}
	var userID string
	rawUserID := strings.TrimSpace(req.QueryStringParameters["userId"])
	if rawUserID == "" && len(req.MultiValueQueryStringParameters["userId"]) == 1 {
		rawUserID = strings.TrimSpace(req.MultiValueQueryStringParameters["userId"][0])
	}
	if rawUserID == "" {
		userID = h.newID()
	} else {
		parsed, ok := parseUUIDv4(rawUserID)
		if !ok {
			return wsResponse(http.StatusBadRequest, "invalid userId")
		}
		userID = parsed
	}

	banned, err := h.store.IsUserBanned(ctx, userID)
	if err != nil {
		h.logger.Error("ws connect ban check failed", "error", err)
		return wsResponse(http.StatusInternalServerError, "internal error")
	}
	if banned {
		return wsResponse(http.StatusForbidden, "banned")
	}

	if _, putErr := h.store.PutConnection(ctx, ddb.Connection{
		ConnectionID: connID,
		UserID:       userID,
		ConnectedAt:  h.now(),
	}); putErr != nil {
		h.logger.Error("ws connect put connection failed", "error", putErr)
		return wsResponse(http.StatusInternalServerError, "internal error")
	}
	if profErr := h.store.EnsureUserProfile(ctx, userID); profErr != nil {
		_, _, _ = h.store.DeleteConnection(ctx, connID)
		h.logger.Error("ws connect ensure profile failed", "error", profErr)
		return wsResponse(http.StatusInternalServerError, "internal error")
	}

	return wsResponse(http.StatusOK, "connected")
}

func (h *Handler) handleWSDisconnect(ctx context.Context, req events.APIGatewayWebsocketProxyRequest) events.APIGatewayProxyResponse {
	connID := strings.TrimSpace(req.RequestContext.ConnectionID)
	if connID == "" {
		return wsResponse(http.StatusOK, "disconnected")
	}

	oldConn, existed, err := h.store.DeleteConnection(ctx, connID)
	if err != nil {
		h.logger.Error("ws disconnect delete connection failed", "error", err)
		return wsResponse(http.StatusInternalServerError, "internal error")
	}
	h.removeConnectionFromQueue(ctx, connID)

	if existed && oldConn.RoomID != "" {
		notifier, notifErr := h.resolveNotifier(req.RequestContext)
		if notifErr != nil {
			h.logger.Warn("ws disconnect notifier unavailable", "error", notifErr)
		}
		h.closeRoomAndNotifyPeer(ctx, notifier, oldConn, "disconnected")
	}

	return wsResponse(http.StatusOK, "disconnected")
}

func (h *Handler) handleWSDefault(ctx context.Context, req events.APIGatewayWebsocketProxyRequest) events.APIGatewayProxyResponse {
	connID := strings.TrimSpace(req.RequestContext.ConnectionID)
	if connID == "" {
		return wsResponse(http.StatusBadRequest, "missing connection id")
	}

	notifier, err := h.resolveNotifier(req.RequestContext)
	if err != nil {
		h.logger.Error("ws default resolve notifier failed", "error", err)
		return wsResponse(http.StatusInternalServerError, "internal error")
	}

	conn, err := h.store.GetConnection(ctx, connID)
	if err != nil {
		if errors.Is(err, ddb.ErrNotFound) {
			return wsResponse(http.StatusUnauthorized, "connection not found")
		}
		h.logger.Error("ws default get connection failed", "error", err)
		return wsResponse(http.StatusInternalServerError, "internal error")
	}

	body, err := decodeBoundedBody(req.Body, req.IsBase64Encoded, maxWSMessageBytes)
	if err != nil {
		if errors.Is(err, errBodyTooLarge) {
			h.sendError(ctx, notifier, connID, "payload_too_large", "メッセージサイズが上限を超えています")
			return wsResponse(http.StatusOK, "ok")
		}
		h.sendError(ctx, notifier, connID, "invalid_json", "不正なメッセージ形式です")
		return wsResponse(http.StatusOK, "ok")
	}

	var env envelope
	if unmarshalErr := json.Unmarshal(body, &env); unmarshalErr != nil || strings.TrimSpace(env.Type) == "" {
		h.sendError(ctx, notifier, connID, "invalid_json", "不正なメッセージ形式です")
		return wsResponse(http.StatusOK, "ok")
	}

	switch env.Type {
	case eventSessionInit:
		h.handleSessionInit(ctx, notifier, conn)
	case eventMatchJoin:
		h.handleMatchJoin(ctx, notifier, conn, env.Payload, strings.TrimSpace(req.RequestContext.Identity.SourceIP))
	case eventMatchCancel:
		h.handleMatchCancel(ctx, notifier, conn)
	case eventChatSend:
		h.handleChatSend(ctx, notifier, conn, env.Payload)
	case eventCallRequest:
		h.handleCallRequest(ctx, notifier, conn, env.Payload)
	case eventCallAccept:
		h.handleCallAccept(ctx, notifier, conn, env.Payload)
	case eventCallReject:
		h.handleCallReject(ctx, notifier, conn, env.Payload)
	case eventCallEnd:
		h.handleCallEnd(ctx, notifier, conn, env.Payload)
	case eventWebRTCOffer:
		h.handleWebRTCOffer(ctx, notifier, conn, env.Payload)
	case eventWebRTCAnswer:
		h.handleWebRTCAnswer(ctx, notifier, conn, env.Payload)
	case eventWebRTCICE:
		h.handleWebRTCICE(ctx, notifier, conn, env.Payload)
	case eventRoomLeave:
		h.handleRoomLeave(ctx, notifier, conn, env.Payload)
	case eventUserBlock:
		h.handleUserBlock(ctx, notifier, conn, env.Payload)
	case eventUserReport:
		h.handleUserReport(ctx, notifier, conn, env.Payload)
	default:
		h.sendError(ctx, notifier, connID, "unknown_event", "未対応のイベントです")
	}

	return wsResponse(http.StatusOK, "ok")
}

func (h *Handler) handleSessionInit(ctx context.Context, notifier EventNotifier, conn ddb.Connection) {
	banned, err := h.store.IsUserBanned(ctx, conn.UserID)
	if err != nil {
		h.sendDomainError(ctx, notifier, conn.ConnectionID, err)
		return
	}
	if banned {
		h.sendDomainError(ctx, notifier, conn.ConnectionID, errUserBanned)
		return
	}
	_, _ = h.sendEvent(ctx, notifier, conn.ConnectionID, eventSessionReady, sessionReadyPayload{UserID: conn.UserID})
}

func (h *Handler) handleMatchJoin(ctx context.Context, notifier EventNotifier, conn ddb.Connection, raw json.RawMessage, remoteIP string) {
	var payload matchJoinPayload
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &payload); err != nil {
			h.sendError(ctx, notifier, conn.ConnectionID, "invalid_payload", "ニックネームの形式が不正です")
			return
		}
	}

	banned, err := h.store.IsUserBanned(ctx, conn.UserID)
	if err != nil {
		h.sendDomainError(ctx, notifier, conn.ConnectionID, err)
		return
	}
	if banned {
		h.sendDomainError(ctx, notifier, conn.ConnectionID, errUserBanned)
		return
	}

	if payload.TurnstileToken != "" && !isValidTurnstileTokenFormat(payload.TurnstileToken) {
		h.sendError(ctx, notifier, conn.ConnectionID, "turnstile_failed", "ボット対策の確認に失敗しました")
		return
	}
	if h.turnstile != nil {
		verifyCtx, cancel := context.WithTimeout(ctx, turnstileVerifyTimeout)
		verifyErr := h.turnstile.Verify(verifyCtx, payload.TurnstileToken, remoteIP)
		cancel()
		if verifyErr != nil {
			h.sendError(ctx, notifier, conn.ConnectionID, "turnstile_failed", "ボット対策の確認に失敗しました")
			return
		}
	}

	latestConn, connErr := h.store.GetConnection(ctx, conn.ConnectionID)
	if connErr != nil {
		if errors.Is(connErr, ddb.ErrNotFound) {
			return
		}
		h.sendDomainError(ctx, notifier, conn.ConnectionID, connErr)
		return
	}
	conn = latestConn

	nickname := matching.NormalizeNickname(payload.Nickname)

	if conn.RoomID != "" {
		h.closeRoomAndNotifyPeer(ctx, notifier, conn, "left")
		conn.RoomID = ""
	}
	h.removeConnectionFromQueue(ctx, conn.ConnectionID)

	for range maxMatchAttempts {
		entries, listErr := h.store.ListRandomQueue(ctx, matchQueueScanMax)
		if listErr != nil {
			h.sendDomainError(ctx, notifier, conn.ConnectionID, listErr)
			return
		}

		retryNeeded := false
		for _, cand := range entries {
			if cand.ConnectionID == conn.ConnectionID || cand.UserID == conn.UserID {
				continue
			}

			candConn, candErr := h.store.GetConnection(ctx, cand.ConnectionID)
			if candErr != nil {
				if errors.Is(candErr, ddb.ErrNotFound) {
					_ = h.store.DequeueRandom(ctx, cand.JoinedAt, cand.ConnectionID)
					continue
				}
				h.sendDomainError(ctx, notifier, conn.ConnectionID, candErr)
				return
			}
			if candConn.UserID != cand.UserID || candConn.RoomID != "" {
				_ = h.store.DequeueRandom(ctx, cand.JoinedAt, cand.ConnectionID)
				continue
			}

			candBanned, banErr := h.store.IsUserBanned(ctx, cand.UserID)
			if banErr != nil {
				h.sendDomainError(ctx, notifier, conn.ConnectionID, banErr)
				return
			}
			if candBanned {
				_ = h.store.DequeueRandom(ctx, cand.JoinedAt, cand.ConnectionID)
				continue
			}

			blocked, blockErr := h.store.IsBlocked(ctx, conn.UserID, cand.UserID)
			if blockErr != nil {
				h.sendDomainError(ctx, notifier, conn.ConnectionID, blockErr)
				return
			}
			if blocked {
				continue
			}

			roomID := h.newID()
			roomRec, commitErr := h.store.CommitMatch(ctx, ddb.MatchCommitInput{
				RoomID:  roomID,
				Waiting: cand,
				Peer: ddb.QueueEntry{
					ConnectionID: conn.ConnectionID,
					UserID:       conn.UserID,
					Nickname:     nickname,
				},
			})
			if commitErr != nil {
				if errors.Is(commitErr, ddb.ErrMatchConflict) {
					latestSelf, selfErr := h.store.GetConnection(ctx, conn.ConnectionID)
					if selfErr != nil {
						if errors.Is(selfErr, ddb.ErrNotFound) {
							return
						}
						h.sendDomainError(ctx, notifier, conn.ConnectionID, selfErr)
						return
					}
					if latestSelf.RoomID != "" {
						return
					}
					retryNeeded = true
					break
				}
				h.sendDomainError(ctx, notifier, conn.ConnectionID, commitErr)
				return
			}

			peerGone, _ := h.sendEventInternal(ctx, notifier, roomRec.ConnA, eventMatchFound, matchFoundPayload{
				RoomID:       roomRec.RoomID,
				PeerNickname: roomRec.UserBNickname,
				IsCaller:     true,
			}, false)
			if peerGone {
				_ = h.store.CloseRoom(ctx, roomRec.RoomID)
				_ = h.store.ClearConnectionRoom(ctx, conn.ConnectionID, roomRec.RoomID)
				retryNeeded = true
				break
			}

			_, _ = h.sendEvent(ctx, notifier, roomRec.ConnB, eventMatchFound, matchFoundPayload{
				RoomID:       roomRec.RoomID,
				PeerNickname: roomRec.UserANickname,
				IsCaller:     false,
			})
			return
		}

		if !retryNeeded {
			break
		}
	}

	if _, err := h.store.EnqueueRandomIfIdle(ctx, ddb.QueueEntry{
		ConnectionID: conn.ConnectionID,
		UserID:       conn.UserID,
		Nickname:     nickname,
		JoinedAt:     h.now(),
	}); err != nil {
		if errors.Is(err, ErrConnectionNotIdle) {
			return
		}
		if !errors.Is(err, ddb.ErrAlreadyExists) {
			h.sendDomainError(ctx, notifier, conn.ConnectionID, err)
			return
		}
	}

	_, _ = h.sendEvent(ctx, notifier, conn.ConnectionID, eventMatchQueued, matchQueuedPayload{
		Nickname: nickname,
	})
}

func (h *Handler) handleMatchCancel(ctx context.Context, notifier EventNotifier, conn ddb.Connection) {
	entries, err := h.store.ListRandomQueue(ctx, 0)
	if err != nil {
		h.sendDomainError(ctx, notifier, conn.ConnectionID, err)
		return
	}

	removedAny := false
	for _, entry := range entries {
		if entry.ConnectionID != conn.ConnectionID {
			continue
		}
		removed, delErr := h.store.DequeueRandomIfPresent(ctx, entry.JoinedAt, entry.ConnectionID)
		if delErr != nil {
			h.sendDomainError(ctx, notifier, conn.ConnectionID, delErr)
			return
		}
		if removed {
			removedAny = true
		}
	}

	if removedAny {
		_, _ = h.sendEvent(ctx, notifier, conn.ConnectionID, eventMatchCancelled, struct{}{})
	}
}

type roomContext struct {
	record         ddb.RoomRecord
	selfUserID     string
	selfConnID     string
	selfNickname   string
	peerUserID     string
	peerConnID     string
	peerNickname   string
	isParticipantA bool
}

func (h *Handler) resolveActiveRoomForConn(ctx context.Context, conn ddb.Connection, roomID string) (roomContext, error) {
	banned, err := h.store.IsUserBanned(ctx, conn.UserID)
	if err != nil {
		return roomContext{}, err
	}
	if banned {
		return roomContext{}, errUserBanned
	}
	if conn.RoomID == "" {
		return roomContext{}, errNotInRoom
	}
	if roomID == "" || conn.RoomID != roomID {
		return roomContext{}, errRoomMismatch
	}

	rec, err := h.store.GetRoom(ctx, roomID)
	if err != nil {
		if errors.Is(err, ddb.ErrNotFound) {
			return roomContext{}, errNotInRoom
		}
		return roomContext{}, err
	}
	if rec.State != room.StateActive {
		return roomContext{}, errNotInRoom
	}

	rc := roomContext{
		record:     rec,
		selfUserID: conn.UserID,
		selfConnID: conn.ConnectionID,
	}
	switch {
	case rec.UserA == conn.UserID && rec.ConnA == conn.ConnectionID:
		rc.selfNickname = rec.UserANickname
		rc.peerUserID = rec.UserB
		rc.peerConnID = rec.ConnB
		rc.peerNickname = rec.UserBNickname
		rc.isParticipantA = true
	case rec.UserB == conn.UserID && rec.ConnB == conn.ConnectionID:
		rc.selfNickname = rec.UserBNickname
		rc.peerUserID = rec.UserA
		rc.peerConnID = rec.ConnA
		rc.peerNickname = rec.UserANickname
	default:
		return roomContext{}, errNotInRoom
	}

	peerBanned, err := h.store.IsUserBanned(ctx, rc.peerUserID)
	if err != nil {
		return roomContext{}, err
	}
	if peerBanned {
		return roomContext{}, errInteractionBlock
	}
	blocked, err := h.store.IsBlocked(ctx, rc.selfUserID, rc.peerUserID)
	if err != nil {
		return roomContext{}, err
	}
	if blocked {
		return roomContext{}, errInteractionBlock
	}

	return rc, nil
}

func (h *Handler) handleChatSend(ctx context.Context, notifier EventNotifier, conn ddb.Connection, raw json.RawMessage) {
	var payload chatSendPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		h.sendError(ctx, notifier, conn.ConnectionID, "invalid_payload", "メッセージ形式が不正です")
		return
	}

	rc, err := h.resolveActiveRoomForConn(ctx, conn, payload.RoomID)
	if err != nil {
		h.sendDomainError(ctx, notifier, conn.ConnectionID, err)
		return
	}

	text, err := room.ValidateChatMessage(payload.Text)
	if err != nil {
		h.sendDomainError(ctx, notifier, conn.ConnectionID, err)
		return
	}

	msgID := h.newID()
	sentAt := h.now().UTC().Format(time.RFC3339)

	peerGone, _ := h.sendEvent(ctx, notifier, rc.peerConnID, eventChatMessage, chatMessagePayload{
		RoomID:         rc.record.RoomID,
		MessageID:      msgID,
		SenderNickname: rc.selfNickname,
		Text:           text,
		SentAt:         sentAt,
		FromSelf:       false,
	})
	if peerGone {
		return
	}

	_, _ = h.sendEvent(ctx, notifier, rc.selfConnID, eventChatMessage, chatMessagePayload{
		RoomID:         rc.record.RoomID,
		MessageID:      msgID,
		SenderNickname: rc.selfNickname,
		Text:           text,
		SentAt:         sentAt,
		FromSelf:       true,
	})
}

func (h *Handler) handleCallRequest(ctx context.Context, notifier EventNotifier, conn ddb.Connection, raw json.RawMessage) {
	var payload roomActionPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		h.sendError(ctx, notifier, conn.ConnectionID, "invalid_payload", "通話リクエストの形式が不正です")
		return
	}

	rc, err := h.resolveActiveRoomForConn(ctx, conn, payload.RoomID)
	if err != nil {
		h.sendDomainError(ctx, notifier, conn.ConnectionID, err)
		return
	}

	sess, err := h.store.GetCallSession(ctx, rc.record.RoomID)
	if err != nil {
		h.sendDomainError(ctx, notifier, conn.ConnectionID, err)
		return
	}
	next, err := sess.Request(rc.selfUserID, rc.peerUserID)
	if err != nil {
		h.sendDomainError(ctx, notifier, conn.ConnectionID, err)
		return
	}
	if saveErr := h.store.SaveCallSession(ctx, rc.record.RoomID, sess, next); saveErr != nil {
		h.sendDomainError(ctx, notifier, conn.ConnectionID, saveErr)
		return
	}

	selfGone, _ := h.sendEvent(ctx, notifier, rc.selfConnID, eventCallRinging, roomActionPayload{RoomID: rc.record.RoomID})
	if selfGone {
		return
	}
	_, _ = h.sendEvent(ctx, notifier, rc.peerConnID, eventCallIncoming, callIncomingPayload{
		RoomID:       rc.record.RoomID,
		FromNickname: rc.selfNickname,
	})
}

func (h *Handler) handleCallAccept(ctx context.Context, notifier EventNotifier, conn ddb.Connection, raw json.RawMessage) {
	var payload roomActionPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		h.sendError(ctx, notifier, conn.ConnectionID, "invalid_payload", "通話承諾の形式が不正です")
		return
	}

	rc, err := h.resolveActiveRoomForConn(ctx, conn, payload.RoomID)
	if err != nil {
		h.sendDomainError(ctx, notifier, conn.ConnectionID, err)
		return
	}

	sess, err := h.store.GetCallSession(ctx, rc.record.RoomID)
	if err != nil {
		h.sendDomainError(ctx, notifier, conn.ConnectionID, err)
		return
	}
	provisioning, err := sess.BeginAccept(rc.selfUserID)
	if err != nil {
		h.sendDomainError(ctx, notifier, conn.ConnectionID, err)
		return
	}
	if saveErr := h.store.SaveCallSession(ctx, rc.record.RoomID, sess, provisioning); saveErr != nil {
		h.sendDomainError(ctx, notifier, conn.ConnectionID, saveErr)
		return
	}

	abortProvisioning := func(notify bool, errCode string, errMsg string) {
		aborted, abortErr := provisioning.AbortProvisioning(provisioning.CallID)
		if abortErr != nil {
			return
		}
		if saveErr := h.store.SaveCallSession(ctx, rc.record.RoomID, provisioning, aborted); saveErr != nil {
			return
		}
		if !notify {
			return
		}
		ended := callEndedPayload{RoomID: rc.record.RoomID, Reason: "failed"}
		_, _ = h.sendEvent(ctx, notifier, rc.peerConnID, eventCallEnded, ended)
		_, _ = h.sendEvent(ctx, notifier, rc.selfConnID, eventCallEnded, ended)
		if errCode != "" {
			h.sendError(ctx, notifier, rc.selfConnID, errCode, errMsg)
		}
	}

	if h.turn == nil {
		abortProvisioning(true, "call_provider_failed", "通話サーバーの準備に失敗しました")
		return
	}

	if allowed, _ := h.allowTurnCredentialsPairRate(provisioning.CallerID, provisioning.CalleeID, rc.record.RoomID, h.now()); !allowed {
		abortProvisioning(true, "rate_limit_exceeded", "通話サーバーの準備回数上限に達しました")
		return
	}

	issueCtx, cancel := context.WithTimeout(ctx, callIssueTimeout)
	defer cancel()

	callerCreds, errCaller := h.turn.IssueCredentials(issueCtx, rc.record.RoomID, provisioning.CallerID)
	calleeCreds, errCallee := h.turn.IssueCredentials(issueCtx, rc.record.RoomID, provisioning.CalleeID)
	if errCaller != nil || errCallee != nil ||
		call.ValidateSessionCredentials(callerCreds) != nil ||
		call.ValidateSessionCredentials(calleeCreds) != nil {
		abortProvisioning(true, "call_provider_failed", "通話サーバーの準備に失敗しました")
		return
	}

	if !h.verifyRoomAndConnectionsAlive(ctx, rc) {
		abortProvisioning(false, "", "")
		return
	}

	completed, err := provisioning.CompleteAccept(provisioning.CallID)
	if err != nil {
		abortProvisioning(true, "call_provider_failed", "通話サーバーの準備に失敗しました")
		return
	}
	if saveErr := h.store.SaveCallSession(ctx, rc.record.RoomID, provisioning, completed); saveErr != nil {
		if errors.Is(saveErr, ErrCallStateConflict) {
			return
		}
		h.logger.Error("save completed call session failed", "error", saveErr)
		abortProvisioning(true, "call_provider_failed", "通話サーバーの準備に失敗しました")
		return
	}

	callerConnID := rc.peerConnID
	calleeConnID := rc.selfConnID
	if completed.CallerID == rc.selfUserID {
		callerConnID = rc.selfConnID
		calleeConnID = rc.peerConnID
	}

	callerGone, _ := h.sendEvent(ctx, notifier, callerConnID, eventCallReady, callReadyPayload{
		RoomID:     rc.record.RoomID,
		ICEServers: callerCreds.ICEServers,
		TTLSeconds: callerCreds.TTLSeconds,
		IsCaller:   true,
	})
	if callerGone {
		return
	}

	_, _ = h.sendEvent(ctx, notifier, calleeConnID, eventCallReady, callReadyPayload{
		RoomID:     rc.record.RoomID,
		ICEServers: calleeCreds.ICEServers,
		TTLSeconds: calleeCreds.TTLSeconds,
		IsCaller:   false,
	})
}

func (h *Handler) verifyRoomAndConnectionsAlive(ctx context.Context, rc roomContext) bool {
	latestSelf, err := h.store.GetConnection(ctx, rc.selfConnID)
	if err != nil || latestSelf.UserID != rc.selfUserID || latestSelf.RoomID != rc.record.RoomID {
		return false
	}
	latestPeer, err := h.store.GetConnection(ctx, rc.peerConnID)
	if err != nil || latestPeer.UserID != rc.peerUserID || latestPeer.RoomID != rc.record.RoomID {
		return false
	}
	_, err = h.resolveActiveRoomForConn(ctx, latestSelf, rc.record.RoomID)
	return err == nil
}

func (h *Handler) handleCallReject(ctx context.Context, notifier EventNotifier, conn ddb.Connection, raw json.RawMessage) {
	var payload roomActionPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		h.sendError(ctx, notifier, conn.ConnectionID, "invalid_payload", "通話拒否の形式が不正です")
		return
	}

	rc, err := h.resolveActiveRoomForConn(ctx, conn, payload.RoomID)
	if err != nil {
		h.sendDomainError(ctx, notifier, conn.ConnectionID, err)
		return
	}

	sess, err := h.store.GetCallSession(ctx, rc.record.RoomID)
	if err != nil {
		h.sendDomainError(ctx, notifier, conn.ConnectionID, err)
		return
	}
	next, err := sess.Reject(rc.selfUserID)
	if err != nil {
		h.sendDomainError(ctx, notifier, conn.ConnectionID, err)
		return
	}
	if saveErr := h.store.SaveCallSession(ctx, rc.record.RoomID, sess, next); saveErr != nil {
		h.sendDomainError(ctx, notifier, conn.ConnectionID, saveErr)
		return
	}

	ended := callEndedPayload{RoomID: rc.record.RoomID, Reason: "rejected"}
	_, _ = h.sendEvent(ctx, notifier, rc.peerConnID, eventCallEnded, ended)
	_, _ = h.sendEvent(ctx, notifier, rc.selfConnID, eventCallEnded, ended)
}

func (h *Handler) handleCallEnd(ctx context.Context, notifier EventNotifier, conn ddb.Connection, raw json.RawMessage) {
	var payload roomActionPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		h.sendError(ctx, notifier, conn.ConnectionID, "invalid_payload", "通話終了の形式が不正です")
		return
	}

	rc, err := h.resolveActiveRoomForConn(ctx, conn, payload.RoomID)
	if err != nil {
		h.sendDomainError(ctx, notifier, conn.ConnectionID, err)
		return
	}

	sess, err := h.store.GetCallSession(ctx, rc.record.RoomID)
	if err != nil {
		h.sendDomainError(ctx, notifier, conn.ConnectionID, err)
		return
	}
	next, err := sess.End(rc.selfUserID)
	if err != nil {
		h.sendDomainError(ctx, notifier, conn.ConnectionID, err)
		return
	}
	if saveErr := h.store.SaveCallSession(ctx, rc.record.RoomID, sess, next); saveErr != nil {
		h.sendDomainError(ctx, notifier, conn.ConnectionID, saveErr)
		return
	}

	ended := callEndedPayload{RoomID: rc.record.RoomID, Reason: "ended"}
	_, _ = h.sendEvent(ctx, notifier, rc.peerConnID, eventCallEnded, ended)
	_, _ = h.sendEvent(ctx, notifier, rc.selfConnID, eventCallEnded, ended)
}

func (h *Handler) handleWebRTCOffer(ctx context.Context, notifier EventNotifier, conn ddb.Connection, raw json.RawMessage) {
	var payload sdpPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		h.sendError(ctx, notifier, conn.ConnectionID, "invalid_payload", "Offer の形式が不正です")
		return
	}
	if err := call.ValidateSDP("offer", payload.SDP); err != nil {
		h.sendDomainError(ctx, notifier, conn.ConnectionID, err)
		return
	}

	rc, err := h.resolveActiveRoomForConn(ctx, conn, payload.RoomID)
	if err != nil {
		h.sendDomainError(ctx, notifier, conn.ConnectionID, err)
		return
	}
	sess, err := h.store.GetCallSession(ctx, rc.record.RoomID)
	if err != nil {
		h.sendDomainError(ctx, notifier, conn.ConnectionID, err)
		return
	}
	if !sess.CanRelaySignaling() {
		h.sendDomainError(ctx, notifier, conn.ConnectionID, errCallNotActive)
		return
	}
	if sess.CallerID != rc.selfUserID {
		h.sendDomainError(ctx, notifier, conn.ConnectionID, call.ErrUnauthorizedActor)
		return
	}

	_, _ = h.sendEvent(ctx, notifier, rc.peerConnID, eventWebRTCOffer, sdpPayload{
		RoomID: rc.record.RoomID,
		SDP:    payload.SDP,
	})
}

func (h *Handler) handleWebRTCAnswer(ctx context.Context, notifier EventNotifier, conn ddb.Connection, raw json.RawMessage) {
	var payload sdpPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		h.sendError(ctx, notifier, conn.ConnectionID, "invalid_payload", "Answer の形式が不正です")
		return
	}
	if err := call.ValidateSDP("answer", payload.SDP); err != nil {
		h.sendDomainError(ctx, notifier, conn.ConnectionID, err)
		return
	}

	rc, err := h.resolveActiveRoomForConn(ctx, conn, payload.RoomID)
	if err != nil {
		h.sendDomainError(ctx, notifier, conn.ConnectionID, err)
		return
	}
	sess, err := h.store.GetCallSession(ctx, rc.record.RoomID)
	if err != nil {
		h.sendDomainError(ctx, notifier, conn.ConnectionID, err)
		return
	}
	if !sess.CanRelaySignaling() {
		h.sendDomainError(ctx, notifier, conn.ConnectionID, errCallNotActive)
		return
	}
	if sess.CalleeID != rc.selfUserID {
		h.sendDomainError(ctx, notifier, conn.ConnectionID, call.ErrUnauthorizedActor)
		return
	}

	next, err := sess.MarkActive()
	if err != nil {
		h.sendDomainError(ctx, notifier, conn.ConnectionID, err)
		return
	}
	if next.State != sess.State {
		if saveErr := h.store.SaveCallSession(ctx, rc.record.RoomID, sess, next); saveErr != nil {
			h.sendDomainError(ctx, notifier, conn.ConnectionID, saveErr)
			return
		}
	}

	_, _ = h.sendEvent(ctx, notifier, rc.peerConnID, eventWebRTCAnswer, sdpPayload{
		RoomID: rc.record.RoomID,
		SDP:    payload.SDP,
	})
}

func (h *Handler) handleWebRTCICE(ctx context.Context, notifier EventNotifier, conn ddb.Connection, raw json.RawMessage) {
	var payload icePayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		h.sendError(ctx, notifier, conn.ConnectionID, "invalid_payload", "ICE candidate の形式が不正です")
		return
	}
	if payload.SDPMid != nil && (len(*payload.SDPMid) > maxSDPMidBytes || !isValidHeaderToken(*payload.SDPMid)) {
		h.sendError(ctx, notifier, conn.ConnectionID, "invalid_payload", "ICE candidate の形式が不正です")
		return
	}
	if payload.SDPMLineIndex != nil && (*payload.SDPMLineIndex < 0 || *payload.SDPMLineIndex > maxSDPMLineIndex) {
		h.sendError(ctx, notifier, conn.ConnectionID, "invalid_payload", "ICE candidate の形式が不正です")
		return
	}
	if err := call.ValidateRelayCandidate(payload.Candidate); err != nil {
		h.sendDomainError(ctx, notifier, conn.ConnectionID, err)
		return
	}

	rc, err := h.resolveActiveRoomForConn(ctx, conn, payload.RoomID)
	if err != nil {
		h.sendDomainError(ctx, notifier, conn.ConnectionID, err)
		return
	}
	sess, err := h.store.GetCallSession(ctx, rc.record.RoomID)
	if err != nil {
		h.sendDomainError(ctx, notifier, conn.ConnectionID, err)
		return
	}
	if !sess.CanRelaySignaling() {
		h.sendDomainError(ctx, notifier, conn.ConnectionID, errCallNotActive)
		return
	}

	_, _ = h.sendEvent(ctx, notifier, rc.peerConnID, eventWebRTCICE, icePayload{
		RoomID:        rc.record.RoomID,
		Candidate:     payload.Candidate,
		SDPMid:        payload.SDPMid,
		SDPMLineIndex: payload.SDPMLineIndex,
	})
}

func (h *Handler) handleRoomLeave(ctx context.Context, notifier EventNotifier, conn ddb.Connection, raw json.RawMessage) {
	var payload roomActionPayload
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &payload); err != nil {
			h.sendError(ctx, notifier, conn.ConnectionID, "invalid_payload", "退室リクエストの形式が不正です")
			return
		}
	}
	if conn.RoomID == "" || (payload.RoomID != "" && payload.RoomID != conn.RoomID) {
		_, _ = h.sendEvent(ctx, notifier, conn.ConnectionID, eventRoomLeft, roomActionPayload{RoomID: payload.RoomID})
		return
	}

	leftRoomID := conn.RoomID
	h.closeRoomAndNotifyPeer(ctx, notifier, conn, "left")
	_, _ = h.sendEvent(ctx, notifier, conn.ConnectionID, eventRoomLeft, roomActionPayload{RoomID: leftRoomID})
}

func (h *Handler) handleUserBlock(ctx context.Context, notifier EventNotifier, conn ddb.Connection, raw json.RawMessage) {
	var payload roomActionPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		h.sendError(ctx, notifier, conn.ConnectionID, "invalid_payload", "ブロックリクエストの形式が不正です")
		return
	}

	rc, err := h.resolveActiveRoomForConn(ctx, conn, payload.RoomID)
	if err != nil {
		h.sendDomainError(ctx, notifier, conn.ConnectionID, err)
		return
	}
	if _, err := h.store.PutBlock(ctx, rc.selfUserID, rc.peerUserID); err != nil {
		h.sendDomainError(ctx, notifier, conn.ConnectionID, err)
		return
	}

	h.closeRoomAndNotifyPeer(ctx, notifier, conn, "left")
	_, _ = h.sendEvent(ctx, notifier, rc.selfConnID, eventUserBlocked, roomActionPayload{RoomID: rc.record.RoomID})
}

func (h *Handler) handleUserReport(ctx context.Context, notifier EventNotifier, conn ddb.Connection, raw json.RawMessage) {
	var payload userReportPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		h.sendError(ctx, notifier, conn.ConnectionID, "invalid_payload", "通報リクエストの形式が不正です")
		return
	}

	rc, err := h.resolveActiveRoomForConn(ctx, conn, payload.RoomID)
	if err != nil {
		h.sendDomainError(ctx, notifier, conn.ConnectionID, err)
		return
	}
	rec, err := safety.NewReport(safety.UserID(rc.selfUserID), safety.UserID(rc.peerUserID), rc.record.RoomID, payload.Reason, h.now())
	if err != nil {
		h.sendDomainError(ctx, notifier, conn.ConnectionID, err)
		return
	}
	if _, err := h.store.PutReport(ctx, rc.selfUserID, rc.peerUserID, rc.record.RoomID, rec.Reason); err != nil && !errors.Is(err, ddb.ErrAlreadyExists) {
		h.sendDomainError(ctx, notifier, conn.ConnectionID, err)
		return
	}

	h.closeRoomAndNotifyPeer(ctx, notifier, conn, "left")
	_, _ = h.sendEvent(ctx, notifier, rc.selfConnID, eventUserReported, roomActionPayload{RoomID: rc.record.RoomID})
}

func (h *Handler) HandleHTTP(ctx context.Context, req events.APIGatewayV2HTTPRequest) events.APIGatewayV2HTTPResponse {
	method := strings.ToUpper(strings.TrimSpace(req.RequestContext.HTTP.Method))
	path := normalizeHTTPPath(req.RequestContext.HTTP.Path, req.RawPath, req.RequestContext.Stage)

	switch path {
	case routePathHealthz:
		if method != http.MethodGet {
			return httpJSONResponse(http.StatusMethodNotAllowed, map[string]string{
				"Allow": http.MethodGet,
			}, httpErrorResponse{Error: "method_not_allowed"})
		}
		return httpJSONResponse(http.StatusOK, nil, map[string]string{"status": "ok"})

	case routePathTurn:
		switch method {
		case http.MethodOptions:
			return h.handleTurnCredentialsPreflight(req)
		case http.MethodPost:
			return h.handleTurnCredentialsPost(ctx, req)
		default:
			return httpJSONResponse(http.StatusMethodNotAllowed, map[string]string{
				"Allow": http.MethodPost + ", " + http.MethodOptions,
			}, httpErrorResponse{Error: "method_not_allowed"})
		}

	default:
		return httpJSONResponse(http.StatusNotFound, nil, httpErrorResponse{Error: "not_found"})
	}
}

func (h *Handler) handleTurnCredentialsPreflight(req events.APIGatewayV2HTTPRequest) events.APIGatewayV2HTTPResponse {
	if len(h.allowedOrigins) == 0 {
		return httpJSONResponse(http.StatusForbidden, nil, httpErrorResponse{Error: "origin_not_allowed"})
	}
	origin, present, valid := extractSingleOrigin(req.Headers, nil)
	if !present || !valid {
		return httpJSONResponse(http.StatusForbidden, nil, httpErrorResponse{Error: "origin_not_allowed"})
	}
	if _, allowed := h.allowedOrigins[origin]; !allowed {
		return httpJSONResponse(http.StatusForbidden, nil, httpErrorResponse{Error: "origin_not_allowed"})
	}
	return events.APIGatewayV2HTTPResponse{
		StatusCode: http.StatusNoContent,
		Headers: map[string]string{
			"Access-Control-Allow-Origin":  origin,
			"Access-Control-Allow-Methods": "POST, OPTIONS",
			"Access-Control-Allow-Headers": "Content-Type, Accept",
			"Access-Control-Max-Age":       "600",
			"Vary":                         "Origin",
			"Cache-Control":                "no-store",
			"Pragma":                       "no-cache",
		},
	}
}

func (h *Handler) handleTurnCredentialsPost(ctx context.Context, req events.APIGatewayV2HTTPRequest) events.APIGatewayV2HTTPResponse {
	corsOrigin, originAllowed := h.validateHTTPOrigin(req.Headers)
	if !originAllowed {
		return httpJSONResponse(http.StatusForbidden, nil, httpErrorResponse{Error: "origin_not_allowed"})
	}
	extraHeaders := make(map[string]string)
	if corsOrigin != "" {
		extraHeaders["Access-Control-Allow-Origin"] = corsOrigin
		extraHeaders["Vary"] = "Origin"
	}

	parsedReq, err := parseTurnCredentialsHTTPRequest(req)
	if err != nil {
		return httpJSONResponse(http.StatusBadRequest, extraHeaders, httpErrorResponse{Error: "invalid_request"})
	}

	if authErr := h.authorizeTurnCredentials(ctx, parsedReq.UserID, parsedReq.RoomID); authErr != nil {
		return httpJSONResponse(http.StatusForbidden, extraHeaders, httpErrorResponse{Error: "forbidden"})
	}

	if h.turn == nil {
		return httpJSONResponse(http.StatusBadGateway, extraHeaders, httpErrorResponse{Error: "turn_credentials_unavailable"})
	}

	if allowed, retryAfter := h.allowTurnCredentialsRate(parsedReq.UserID, parsedReq.RoomID, h.now()); !allowed {
		extraHeaders["Retry-After"] = strconv.Itoa(retryAfterSeconds(retryAfter))
		return httpJSONResponse(http.StatusTooManyRequests, extraHeaders, httpErrorResponse{Error: "rate_limit_exceeded"})
	}

	issueCtx, cancel := context.WithTimeout(ctx, callIssueTimeout)
	defer cancel()

	creds, err := h.turn.IssueCredentials(issueCtx, parsedReq.RoomID, parsedReq.UserID)
	if err != nil {
		return httpJSONResponse(http.StatusBadGateway, extraHeaders, httpErrorResponse{Error: "turn_credentials_unavailable"})
	}
	if validateErr := call.ValidateSessionCredentials(creds); validateErr != nil {
		return httpJSONResponse(http.StatusBadGateway, extraHeaders, httpErrorResponse{Error: "invalid_turn_credentials"})
	}
	if reAuthErr := h.authorizeTurnCredentials(ctx, parsedReq.UserID, parsedReq.RoomID); reAuthErr != nil {
		return httpJSONResponse(http.StatusForbidden, extraHeaders, httpErrorResponse{Error: "forbidden"})
	}

	return httpJSONResponse(http.StatusOK, extraHeaders, creds)
}

func (h *Handler) authorizeTurnCredentials(ctx context.Context, userID string, roomID string) error {
	banned, err := h.store.IsUserBanned(ctx, userID)
	if err != nil || banned {
		return errUserBanned
	}

	rec, err := h.store.GetRoom(ctx, roomID)
	if err != nil || rec.State != room.StateActive {
		return errNotInRoom
	}

	var peerID string
	switch userID {
	case rec.UserA:
		peerID = rec.UserB
	case rec.UserB:
		peerID = rec.UserA
	default:
		return errNotInRoom
	}

	connA, err := h.store.GetConnection(ctx, rec.ConnA)
	if err != nil || connA.UserID != rec.UserA || connA.RoomID != rec.RoomID {
		return errNotInRoom
	}
	connB, err := h.store.GetConnection(ctx, rec.ConnB)
	if err != nil || connB.UserID != rec.UserB || connB.RoomID != rec.RoomID {
		return errNotInRoom
	}

	peerBanned, err := h.store.IsUserBanned(ctx, peerID)
	if err != nil || peerBanned {
		return errInteractionBlock
	}
	blocked, err := h.store.IsBlocked(ctx, userID, peerID)
	if err != nil || blocked {
		return errInteractionBlock
	}

	sess, err := h.store.GetCallSession(ctx, roomID)
	if err != nil || !sess.CanRelaySignaling() {
		return errCallNotActive
	}
	return nil
}

func (h *Handler) allowTurnCredentialsRate(userID string, roomID string, now time.Time) (bool, time.Duration) {
	h.turnRateMu.Lock()
	defer h.turnRateMu.Unlock()

	userAllowed, userRetry := h.turnUserLimiter.CanAllow(userID, now)
	roomAllowed, roomRetry := h.turnRoomLimiter.CanAllow(roomID, now)
	if !userAllowed || !roomAllowed {
		return false, max(userRetry, roomRetry)
	}
	if okUser, retryUser := h.turnUserLimiter.Allow(userID, now); !okUser {
		return false, retryUser
	}
	if okRoom, retryRoom := h.turnRoomLimiter.Allow(roomID, now); !okRoom {
		return false, retryRoom
	}
	return true, 0
}

func (h *Handler) allowTurnCredentialsPairRate(callerID string, calleeID string, roomID string, now time.Time) (bool, time.Duration) {
	h.turnRateMu.Lock()
	defer h.turnRateMu.Unlock()

	callerAllowed, callerRetry := h.turnUserLimiter.CanAllow(callerID, now)
	calleeAllowed, calleeRetry := h.turnUserLimiter.CanAllow(calleeID, now)
	roomAllowed, roomRetry := h.turnRoomLimiter.CanAllowN(roomID, 2, now)
	if !callerAllowed || !calleeAllowed || !roomAllowed {
		return false, max(callerRetry, max(calleeRetry, roomRetry))
	}
	if okCaller, retryCaller := h.turnUserLimiter.Allow(callerID, now); !okCaller {
		return false, retryCaller
	}
	if okCallee, retryCallee := h.turnUserLimiter.Allow(calleeID, now); !okCallee {
		return false, retryCallee
	}
	if okRoom, retryRoom := h.turnRoomLimiter.AllowN(roomID, 2, now); !okRoom {
		return false, retryRoom
	}
	return true, 0
}

func (h *Handler) validateWSConnectOrigin(headers map[string]string, multi map[string][]string) bool {
	origin, present, valid := extractSingleOrigin(headers, multi)
	if len(h.allowedOrigins) > 0 {
		if !present || !valid {
			return false
		}
		_, allowed := h.allowedOrigins[origin]
		return allowed
	}
	if !present {
		return true
	}
	if !valid {
		return false
	}
	return isLoopbackOrigin(origin)
}

func (h *Handler) validateHTTPOrigin(headers map[string]string) (string, bool) {
	origin, present, valid := extractSingleOrigin(headers, nil)
	if len(h.allowedOrigins) > 0 {
		if !present || !valid {
			return "", false
		}
		if _, ok := h.allowedOrigins[origin]; !ok {
			return "", false
		}
		return origin, true
	}

	if !present {
		return "", true
	}
	if !valid {
		return "", false
	}
	if isLoopbackOrigin(origin) {
		return origin, true
	}
	return "", false
}

func isLoopbackOrigin(normalizedOrigin string) bool {
	parsed, err := url.Parse(normalizedOrigin)
	if err != nil {
		return false
	}
	host := strings.ToLower(parsed.Hostname())
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

func (h *Handler) resolveNotifier(rc events.APIGatewayWebsocketProxyRequestContext) (EventNotifier, error) {
	if h.notifier != nil {
		return h.notifier, nil
	}
	if h.notifierResolver == nil {
		return nil, errNotifierMissing
	}
	domain := strings.TrimSpace(rc.DomainName)
	stage := strings.TrimSpace(rc.Stage)
	if !isValidHeaderToken(domain) || strings.ContainsAny(domain, "/?#") {
		return nil, fmt.Errorf("%w: invalid domain name", errNotifierMissing)
	}
	endpoint := "https://" + domain
	if stage != "" && stage != "$default" {
		if !isValidHeaderToken(stage) || strings.ContainsAny(stage, "/?#") {
			return nil, fmt.Errorf("%w: invalid stage name", errNotifierMissing)
		}
		endpoint += "/" + stage
	}
	return h.notifierResolver(endpoint)
}

func (h *Handler) sendEvent(ctx context.Context, notifier EventNotifier, connectionID string, eventType string, payload any) (bool, error) {
	return h.sendEventInternal(ctx, notifier, connectionID, eventType, payload, true)
}

func (h *Handler) sendEventInternal(ctx context.Context, notifier EventNotifier, connectionID string, eventType string, payload any, cascadeRoomClose bool) (bool, error) {
	if notifier == nil || strings.TrimSpace(connectionID) == "" {
		return false, errNotifierMissing
	}
	err := notifier.SendEvent(ctx, connectionID, eventType, payload)
	if err != nil {
		if apigw.IsConnectionGone(err) {
			h.cleanupGoneConnection(ctx, notifier, connectionID, cascadeRoomClose)
			return true, err
		}
		h.logger.Warn("apigw send event failed", "eventType", eventType, "error", err)
		return false, err
	}
	return false, nil
}

func (h *Handler) cleanupGoneConnection(ctx context.Context, notifier EventNotifier, connectionID string, cascadeRoomClose bool) {
	oldConn, existed, err := h.store.DeleteConnection(ctx, connectionID)
	if err != nil {
		h.logger.Warn("cleanup gone connection delete failed", "error", err)
	}
	h.removeConnectionFromQueue(ctx, connectionID)
	if cascadeRoomClose && existed && oldConn.RoomID != "" {
		h.closeRoomAndNotifyPeer(ctx, notifier, oldConn, "disconnected")
	}
}

func (h *Handler) sendError(ctx context.Context, notifier EventNotifier, connectionID string, code string, message string) {
	_, _ = h.sendEvent(ctx, notifier, connectionID, eventError, errorPayload{
		Code:    code,
		Message: message,
	})
}

func (h *Handler) sendDomainError(ctx context.Context, notifier EventNotifier, connectionID string, err error) {
	switch {
	case errors.Is(err, errUserBanned):
		h.sendError(ctx, notifier, connectionID, "banned", "利用が制限されています")
	case errors.Is(err, errNotInRoom), errors.Is(err, errRoomMismatch):
		h.sendError(ctx, notifier, connectionID, "not_in_room", "チャットルームに参加していません")
	case errors.Is(err, errInteractionBlock):
		h.sendError(ctx, notifier, connectionID, "blocked", "この相手とはやり取りできません")
	case errors.Is(err, room.ErrEmptyMessage):
		h.sendError(ctx, notifier, connectionID, "empty_message", "メッセージを入力してください")
	case errors.Is(err, room.ErrMessageTooLong):
		h.sendError(ctx, notifier, connectionID, "message_too_long", "メッセージは500文字以内で入力してください")
	case errors.Is(err, call.ErrNonRelayCandidate),
		errors.Is(err, call.ErrEmptyCandidate),
		errors.Is(err, call.ErrInvalidCandidateFormat):
		h.sendError(ctx, notifier, connectionID, "invalid_ice_candidate", "relay 以外の ICE candidate は拒否されました")
	case errors.Is(err, call.ErrInvalidSDP):
		h.sendError(ctx, notifier, connectionID, "invalid_sdp", "不正な SDP です")
	case errors.Is(err, call.ErrInvalidTransition),
		errors.Is(err, call.ErrUnauthorizedActor),
		errors.Is(err, errCallNotActive),
		errors.Is(err, ErrCallStateConflict):
		h.sendError(ctx, notifier, connectionID, "invalid_call_state", "現在の通話状態では実行できません")
	case errors.Is(err, safety.ErrEmptyReportReason):
		h.sendError(ctx, notifier, connectionID, "empty_report_reason", "通報理由を入力してください")
	case errors.Is(err, safety.ErrReportReasonTooLong):
		h.sendError(ctx, notifier, connectionID, "report_reason_too_long", "通報理由は300文字以内で入力してください")
	default:
		h.logger.Error("ws handler internal error", "error", err)
		h.sendError(ctx, notifier, connectionID, "internal_error", "処理に失敗しました")
	}
}

func (h *Handler) removeConnectionFromQueue(ctx context.Context, connectionID string) {
	entries, err := h.store.ListRandomQueue(ctx, 0)
	if err != nil {
		h.logger.Warn("list queue for cleanup failed", "error", err)
		return
	}
	for _, entry := range entries {
		if entry.ConnectionID == connectionID {
			if delErr := h.store.DequeueRandom(ctx, entry.JoinedAt, entry.ConnectionID); delErr != nil {
				h.logger.Warn("dequeue during cleanup failed", "error", delErr)
			}
		}
	}
}

func (h *Handler) closeRoomAndNotifyPeer(ctx context.Context, notifier EventNotifier, conn ddb.Connection, reason string) {
	if conn.RoomID == "" {
		return
	}
	rec, err := h.store.GetRoom(ctx, conn.RoomID)
	if err != nil {
		_ = h.store.ClearConnectionRoom(ctx, conn.ConnectionID, conn.RoomID)
		return
	}
	if rec.State != room.StateActive {
		_ = h.store.ClearConnectionRoom(ctx, conn.ConnectionID, rec.RoomID)
		return
	}
	if closeErr := h.store.CloseRoom(ctx, rec.RoomID); closeErr != nil {
		if errors.Is(closeErr, ddb.ErrRoomAlreadyClosed) {
			_ = h.store.ClearConnectionRoom(ctx, conn.ConnectionID, rec.RoomID)
			return
		}
		h.logger.Warn("close room failed", "error", closeErr)
	}

	_ = h.store.ClearConnectionRoom(ctx, conn.ConnectionID, rec.RoomID)

	peerConnID := ""
	switch conn.ConnectionID {
	case rec.ConnA:
		peerConnID = rec.ConnB
	case rec.ConnB:
		peerConnID = rec.ConnA
	}
	if peerConnID == "" {
		return
	}

	_ = h.store.ClearConnectionRoom(ctx, peerConnID, rec.RoomID)
	if notifier != nil {
		_, _ = h.sendEventInternal(ctx, notifier, peerConnID, eventPeerLeft, peerLeftPayload{
			RoomID: rec.RoomID,
			Reason: reason,
		}, false)
	}
}

func (h *Handler) now() time.Time {
	return h.clock().UTC()
}

func wsResponse(status int, body string) events.APIGatewayProxyResponse {
	return events.APIGatewayProxyResponse{
		StatusCode: status,
		Body:       body,
	}
}

func httpJSONResponse(status int, extraHeaders map[string]string, payload any) events.APIGatewayV2HTTPResponse {
	body, err := json.Marshal(payload)
	if err != nil {
		status = http.StatusInternalServerError
		body = []byte(`{"error":"internal_error"}`)
	}
	headers := map[string]string{
		"Content-Type":  "application/json",
		"Cache-Control": "no-store",
		"Pragma":        "no-cache",
	}
	for k, v := range extraHeaders {
		headers[k] = v
	}
	return events.APIGatewayV2HTTPResponse{
		StatusCode: status,
		Headers:    headers,
		Body:       string(body),
	}
}

func normalizeHTTPPath(httpPath, rawPath, stage string) string {
	path := strings.TrimSpace(httpPath)
	if path == "" {
		path = strings.TrimSpace(rawPath)
	}
	if stage != "" && stage != "$default" {
		prefix := "/" + stage
		if path == prefix {
			path = "/"
		} else if strings.HasPrefix(path, prefix+"/") {
			path = strings.TrimPrefix(path, prefix)
		}
	}
	if len(path) > 1 {
		path = strings.TrimRight(path, "/")
	}
	return path
}

func lookupSingleHeaderCI(headers map[string]string, target string) (string, bool, bool) {
	var foundVal string
	count := 0
	for k, v := range headers {
		if strings.EqualFold(k, target) {
			count++
			if count == 1 {
				foundVal = v
			}
		}
	}
	if count == 0 {
		return "", false, false
	}
	if count > 1 {
		return "", true, true
	}
	return foundVal, true, false
}

func extractSingleOrigin(headers map[string]string, multi map[string][]string) (string, bool, bool) {
	if len(multi) > 0 {
		var values []string
		for k, vs := range multi {
			if strings.EqualFold(k, "origin") {
				values = append(values, vs...)
			}
		}
		if len(values) > 1 {
			return "", true, false
		}
		if len(values) == 1 {
			if strings.TrimSpace(values[0]) == "" {
				return "", false, false
			}
			norm, err := normalizeOrigin(values[0])
			if err != nil {
				return "", true, false
			}
			return norm, true, true
		}
	}
	raw, ok, ambiguous := lookupSingleHeaderCI(headers, "origin")
	if ambiguous {
		return "", true, false
	}
	if !ok || strings.TrimSpace(raw) == "" {
		return "", false, false
	}
	norm, err := normalizeOrigin(raw)
	if err != nil {
		return "", true, false
	}
	return norm, true, true
}

func decodeBoundedBody(body string, isBase64 bool, maxBytes int) ([]byte, error) {
	if !isBase64 {
		if len(body) > maxBytes {
			return nil, errBodyTooLarge
		}
		return []byte(body), nil
	}
	if base64.StdEncoding.DecodedLen(len(body)) > maxBytes+2 {
		return nil, errBodyTooLarge
	}
	decoded, err := base64.StdEncoding.DecodeString(body)
	if err != nil {
		return nil, errInvalidJSONFormat
	}
	if len(decoded) > maxBytes {
		return nil, errBodyTooLarge
	}
	return decoded, nil
}

func isAllowedJSONContentTypeHeader(headers map[string]string) bool {
	ct, ok, ambiguous := lookupSingleHeaderCI(headers, "content-type")
	if ambiguous {
		return false
	}
	if !ok || strings.TrimSpace(ct) == "" {
		return true
	}
	mediaType, _, err := mime.ParseMediaType(strings.TrimSpace(ct))
	return err == nil && strings.EqualFold(mediaType, "application/json")
}

func parseTurnCredentialsHTTPRequest(req events.APIGatewayV2HTTPRequest) (turnCredentialsRequest, error) {
	if !isAllowedJSONContentTypeHeader(req.Headers) {
		return turnCredentialsRequest{}, errUnsupportedType
	}
	rawBody, err := decodeBoundedBody(req.Body, req.IsBase64Encoded, maxTurnCredentialsBodyBytes)
	if err != nil {
		return turnCredentialsRequest{}, err
	}
	if len(bytes.TrimSpace(rawBody)) == 0 {
		return turnCredentialsRequest{}, errInvalidJSONFormat
	}

	dec := json.NewDecoder(bytes.NewReader(rawBody))
	dec.DisallowUnknownFields()

	var parsed turnCredentialsRequest
	if err := dec.Decode(&parsed); err != nil {
		return turnCredentialsRequest{}, err
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return turnCredentialsRequest{}, errInvalidJSONFormat
	}
	if !isValidRequestID(parsed.RoomID) || !isValidRequestID(parsed.UserID) {
		return turnCredentialsRequest{}, errInvalidJSONFormat
	}
	return parsed, nil
}
