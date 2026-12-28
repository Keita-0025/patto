package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	ddbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/Keita-0025/patto/apps/api/internal/adapter/apigw"
	"github.com/Keita-0025/patto/apps/api/internal/adapter/ddb"
	"github.com/Keita-0025/patto/apps/api/internal/call"
	"github.com/Keita-0025/patto/apps/api/internal/matching"
	"github.com/Keita-0025/patto/apps/api/internal/room"
	"github.com/Keita-0025/patto/apps/api/internal/safety"
)

const (
	testUUIDAlice = "11111111-1111-4111-8111-111111111111"
	testUUIDBob   = "22222222-2222-4222-8222-222222222222"
	testUUIDCarol = "33333333-3333-4333-8333-333333333333"

	validRelayCandidate = "candidate:1 1 udp 16777215 203.0.113.10 54321 typ relay raddr 0.0.0.0 rport 0"
	hostCandidate       = "candidate:1 1 udp 2122260223 192.168.1.10 54321 typ host"
	srflxCandidate      = "candidate:2 1 udp 1686052607 198.51.100.5 54322 typ srflx raddr 192.168.1.10 rport 54322"
)

type sentEvent struct {
	ConnectionID string
	EventType    string
	Payload      json.RawMessage
}

type stubEventNotifier struct {
	mu       sync.Mutex
	sent     []sentEvent
	goneConn map[string]bool
	sendErr  map[string]error
}

func newStubEventNotifier() *stubEventNotifier {
	return &stubEventNotifier{
		goneConn: make(map[string]bool),
		sendErr:  make(map[string]error),
	}
}

func (n *stubEventNotifier) SendEvent(_ context.Context, connectionID string, eventType string, payload any) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.goneConn[connectionID] {
		return fmt.Errorf("%w: gone %s", apigw.ErrConnectionGone, connectionID)
	}
	if err, ok := n.sendErr[connectionID]; ok {
		return err
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	n.sent = append(n.sent, sentEvent{
		ConnectionID: connectionID,
		EventType:    eventType,
		Payload:      raw,
	})
	return nil
}

func (n *stubEventNotifier) eventsFor(connID string) []sentEvent {
	n.mu.Lock()
	defer n.mu.Unlock()
	var out []sentEvent
	for _, ev := range n.sent {
		if ev.ConnectionID == connID {
			out = append(out, ev)
		}
	}
	return out
}

func (n *stubEventNotifier) reset() {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.sent = nil
}

type stubTurnProvider struct {
	calls atomic.Int64
	fn    func(ctx context.Context, roomID string, userID string) (call.SessionCredentials, error)
}

func (p *stubTurnProvider) IssueCredentials(ctx context.Context, roomID string, userID string) (call.SessionCredentials, error) {
	p.calls.Add(1)
	if p.fn != nil {
		return p.fn(ctx, roomID, userID)
	}
	return call.SessionCredentials{
		ICEServers: []call.ICEServer{
			{
				URLs:       []string{"turns:turn.cloudflare.com:5349?transport=tcp"},
				Username:   "u-" + userID,
				Credential: "c-" + roomID,
			},
		},
		TTLSeconds: 300,
	}, nil
}

type stubTurnstile struct {
	calls atomic.Int64
	fn    func(ctx context.Context, token string, remoteIP string) error
}

func (s *stubTurnstile) Verify(ctx context.Context, token string, remoteIP string) error {
	s.calls.Add(1)
	if s.fn != nil {
		return s.fn(ctx, token, remoteIP)
	}
	return nil
}

type stubLambdaStore struct {
	mu           sync.Mutex
	conns        map[string]ddb.Connection
	profiles     map[string]ddb.UserProfile
	queue        []ddb.QueueEntry
	rooms        map[string]ddb.RoomRecord
	callSessions map[string]call.Session
	blocks       []safety.BlockRecord
	reports      []safety.ReportRecord
	nowFn        func() time.Time

	commitConflictOnce atomic.Bool
	onBeforeDequeue    func(connID string)
	onSaveCall         func(roomID string, expected call.Session, next call.Session) error
}

func newStubLambdaStore(nowFn func() time.Time) *stubLambdaStore {
	return &stubLambdaStore{
		conns:        make(map[string]ddb.Connection),
		profiles:     make(map[string]ddb.UserProfile),
		rooms:        make(map[string]ddb.RoomRecord),
		callSessions: make(map[string]call.Session),
		nowFn:        nowFn,
	}
}

func (s *stubLambdaStore) PutConnection(_ context.Context, conn ddb.Connection) (ddb.Connection, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.conns[conn.ConnectionID] = conn
	return conn, nil
}

func (s *stubLambdaStore) GetConnection(_ context.Context, connectionID string) (ddb.Connection, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	conn, ok := s.conns[connectionID]
	if !ok {
		return ddb.Connection{}, ddb.ErrNotFound
	}
	return conn, nil
}

func (s *stubLambdaStore) DeleteConnection(_ context.Context, connectionID string) (ddb.Connection, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	old, ok := s.conns[connectionID]
	if !ok {
		return ddb.Connection{}, false, nil
	}
	delete(s.conns, connectionID)
	return old, true, nil
}

func (s *stubLambdaStore) ClearConnectionRoom(_ context.Context, connectionID string, expectedRoomID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	conn, ok := s.conns[connectionID]
	if !ok || conn.RoomID != expectedRoomID {
		return ddb.ErrNotFound
	}
	conn.RoomID = ""
	s.conns[connectionID] = conn
	return nil
}

func (s *stubLambdaStore) IsUserBanned(_ context.Context, userID string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.profiles[userID]
	if !ok || !p.Banned {
		return false, nil
	}
	if p.BanExpiresAt != nil && !s.nowFn().Before(*p.BanExpiresAt) {
		return false, nil
	}
	return true, nil
}

func (s *stubLambdaStore) EnsureUserProfile(_ context.Context, userID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.profiles[userID]; ok {
		return nil
	}
	now := s.nowFn()
	s.profiles[userID] = ddb.UserProfile{
		UserID:    userID,
		CreatedAt: now,
		UpdatedAt: now,
	}
	return nil
}

func (s *stubLambdaStore) EnqueueRandomIfIdle(_ context.Context, entry ddb.QueueEntry) (ddb.QueueEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	conn, ok := s.conns[entry.ConnectionID]
	if !ok || conn.UserID != entry.UserID || conn.RoomID != "" {
		return ddb.QueueEntry{}, ErrConnectionNotIdle
	}
	entry.Nickname = matching.NormalizeNickname(entry.Nickname)
	for _, existing := range s.queue {
		if existing.ConnectionID == entry.ConnectionID && existing.JoinedAt.Equal(entry.JoinedAt) {
			return ddb.QueueEntry{}, ddb.ErrAlreadyExists
		}
	}
	s.queue = append(s.queue, entry)
	return entry, nil
}

func (s *stubLambdaStore) DequeueRandom(_ context.Context, joinedAt time.Time, connectionID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, e := range s.queue {
		if e.ConnectionID == connectionID && e.JoinedAt.Equal(joinedAt) {
			s.queue = slices.Delete(s.queue, i, i+1)
			break
		}
	}
	return nil
}

func (s *stubLambdaStore) DequeueRandomIfPresent(_ context.Context, joinedAt time.Time, connectionID string) (bool, error) {
	s.mu.Lock()
	hook := s.onBeforeDequeue
	s.mu.Unlock()
	if hook != nil {
		hook(connectionID)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	for i, e := range s.queue {
		if e.ConnectionID == connectionID && e.JoinedAt.Equal(joinedAt) {
			s.queue = slices.Delete(s.queue, i, i+1)
			return true, nil
		}
	}
	return false, nil
}

func (s *stubLambdaStore) ListRandomQueue(_ context.Context, limit int32) ([]ddb.QueueEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]ddb.QueueEntry, len(s.queue))
	copy(out, s.queue)
	if limit > 0 && len(out) > int(limit) {
		return out[:limit], nil
	}
	return out, nil
}

func (s *stubLambdaStore) CommitMatch(_ context.Context, in ddb.MatchCommitInput) (ddb.RoomRecord, error) {
	if s.commitConflictOnce.Swap(false) {
		return ddb.RoomRecord{}, ddb.ErrMatchConflict
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	idx := -1
	for i, e := range s.queue {
		if e.ConnectionID == in.Waiting.ConnectionID && e.JoinedAt.Equal(in.Waiting.JoinedAt) && e.UserID == in.Waiting.UserID {
			idx = i
			break
		}
	}
	if idx == -1 {
		return ddb.RoomRecord{}, ddb.ErrMatchConflict
	}
	connA, okA := s.conns[in.Waiting.ConnectionID]
	connB, okB := s.conns[in.Peer.ConnectionID]
	if !okA || !okB || connA.RoomID != "" || connB.RoomID != "" {
		return ddb.RoomRecord{}, ddb.ErrMatchConflict
	}
	if _, exists := s.rooms[in.RoomID]; exists {
		return ddb.RoomRecord{}, ddb.ErrMatchConflict
	}

	s.queue = slices.Delete(s.queue, idx, idx+1)
	rec := ddb.RoomRecord{
		RoomID:        in.RoomID,
		UserA:         in.Waiting.UserID,
		UserB:         in.Peer.UserID,
		ConnA:         in.Waiting.ConnectionID,
		ConnB:         in.Peer.ConnectionID,
		UserANickname: matching.NormalizeNickname(in.Waiting.Nickname),
		UserBNickname: matching.NormalizeNickname(in.Peer.Nickname),
		State:         room.StateActive,
		CreatedAt:     s.nowFn(),
	}
	s.rooms[in.RoomID] = rec
	connA.RoomID = in.RoomID
	connB.RoomID = in.RoomID
	s.conns[in.Waiting.ConnectionID] = connA
	s.conns[in.Peer.ConnectionID] = connB
	return rec, nil
}

func (s *stubLambdaStore) GetRoom(_ context.Context, roomID string) (ddb.RoomRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.rooms[roomID]
	if !ok {
		return ddb.RoomRecord{}, ddb.ErrNotFound
	}
	return rec, nil
}

func (s *stubLambdaStore) CloseRoom(_ context.Context, roomID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.rooms[roomID]
	if !ok || rec.State != room.StateActive {
		return ddb.ErrRoomAlreadyClosed
	}
	now := s.nowFn()
	rec.State = room.StateClosed
	rec.ClosedAt = &now
	s.rooms[roomID] = rec
	return nil
}

func (s *stubLambdaStore) IsBlocked(_ context.Context, userA string, userB string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return safety.IsBlockedBetween(s.blocks, safety.UserID(userA), safety.UserID(userB)), nil
}

func (s *stubLambdaStore) PutBlock(_ context.Context, blockerID string, targetUserID string) (safety.BlockRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, err := safety.NewBlock(safety.UserID(blockerID), safety.UserID(targetUserID), s.nowFn())
	if err != nil {
		return safety.BlockRecord{}, err
	}
	s.blocks = append(s.blocks, rec)
	return rec, nil
}

func (s *stubLambdaStore) PutReport(_ context.Context, reporterID string, targetUserID string, roomID string, reason string) (safety.ReportRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, err := safety.NewReport(safety.UserID(reporterID), safety.UserID(targetUserID), roomID, reason, s.nowFn())
	if err != nil {
		return safety.ReportRecord{}, err
	}
	s.reports = append(s.reports, rec)
	return rec, nil
}

func (s *stubLambdaStore) GetCallSession(_ context.Context, roomID string) (call.Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.callSessions[roomID]
	if !ok {
		return call.NewSession(), nil
	}
	return sess, nil
}

func (s *stubLambdaStore) SaveCallSession(_ context.Context, roomID string, expected call.Session, next call.Session) error {
	s.mu.Lock()
	hook := s.onSaveCall
	s.mu.Unlock()
	if hook != nil {
		if err := hook(roomID, expected, next); err != nil {
			return err
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.callSessions[roomID]
	if !ok {
		cur = call.NewSession()
	}
	if cur.CallID != expected.CallID || cur.State != expected.State || cur.Provisioning != expected.Provisioning {
		return ErrCallStateConflict
	}
	s.callSessions[roomID] = next
	return nil
}

type testHarness struct {
	t         *testing.T
	now       time.Time
	idSeq     atomic.Int64
	store     *stubLambdaStore
	notifier  *stubEventNotifier
	turn      *stubTurnProvider
	turnstile *stubTurnstile
	handler   *Handler
}

func newTestHarness(t *testing.T, allowedOrigins []string) *testHarness {
	t.Helper()
	h := &testHarness{
		t:         t,
		now:       time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC),
		notifier:  newStubEventNotifier(),
		turn:      &stubTurnProvider{},
		turnstile: &stubTurnstile{},
	}
	h.store = newStubLambdaStore(func() time.Time { return h.now })

	handler, err := NewHandler(HandlerConfig{
		Store:          h.store,
		Turn:           h.turn,
		Turnstile:      h.turnstile,
		Notifier:       h.notifier,
		AllowedOrigins: allowedOrigins,
		Clock:          func() time.Time { return h.now },
		NewID: func() string {
			n := h.idSeq.Add(1)
			return fmt.Sprintf("00000000-0000-4000-8000-%012d", n)
		},
	})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	h.handler = handler
	return h
}

func (h *testHarness) invokeRaw(event any) (any, error) {
	h.t.Helper()
	raw, err := json.Marshal(event)
	if err != nil {
		h.t.Fatalf("marshal event: %v", err)
	}
	return h.handler.Handle(context.Background(), raw)
}

func (h *testHarness) wsConnect(connID string, userID string, origin string) events.APIGatewayProxyResponse {
	h.t.Helper()
	headers := map[string]string{}
	if origin != "" {
		headers["Origin"] = origin
	}
	query := map[string]string{}
	if userID != "" {
		query["userId"] = userID
	}
	res, err := h.invokeRaw(events.APIGatewayWebsocketProxyRequest{
		Headers:               headers,
		QueryStringParameters: query,
		RequestContext: events.APIGatewayWebsocketProxyRequestContext{
			RouteKey:     routeConnect,
			ConnectionID: connID,
			DomainName:   "ws.patto.example",
			Stage:        "dev",
		},
	})
	if err != nil {
		h.t.Fatalf("wsConnect error: %v", err)
	}
	return res.(events.APIGatewayProxyResponse)
}

func (h *testHarness) wsDisconnect(connID string) events.APIGatewayProxyResponse {
	h.t.Helper()
	res, err := h.invokeRaw(events.APIGatewayWebsocketProxyRequest{
		RequestContext: events.APIGatewayWebsocketProxyRequestContext{
			RouteKey:     routeDisconnect,
			ConnectionID: connID,
			DomainName:   "ws.patto.example",
			Stage:        "dev",
		},
	})
	if err != nil {
		h.t.Fatalf("wsDisconnect error: %v", err)
	}
	return res.(events.APIGatewayProxyResponse)
}

func (h *testHarness) wsDefault(connID string, eventType string, payload any) {
	h.t.Helper()
	rawPayload, err := json.Marshal(payload)
	if err != nil {
		h.t.Fatalf("marshal payload: %v", err)
	}
	body, err := json.Marshal(envelope{Type: eventType, Payload: rawPayload})
	if err != nil {
		h.t.Fatalf("marshal envelope: %v", err)
	}
	if res := h.wsDefaultRawBody(connID, string(body), false); res.StatusCode != http.StatusOK {
		h.t.Fatalf("wsDefault(%s) status = %d, want 200", eventType, res.StatusCode)
	}
}

func (h *testHarness) wsDefaultRawBody(connID string, body string, isBase64 bool) events.APIGatewayProxyResponse {
	h.t.Helper()
	res, err := h.invokeRaw(events.APIGatewayWebsocketProxyRequest{
		Body:            body,
		IsBase64Encoded: isBase64,
		RequestContext: events.APIGatewayWebsocketProxyRequestContext{
			RouteKey:     routeDefault,
			ConnectionID: connID,
			DomainName:   "ws.patto.example",
			Stage:        "dev",
			Identity: events.APIGatewayRequestIdentity{
				SourceIP: "203.0.113.55",
			},
		},
	})
	if err != nil {
		h.t.Fatalf("wsDefault error: %v", err)
	}
	return res.(events.APIGatewayProxyResponse)
}

func (h *testHarness) httpReq(method, path, stage, body string, headers map[string]string) events.APIGatewayV2HTTPResponse {
	h.t.Helper()
	return h.httpReqRaw(method, path, stage, body, false, headers)
}

func (h *testHarness) httpReqRaw(method, path, stage, body string, isBase64 bool, headers map[string]string) events.APIGatewayV2HTTPResponse {
	h.t.Helper()
	routeKey := method + " " + path
	res, err := h.invokeRaw(events.APIGatewayV2HTTPRequest{
		RawPath:         path,
		Headers:         headers,
		Body:            body,
		IsBase64Encoded: isBase64,
		RequestContext: events.APIGatewayV2HTTPRequestContext{
			RouteKey: routeKey,
			Stage:    stage,
			HTTP: events.APIGatewayV2HTTPRequestContextHTTPDescription{
				Method: method,
				Path:   path,
			},
		},
	})
	if err != nil {
		h.t.Fatalf("httpReq error: %v", err)
	}
	return res.(events.APIGatewayV2HTTPResponse)
}

func (h *testHarness) connectAndMatchPair(origin string) (string, string, string) {
	h.t.Helper()
	if resp := h.wsConnect("conn-a", testUUIDAlice, origin); resp.StatusCode != http.StatusOK {
		h.t.Fatalf("connect alice: %d", resp.StatusCode)
	}
	if resp := h.wsConnect("conn-b", testUUIDBob, origin); resp.StatusCode != http.StatusOK {
		h.t.Fatalf("connect bob: %d", resp.StatusCode)
	}
	h.wsDefault("conn-a", eventMatchJoin, matchJoinPayload{Nickname: "アリス"})
	h.wsDefault("conn-b", eventMatchJoin, matchJoinPayload{Nickname: "ボブ"})

	var found matchFoundPayload
	evs := h.notifier.eventsFor("conn-a")
	for _, ev := range evs {
		if ev.EventType == eventMatchFound {
			if err := json.Unmarshal(ev.Payload, &found); err != nil {
				h.t.Fatalf("unmarshal match.found: %v", err)
			}
		}
	}
	if found.RoomID == "" {
		h.t.Fatalf("expected match.found for conn-a, got %+v", evs)
	}
	return "conn-a", "conn-b", found.RoomID
}

func TestUnifiedEventRouterAndDynamicNotifierResolver(t *testing.T) {
	t.Run("routes HTTP v2 even when routeKey is populated and rejects unknown events", func(t *testing.T) {
		h := newTestHarness(t, nil)

		httpResp := h.httpReq(http.MethodGet, "/dev/healthz", "dev", "", nil)
		if httpResp.StatusCode != http.StatusOK || httpResp.Body != `{"status":"ok"}` {
			t.Fatalf("unexpected healthz response: %+v", httpResp)
		}

		for _, raw := range []string{"", "{}", `{"requestContext":{}}`, `{"requestContext":{"http":null}}`, "not-json"} {
			if _, err := h.handler.Handle(context.Background(), json.RawMessage(raw)); !errors.Is(err, ErrUnknownEvent) {
				t.Fatalf("Handle(%q) err = %v, want ErrUnknownEvent", raw, err)
			}
		}
	})

	t.Run("resolves APIGW notifier endpoint dynamically from domainName and stage", func(t *testing.T) {
		now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		store := newStubLambdaStore(func() time.Time { return now })
		notifier := newStubEventNotifier()
		var resolved []string

		handler, err := NewHandler(HandlerConfig{
			Store: store,
			NotifierResolver: func(endpoint string) (EventNotifier, error) {
				resolved = append(resolved, endpoint)
				return notifier, nil
			},
			Clock: func() time.Time { return now },
		})
		if err != nil {
			t.Fatalf("NewHandler: %v", err)
		}
		_, _ = store.PutConnection(context.Background(), ddb.Connection{ConnectionID: "c1", UserID: testUUIDAlice})

		resDev := handler.HandleWebSocket(context.Background(), events.APIGatewayWebsocketProxyRequest{
			Body: `{"type":"session.init"}`,
			RequestContext: events.APIGatewayWebsocketProxyRequestContext{
				RouteKey:     routeDefault,
				ConnectionID: "c1",
				DomainName:   "abc123.execute-api.ap-northeast-1.amazonaws.com",
				Stage:        "dev",
			},
		})
		if resDev.StatusCode != http.StatusOK {
			t.Fatalf("dev stage status = %d, want 200", resDev.StatusCode)
		}

		resDefault := handler.HandleWebSocket(context.Background(), events.APIGatewayWebsocketProxyRequest{
			Body: `{"type":"session.init"}`,
			RequestContext: events.APIGatewayWebsocketProxyRequestContext{
				RouteKey:     routeDefault,
				ConnectionID: "c1",
				DomainName:   "ws.patto.example.com",
				Stage:        "$default",
			},
		})
		if resDefault.StatusCode != http.StatusOK {
			t.Fatalf("$default stage status = %d, want 200", resDefault.StatusCode)
		}

		resBadDomain := handler.HandleWebSocket(context.Background(), events.APIGatewayWebsocketProxyRequest{
			Body: `{"type":"session.init"}`,
			RequestContext: events.APIGatewayWebsocketProxyRequestContext{
				RouteKey:     routeDefault,
				ConnectionID: "c1",
				DomainName:   "evil.example/path?q=1",
				Stage:        "dev",
			},
		})
		if resBadDomain.StatusCode != http.StatusInternalServerError {
			t.Fatalf("invalid domain status = %d, want 500", resBadDomain.StatusCode)
		}

		wantResolved := []string{
			"https://abc123.execute-api.ap-northeast-1.amazonaws.com/dev",
			"https://ws.patto.example.com",
		}
		if !slices.Equal(resolved, wantResolved) {
			t.Fatalf("resolved endpoints = %v, want %v", resolved, wantResolved)
		}
	})
}

func TestWebSocketConnectValidationOriginAndBan(t *testing.T) {
	t.Run("enforces explicit allowed origins, UUID validation, carryover, and ban", func(t *testing.T) {
		h := newTestHarness(t, []string{"https://patto.example.com"})

		if res := h.wsConnect("c-no-origin", "", ""); res.StatusCode != http.StatusForbidden {
			t.Fatalf("missing origin status = %d, want 403", res.StatusCode)
		}
		if res := h.wsConnect("c-bad-origin", "", "https://evil.example.com"); res.StatusCode != http.StatusForbidden {
			t.Fatalf("disallowed origin status = %d, want 403", res.StatusCode)
		}

		dupCaseRes := h.handler.HandleWebSocket(context.Background(), events.APIGatewayWebsocketProxyRequest{
			Headers: map[string]string{
				"Origin": "https://patto.example.com",
				"origin": "https://evil.example.com",
			},
			RequestContext: events.APIGatewayWebsocketProxyRequestContext{
				RouteKey:     routeConnect,
				ConnectionID: "c-dup-case",
			},
		})
		if dupCaseRes.StatusCode != http.StatusForbidden {
			t.Fatalf("duplicate case-insensitive origin status = %d, want 403", dupCaseRes.StatusCode)
		}

		multiRes := h.handler.HandleWebSocket(context.Background(), events.APIGatewayWebsocketProxyRequest{
			MultiValueHeaders: map[string][]string{
				"Origin": {"https://patto.example.com", "https://evil.example.com"},
			},
			RequestContext: events.APIGatewayWebsocketProxyRequestContext{
				RouteKey:     routeConnect,
				ConnectionID: "c-multi",
			},
		})
		if multiRes.StatusCode != http.StatusForbidden {
			t.Fatalf("multi origin status = %d, want 403", multiRes.StatusCode)
		}

		if res := h.wsConnect("c-bad-uuid", "not-a-uuid", "https://patto.example.com"); res.StatusCode != http.StatusBadRequest {
			t.Fatalf("invalid userId status = %d, want 400", res.StatusCode)
		}

		dupQueryRes := h.handler.HandleWebSocket(context.Background(), events.APIGatewayWebsocketProxyRequest{
			Headers: map[string]string{"Origin": "https://patto.example.com"},
			MultiValueQueryStringParameters: map[string][]string{
				"userId": {testUUIDAlice, testUUIDBob},
			},
			RequestContext: events.APIGatewayWebsocketProxyRequestContext{
				RouteKey:     routeConnect,
				ConnectionID: "c-dup-query",
			},
		})
		if dupQueryRes.StatusCode != http.StatusBadRequest {
			t.Fatalf("duplicate userId query status = %d, want 400", dupQueryRes.StatusCode)
		}

		if res := h.wsConnect("c-new", "", "https://patto.example.com"); res.StatusCode != http.StatusOK {
			t.Fatalf("new user connect status = %d, want 200", res.StatusCode)
		}
		connNew, err := h.store.GetConnection(context.Background(), "c-new")
		if err != nil || !uuidV4Pattern.MatchString(connNew.UserID) {
			t.Fatalf("unexpected generated connection: %+v err=%v", connNew, err)
		}
		if _, ok := h.store.profiles[connNew.UserID]; !ok {
			t.Fatal("expected user profile created on connect")
		}

		upperUUID := strings.ToUpper(testUUIDAlice)
		if res := h.wsConnect("c-carry", upperUUID, "https://patto.example.com"); res.StatusCode != http.StatusOK {
			t.Fatalf("carryover connect status = %d, want 200", res.StatusCode)
		}
		connCarry, _ := h.store.GetConnection(context.Background(), "c-carry")
		if connCarry.UserID != testUUIDAlice {
			t.Fatalf("carried userID = %q, want %q", connCarry.UserID, testUUIDAlice)
		}

		h.wsDefault("c-carry", eventSessionInit, struct{}{})
		evs := h.notifier.eventsFor("c-carry")
		if len(evs) != 1 || evs[0].EventType != eventSessionReady {
			t.Fatalf("expected session.ready, got %+v", evs)
		}
		var ready sessionReadyPayload
		if err := json.Unmarshal(evs[0].Payload, &ready); err != nil || ready.UserID != testUUIDAlice {
			t.Fatalf("unexpected session.ready payload: %+v err=%v", ready, err)
		}

		h.store.profiles[testUUIDBob] = ddb.UserProfile{UserID: testUUIDBob, Banned: true, BanReason: "abuse"}
		if res := h.wsConnect("c-banned", testUUIDBob, "https://patto.example.com"); res.StatusCode != http.StatusForbidden {
			t.Fatalf("banned connect status = %d, want 403", res.StatusCode)
		}
	})

	t.Run("rejects external origins and allows loopback or empty origin when PATTO_ALLOWED_ORIGINS is unset", func(t *testing.T) {
		h := newTestHarness(t, nil)

		if res := h.wsConnect("c-ext", "", "https://evil.example.com"); res.StatusCode != http.StatusForbidden {
			t.Fatalf("external origin when unset status = %d, want 403", res.StatusCode)
		}
		if res := h.wsConnect("c-local", "", "http://localhost:5173"); res.StatusCode != http.StatusOK {
			t.Fatalf("localhost origin when unset status = %d, want 200", res.StatusCode)
		}
		if res := h.wsConnect("c-empty", "", ""); res.StatusCode != http.StatusOK {
			t.Fatalf("empty origin when unset status = %d, want 200", res.StatusCode)
		}
	})
}

func TestWebSocketDisconnectQueueRoomAndGoneCleanup(t *testing.T) {
	t.Run("removes queued connection cleanly", func(t *testing.T) {
		h := newTestHarness(t, nil)
		h.wsConnect("c1", testUUIDAlice, "")
		h.wsDefault("c1", eventMatchJoin, matchJoinPayload{Nickname: "待機"})
		if len(h.store.queue) != 1 {
			t.Fatalf("queue len = %d, want 1", len(h.store.queue))
		}

		res := h.wsDisconnect("c1")
		if res.StatusCode != http.StatusOK {
			t.Fatalf("disconnect status = %d, want 200", res.StatusCode)
		}
		if len(h.store.queue) != 0 {
			t.Fatalf("expected queue cleared on disconnect, got %d", len(h.store.queue))
		}
		if _, err := h.store.GetConnection(context.Background(), "c1"); !errors.Is(err, ddb.ErrNotFound) {
			t.Fatalf("expected connection deleted, got err=%v", err)
		}
	})

	t.Run("closes room notifies peer and cleans up 410 Gone peer", func(t *testing.T) {
		h := newTestHarness(t, nil)
		connA, connB, roomID := h.connectAndMatchPair("")
		h.notifier.reset()

		h.notifier.goneConn[connB] = true
		res := h.wsDisconnect(connA)
		if res.StatusCode != http.StatusOK {
			t.Fatalf("disconnect with 410 peer status = %d, want 200", res.StatusCode)
		}

		rec, err := h.store.GetRoom(context.Background(), roomID)
		if err != nil || rec.State != room.StateClosed {
			t.Fatalf("expected room closed, got %+v err=%v", rec, err)
		}
		if _, err := h.store.GetConnection(context.Background(), connB); !errors.Is(err, ddb.ErrNotFound) {
			t.Fatalf("expected stale 410 Gone peer connection deleted, got err=%v", err)
		}
	})

	t.Run("notifies live peer with peer.left once on disconnect and prevents duplicate peer.left", func(t *testing.T) {
		h := newTestHarness(t, nil)
		connA, connB, roomID := h.connectAndMatchPair("")
		h.notifier.reset()

		if res := h.wsDisconnect(connA); res.StatusCode != http.StatusOK {
			t.Fatalf("disconnect A status = %d", res.StatusCode)
		}
		peerEvs := h.notifier.eventsFor(connB)
		if len(peerEvs) != 1 || peerEvs[0].EventType != eventPeerLeft {
			t.Fatalf("expected peer.left for %s, got %+v", connB, peerEvs)
		}
		var left peerLeftPayload
		if err := json.Unmarshal(peerEvs[0].Payload, &left); err != nil || left.RoomID != roomID || left.Reason != "disconnected" {
			t.Fatalf("unexpected peer.left payload: %+v err=%v", left, err)
		}

		if res := h.wsDisconnect(connB); res.StatusCode != http.StatusOK {
			t.Fatalf("disconnect B status = %d", res.StatusCode)
		}
		if len(h.notifier.eventsFor(connA)) != 0 {
			t.Fatalf("expected no duplicate peer.left for already closed room, got %+v", h.notifier.eventsFor(connA))
		}
	})

	t.Run("cleans up room and notifies peer when sender hits 410 Gone during chat.send", func(t *testing.T) {
		h := newTestHarness(t, nil)
		connA, connB, roomID := h.connectAndMatchPair("")
		h.notifier.reset()

		h.notifier.goneConn[connA] = true
		h.wsDefault(connA, eventChatSend, chatSendPayload{RoomID: roomID, Text: "最後のメッセージ"})

		rec, err := h.store.GetRoom(context.Background(), roomID)
		if err != nil || rec.State != room.StateClosed {
			t.Fatalf("expected room closed after sender 410 Gone, got %+v err=%v", rec, err)
		}
		if _, err := h.store.GetConnection(context.Background(), connA); !errors.Is(err, ddb.ErrNotFound) {
			t.Fatalf("expected gone sender connection removed, got err=%v", err)
		}
		peerEvs := h.notifier.eventsFor(connB)
		if len(peerEvs) != 2 || peerEvs[0].EventType != eventChatMessage || peerEvs[1].EventType != eventPeerLeft {
			t.Fatalf("expected chat.message followed by peer.left for peer, got %+v", peerEvs)
		}
	})

	t.Run("cleans up queue when match.queued hits 410 Gone", func(t *testing.T) {
		h := newTestHarness(t, nil)
		h.wsConnect("c-gone", testUUIDAlice, "")
		h.notifier.goneConn["c-gone"] = true
		h.wsDefault("c-gone", eventMatchJoin, matchJoinPayload{Nickname: "アリス"})

		if len(h.store.queue) != 0 {
			t.Fatalf("expected queue cleaned after 410 Gone on match.queued, got %d", len(h.store.queue))
		}
		if _, err := h.store.GetConnection(context.Background(), "c-gone"); !errors.Is(err, ddb.ErrNotFound) {
			t.Fatalf("expected connection deleted after 410 Gone, got err=%v", err)
		}
	})
}

func TestWebSocketMatchJoinTurnstileBlockConflictAndCancelRace(t *testing.T) {
	t.Run("turnstile failure prevents enqueue", func(t *testing.T) {
		h := newTestHarness(t, nil)
		h.turnstile.fn = func(_ context.Context, _ string, _ string) error {
			return errors.New("rejected")
		}
		h.wsConnect("c1", testUUIDAlice, "")
		h.wsDefault("c1", eventMatchJoin, matchJoinPayload{Nickname: "アリス", TurnstileToken: "bad-token"})

		if len(h.store.queue) != 0 {
			t.Fatal("user must not be queued when turnstile fails")
		}
		evs := h.notifier.eventsFor("c1")
		if len(evs) != 1 || evs[0].EventType != eventError {
			t.Fatalf("expected error event, got %+v", evs)
		}
		var ep errorPayload
		_ = json.Unmarshal(evs[0].Payload, &ep)
		if ep.Code != "turnstile_failed" {
			t.Fatalf("error code = %q, want turnstile_failed", ep.Code)
		}
	})

	t.Run("skips blocked user and matches next eligible waiter after conflict retry", func(t *testing.T) {
		h := newTestHarness(t, nil)
		h.wsConnect("c-alice", testUUIDAlice, "")
		h.wsConnect("c-bob", testUUIDBob, "")
		h.wsConnect("c-carol", testUUIDCarol, "")

		if _, err := h.store.PutBlock(context.Background(), testUUIDAlice, testUUIDBob); err != nil {
			t.Fatalf("PutBlock alice-bob: %v", err)
		}
		if _, err := h.store.PutBlock(context.Background(), testUUIDBob, testUUIDCarol); err != nil {
			t.Fatalf("PutBlock bob-carol: %v", err)
		}

		h.wsDefault("c-bob", eventMatchJoin, matchJoinPayload{Nickname: "ボブ"})
		h.now = h.now.Add(time.Second)
		h.wsDefault("c-carol", eventMatchJoin, matchJoinPayload{Nickname: "キャロル"})

		h.store.commitConflictOnce.Store(true)
		h.notifier.reset()

		h.wsDefault("c-alice", eventMatchJoin, matchJoinPayload{Nickname: "アリス"})

		var aliceFound, carolFound matchFoundPayload
		for _, ev := range h.notifier.eventsFor("c-alice") {
			if ev.EventType == eventMatchFound {
				_ = json.Unmarshal(ev.Payload, &aliceFound)
			}
		}
		for _, ev := range h.notifier.eventsFor("c-carol") {
			if ev.EventType == eventMatchFound {
				_ = json.Unmarshal(ev.Payload, &carolFound)
			}
		}
		if aliceFound.RoomID == "" || aliceFound.RoomID != carolFound.RoomID || aliceFound.PeerNickname != "キャロル" || carolFound.PeerNickname != "アリス" {
			t.Fatalf("expected Alice matched with Carol, got alice=%+v carol=%+v", aliceFound, carolFound)
		}
		if len(h.notifier.eventsFor("c-bob")) != 0 {
			t.Fatalf("blocked Bob should not receive match.found, got %+v", h.notifier.eventsFor("c-bob"))
		}
	})

	t.Run("recovers when matched waiter returns 410 Gone and supports next-match while in room", func(t *testing.T) {
		h := newTestHarness(t, nil)
		h.wsConnect("c-stale", testUUIDBob, "")
		h.wsConnect("c-carol", testUUIDCarol, "")
		h.wsConnect("c-alice", testUUIDAlice, "")

		if _, err := h.store.PutBlock(context.Background(), testUUIDBob, testUUIDCarol); err != nil {
			t.Fatalf("PutBlock: %v", err)
		}
		h.wsDefault("c-stale", eventMatchJoin, matchJoinPayload{Nickname: "幽霊"})
		h.now = h.now.Add(time.Second)
		h.wsDefault("c-carol", eventMatchJoin, matchJoinPayload{Nickname: "キャロル"})

		h.notifier.goneConn["c-stale"] = true
		h.notifier.reset()

		h.wsDefault("c-alice", eventMatchJoin, matchJoinPayload{Nickname: "アリス"})

		aliceEvs := h.notifier.eventsFor("c-alice")
		if len(aliceEvs) != 1 || aliceEvs[0].EventType != eventMatchFound {
			t.Fatalf("expected exactly one match.found without spurious peer.left, got %+v", aliceEvs)
		}
		var aliceFound matchFoundPayload
		if err := json.Unmarshal(aliceEvs[0].Payload, &aliceFound); err != nil {
			t.Fatalf("unmarshal match.found: %v", err)
		}
		if aliceFound.PeerNickname != "キャロル" {
			t.Fatalf("expected Alice recovered to match Carol, got %+v", aliceFound)
		}

		h.notifier.reset()
		h.wsDefault("c-alice", eventMatchJoin, matchJoinPayload{Nickname: "アリス2"})
		if evs := h.notifier.eventsFor("c-carol"); len(evs) != 1 || evs[0].EventType != eventPeerLeft {
			t.Fatalf("expected previous peer notified with peer.left on re-join, got %+v", evs)
		}
		if evs := h.notifier.eventsFor("c-alice"); len(evs) != 1 || evs[0].EventType != eventMatchQueued {
			t.Fatalf("expected Alice re-queued after leaving room, got %+v", evs)
		}
	})

	t.Run("does not enqueue disconnected connection when disconnect happens during turnstile check", func(t *testing.T) {
		h := newTestHarness(t, nil)
		h.wsConnect("c-race", testUUIDAlice, "")
		h.turnstile.fn = func(_ context.Context, _ string, _ string) error {
			_, _, _ = h.store.DeleteConnection(context.Background(), "c-race")
			return nil
		}
		h.wsDefault("c-race", eventMatchJoin, matchJoinPayload{Nickname: "アリス"})

		if len(h.store.queue) != 0 {
			t.Fatalf("disconnected connection must not be queued, queue=%+v", h.store.queue)
		}
	})

	t.Run("match.cancel emits match.cancelled only when deleted and preserves room on match race", func(t *testing.T) {
		h := newTestHarness(t, nil)
		h.wsConnect("c-alice", testUUIDAlice, "")
		h.wsConnect("c-bob", testUUIDBob, "")
		h.wsDefault("c-alice", eventMatchJoin, matchJoinPayload{Nickname: "アリス"})
		h.notifier.reset()

		h.wsDefault("c-alice", eventMatchCancel, struct{}{})
		evs := h.notifier.eventsFor("c-alice")
		if len(evs) != 1 || evs[0].EventType != eventMatchCancelled {
			t.Fatalf("expected match.cancelled, got %+v", evs)
		}

		h.now = h.now.Add(time.Second)
		h.wsDefault("c-alice", eventMatchJoin, matchJoinPayload{Nickname: "アリス"})
		h.notifier.reset()

		var racedRoomID string
		h.store.onBeforeDequeue = func(_ string) {
			h.store.onBeforeDequeue = nil
			entries, _ := h.store.ListRandomQueue(context.Background(), 10)
			if len(entries) == 1 {
				rec, err := h.store.CommitMatch(context.Background(), ddb.MatchCommitInput{
					RoomID:  "room-race-winner",
					Waiting: entries[0],
					Peer: ddb.QueueEntry{
						ConnectionID: "c-bob",
						UserID:       testUUIDBob,
						Nickname:     "ボブ",
					},
				})
				if err == nil {
					racedRoomID = rec.RoomID
				}
			}
		}

		h.wsDefault("c-alice", eventMatchCancel, struct{}{})
		if len(h.notifier.eventsFor("c-alice")) != 0 {
			t.Fatalf("must not emit match.cancelled when already matched, got %+v", h.notifier.eventsFor("c-alice"))
		}
		rec, err := h.store.GetRoom(context.Background(), racedRoomID)
		if err != nil || rec.State != room.StateActive {
			t.Fatalf("expected raced room preserved active, got %+v err=%v", rec, err)
		}
	})
}

func TestWebSocketChatCallSignalingLeaveBlockAndReport(t *testing.T) {
	t.Run("full chat, call reject/accept, relay-only WebRTC signaling, and report", func(t *testing.T) {
		h := newTestHarness(t, nil)
		connA, connB, roomID := h.connectAndMatchPair("")
		h.notifier.reset()

		h.wsDefault(connA, eventChatSend, chatSendPayload{RoomID: roomID, Text: "こんにちは"})
		peerMsgs := h.notifier.eventsFor(connB)
		selfMsgs := h.notifier.eventsFor(connA)
		if len(peerMsgs) != 1 || len(selfMsgs) != 1 || peerMsgs[0].EventType != eventChatMessage || selfMsgs[0].EventType != eventChatMessage {
			t.Fatalf("unexpected chat events peer=%+v self=%+v", peerMsgs, selfMsgs)
		}
		var pm, sm chatMessagePayload
		_ = json.Unmarshal(peerMsgs[0].Payload, &pm)
		_ = json.Unmarshal(selfMsgs[0].Payload, &sm)
		if pm.FromSelf || !sm.FromSelf || pm.Text != "こんにちは" || pm.MessageID != sm.MessageID {
			t.Fatalf("unexpected chat payloads peer=%+v self=%+v", pm, sm)
		}

		h.notifier.reset()
		h.wsDefault(connA, eventWebRTCICE, icePayload{RoomID: roomID, Candidate: hostCandidate})
		if evs := h.notifier.eventsFor(connA); len(evs) != 1 || evs[0].EventType != eventError {
			t.Fatalf("expected error for host ICE candidate, got %+v", evs)
		} else {
			var ep errorPayload
			_ = json.Unmarshal(evs[0].Payload, &ep)
			if ep.Code != "invalid_ice_candidate" {
				t.Fatalf("code = %q, want invalid_ice_candidate", ep.Code)
			}
		}
		if len(h.notifier.eventsFor(connB)) != 0 {
			t.Fatal("host ICE candidate must never be relayed")
		}

		badMid := "mid\r\n"
		negIdx := -1
		h.notifier.reset()
		h.wsDefault(connA, eventWebRTCICE, icePayload{RoomID: roomID, Candidate: validRelayCandidate, SDPMid: &badMid})
		h.wsDefault(connA, eventWebRTCICE, icePayload{RoomID: roomID, Candidate: validRelayCandidate, SDPMLineIndex: &negIdx})
		if len(h.notifier.eventsFor(connB)) != 0 {
			t.Fatal("ICE candidate with invalid sdpMid or negative sdpMLineIndex must not be relayed")
		}

		h.notifier.reset()
		h.wsDefault(connA, eventCallRequest, roomActionPayload{RoomID: roomID})
		if len(h.notifier.eventsFor(connA)) != 1 || h.notifier.eventsFor(connA)[0].EventType != eventCallRinging {
			t.Fatalf("expected call.ringing for caller, got %+v", h.notifier.eventsFor(connA))
		}
		if len(h.notifier.eventsFor(connB)) != 1 || h.notifier.eventsFor(connB)[0].EventType != eventCallIncoming {
			t.Fatalf("expected call.incoming for callee, got %+v", h.notifier.eventsFor(connB))
		}

		h.notifier.reset()
		h.wsDefault(connA, eventCallAccept, roomActionPayload{RoomID: roomID})
		if evs := h.notifier.eventsFor(connA); len(evs) != 1 || evs[0].EventType != eventError {
			t.Fatalf("caller self-accept must fail, got %+v", evs)
		}

		h.notifier.reset()
		h.wsDefault(connB, eventCallReject, roomActionPayload{RoomID: roomID})
		if len(h.notifier.eventsFor(connA)) != 1 || len(h.notifier.eventsFor(connB)) != 1 {
			t.Fatalf("expected call.ended(rejected) for both participants")
		}
		var rejected callEndedPayload
		_ = json.Unmarshal(h.notifier.eventsFor(connA)[0].Payload, &rejected)
		if rejected.Reason != "rejected" {
			t.Fatalf("reject reason = %q, want rejected", rejected.Reason)
		}

		h.notifier.reset()
		h.wsDefault(connA, eventCallRequest, roomActionPayload{RoomID: roomID})
		h.turn.fn = func(_ context.Context, _ string, _ string) (call.SessionCredentials, error) {
			return call.SessionCredentials{}, errors.New("upstream down")
		}
		h.notifier.reset()
		h.wsDefault(connB, eventCallAccept, roomActionPayload{RoomID: roomID})
		sessAfterFail, _ := h.store.GetCallSession(context.Background(), roomID)
		if sessAfterFail.State != call.StateEnded || sessAfterFail.Provisioning {
			t.Fatalf("expected failed accept rolled back to ended, got %+v", sessAfterFail)
		}

		h.turn.fn = nil
		h.notifier.reset()
		h.wsDefault(connA, eventCallRequest, roomActionPayload{RoomID: roomID})
		h.store.onSaveCall = func(_ string, _ call.Session, next call.Session) error {
			if next.State == call.StateConnecting {
				h.store.onSaveCall = nil
				return errors.New("transient ddb error")
			}
			return nil
		}
		h.wsDefault(connB, eventCallAccept, roomActionPayload{RoomID: roomID})
		sessAfterSaveErr, _ := h.store.GetCallSession(context.Background(), roomID)
		if sessAfterSaveErr.State != call.StateEnded || sessAfterSaveErr.Provisioning {
			t.Fatalf("expected non-conflict save error rolled back, got %+v", sessAfterSaveErr)
		}

		h.notifier.reset()
		h.wsDefault(connA, eventCallRequest, roomActionPayload{RoomID: roomID})
		h.notifier.reset()
		h.wsDefault(connB, eventCallAccept, roomActionPayload{RoomID: roomID})

		var callerReady, calleeReady callReadyPayload
		for _, ev := range h.notifier.eventsFor(connA) {
			if ev.EventType == eventCallReady {
				_ = json.Unmarshal(ev.Payload, &callerReady)
			}
		}
		for _, ev := range h.notifier.eventsFor(connB) {
			if ev.EventType == eventCallReady {
				_ = json.Unmarshal(ev.Payload, &calleeReady)
			}
		}
		if !callerReady.IsCaller || calleeReady.IsCaller || len(callerReady.ICEServers) != 1 || callerReady.TTLSeconds != 300 {
			t.Fatalf("unexpected call.ready payloads caller=%+v callee=%+v", callerReady, calleeReady)
		}

		h.notifier.reset()
		badSDP := "v=0\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111\r\na=" + srflxCandidate + "\r\n"
		h.wsDefault(connA, eventWebRTCOffer, sdpPayload{RoomID: roomID, SDP: badSDP})
		h.wsDefault(connA, eventWebRTCOffer, sdpPayload{RoomID: roomID, SDP: "v=0\r\nm=video 9 UDP/TLS/RTP/SAVPF 96\r\n"})
		h.wsDefault(connB, eventWebRTCAnswer, sdpPayload{RoomID: roomID, SDP: "v=0\r\nm=video 9 UDP/TLS/RTP/SAVPF 96\r\n"})
		h.wsDefault(connB, eventWebRTCOffer, sdpPayload{RoomID: roomID, SDP: "v=0\r\ns=patto\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111\r\n"})
		h.wsDefault(connA, eventWebRTCAnswer, sdpPayload{RoomID: roomID, SDP: "v=0\r\ns=patto\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111\r\n"})
		connBErrs := h.notifier.eventsFor(connB)
		if len(connBErrs) != 2 || connBErrs[0].EventType != eventError || connBErrs[1].EventType != eventError {
			t.Fatalf("expected video answer and role violation errors for connB, got %+v", connBErrs)
		}
		var videoAnswerErr, calleeRoleErr errorPayload
		if err := json.Unmarshal(connBErrs[0].Payload, &videoAnswerErr); err != nil {
			t.Fatalf("unmarshal video answer error: %v", err)
		}
		if err := json.Unmarshal(connBErrs[1].Payload, &calleeRoleErr); err != nil {
			t.Fatalf("unmarshal callee role error: %v", err)
		}
		if videoAnswerErr.Code != "invalid_sdp" || calleeRoleErr.Code != "invalid_call_state" {
			t.Fatalf("unexpected connB error codes: videoAnswer=%+v role=%+v", videoAnswerErr, calleeRoleErr)
		}
		connAErrs := h.notifier.eventsFor(connA)
		if len(connAErrs) != 3 {
			t.Fatalf("expected 3 errors for connA (srflx, video, caller-answer), got %+v", connAErrs)
		}
		var srflxErr, videoErr, callerRoleErr errorPayload
		if err := json.Unmarshal(connAErrs[0].Payload, &srflxErr); err != nil {
			t.Fatalf("unmarshal srflx error: %v", err)
		}
		if err := json.Unmarshal(connAErrs[1].Payload, &videoErr); err != nil {
			t.Fatalf("unmarshal video error: %v", err)
		}
		if err := json.Unmarshal(connAErrs[2].Payload, &callerRoleErr); err != nil {
			t.Fatalf("unmarshal caller role error: %v", err)
		}
		if srflxErr.Code != "invalid_ice_candidate" || videoErr.Code != "invalid_sdp" || callerRoleErr.Code != "invalid_call_state" {
			t.Fatalf("unexpected connA error codes: srflx=%+v video=%+v caller=%+v", srflxErr, videoErr, callerRoleErr)
		}

		h.notifier.reset()
		validSDP := "v=0\r\ns=patto\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111\r\na=" + validRelayCandidate + "\r\n"
		h.wsDefault(connA, eventWebRTCOffer, sdpPayload{RoomID: roomID, SDP: validSDP})
		h.wsDefault(connB, eventWebRTCAnswer, sdpPayload{RoomID: roomID, SDP: validSDP})
		sdpMid := "0"
		sdpIdx := 0
		h.wsDefault(connA, eventWebRTCICE, icePayload{
			RoomID:        roomID,
			Candidate:     validRelayCandidate,
			SDPMid:        &sdpMid,
			SDPMLineIndex: &sdpIdx,
		})

		if evs := h.notifier.eventsFor(connB); len(evs) != 2 || evs[0].EventType != eventWebRTCOffer || evs[1].EventType != eventWebRTCICE {
			t.Fatalf("expected offer + relay ice relayed to B, got %+v", evs)
		}
		if evs := h.notifier.eventsFor(connA); len(evs) != 1 || evs[0].EventType != eventWebRTCAnswer {
			t.Fatalf("expected answer relayed to A, got %+v", evs)
		}
		sessActive, _ := h.store.GetCallSession(context.Background(), roomID)
		if sessActive.State != call.StateActive {
			t.Fatalf("expected call session active after answer, got %+v", sessActive)
		}

		h.notifier.reset()
		h.wsDefault(connA, eventCallEnd, roomActionPayload{RoomID: roomID})
		if len(h.notifier.eventsFor(connA)) != 1 || len(h.notifier.eventsFor(connB)) != 1 {
			t.Fatalf("expected call.ended for both participants")
		}

		h.notifier.reset()
		h.wsDefault(connA, eventUserReport, userReportPayload{RoomID: roomID, Reason: "   "})
		if evs := h.notifier.eventsFor(connA); len(evs) != 1 || evs[0].EventType != eventError {
			t.Fatalf("expected validation error for empty report reason, got %+v", evs)
		}

		h.notifier.reset()
		h.wsDefault(connA, eventUserReport, userReportPayload{RoomID: roomID, Reason: "スパム送信"})
		if len(h.store.reports) != 1 || h.store.reports[0].Reason != "スパム送信" {
			t.Fatalf("expected report persisted, got %+v", h.store.reports)
		}
		if evs := h.notifier.eventsFor(connB); len(evs) != 1 || evs[0].EventType != eventPeerLeft {
			t.Fatalf("expected peer.left on report, got %+v", evs)
		}
		if evs := h.notifier.eventsFor(connA); len(evs) != 1 || evs[0].EventType != eventUserReported {
			t.Fatalf("expected user.reported on report, got %+v", evs)
		}
		rec, _ := h.store.GetRoom(context.Background(), roomID)
		if rec.State != room.StateClosed {
			t.Fatalf("expected room closed after report, got %+v", rec)
		}
	})

	t.Run("room.leave closes room and notifies peer.left and room.left", func(t *testing.T) {
		h := newTestHarness(t, nil)
		connA, connB, roomID := h.connectAndMatchPair("")
		h.notifier.reset()

		h.wsDefault(connA, eventRoomLeave, roomActionPayload{RoomID: roomID})
		if evs := h.notifier.eventsFor(connB); len(evs) != 1 || evs[0].EventType != eventPeerLeft {
			t.Fatalf("expected peer.left for peer, got %+v", evs)
		}
		if evs := h.notifier.eventsFor(connA); len(evs) != 1 || evs[0].EventType != eventRoomLeft {
			t.Fatalf("expected room.left for actor, got %+v", evs)
		}
		rec, _ := h.store.GetRoom(context.Background(), roomID)
		if rec.State != room.StateClosed {
			t.Fatalf("expected room closed after room.leave, got %+v", rec)
		}
	})

	t.Run("call.accept silently rolls back without call.ready when peer disconnects mid-issuance", func(t *testing.T) {
		h := newTestHarness(t, nil)
		connA, connB, roomID := h.connectAndMatchPair("")
		h.wsDefault(connA, eventCallRequest, roomActionPayload{RoomID: roomID})
		h.notifier.reset()

		h.turn.fn = func(_ context.Context, _ string, _ string) (call.SessionCredentials, error) {
			_, _, _ = h.store.DeleteConnection(context.Background(), connA)
			return call.SessionCredentials{
				ICEServers: []call.ICEServer{{URLs: []string{"turns:turn.cloudflare.com:5349?transport=tcp"}, Username: "u", Credential: "c"}},
				TTLSeconds: 300,
			}, nil
		}
		h.wsDefault(connB, eventCallAccept, roomActionPayload{RoomID: roomID})

		if len(h.notifier.eventsFor(connA)) != 0 || len(h.notifier.eventsFor(connB)) != 0 {
			t.Fatalf("expected silent rollback on disconnect mid-accept, got A=%+v B=%+v", h.notifier.eventsFor(connA), h.notifier.eventsFor(connB))
		}
		sess, _ := h.store.GetCallSession(context.Background(), roomID)
		if sess.State != call.StateEnded || sess.Provisioning {
			t.Fatalf("expected call session rolled back to ended, got %+v", sess)
		}
	})
}

func TestWebSocketUserBlockPayloadLimitAndBase64(t *testing.T) {
	h := newTestHarness(t, nil)
	connA, connB, roomID := h.connectAndMatchPair("")
	h.notifier.reset()

	oversized := strings.Repeat("a", maxWSMessageBytes+1)
	if res := h.wsDefaultRawBody(connA, oversized, false); res.StatusCode != http.StatusOK {
		t.Fatalf("oversized status = %d, want 200", res.StatusCode)
	}
	if evs := h.notifier.eventsFor(connA); len(evs) != 1 || evs[0].EventType != eventError {
		t.Fatalf("expected payload_too_large error, got %+v", evs)
	}

	h.notifier.reset()
	rawBlock, _ := json.Marshal(envelope{
		Type:    eventUserBlock,
		Payload: json.RawMessage(fmt.Sprintf(`{"roomId":%q}`, roomID)),
	})
	encoded := base64.StdEncoding.EncodeToString(rawBlock)
	if res := h.wsDefaultRawBody(connA, encoded, true); res.StatusCode != http.StatusOK {
		t.Fatalf("base64 block status = %d, want 200", res.StatusCode)
	}
	blocked, _ := h.store.IsBlocked(context.Background(), testUUIDAlice, testUUIDBob)
	if !blocked {
		t.Fatal("expected block record saved")
	}
	if evs := h.notifier.eventsFor(connB); len(evs) != 1 || evs[0].EventType != eventPeerLeft {
		t.Fatalf("expected peer.left after block, got %+v", evs)
	}
	if evs := h.notifier.eventsFor(connA); len(evs) != 1 || evs[0].EventType != eventUserBlocked {
		t.Fatalf("expected user.blocked after block, got %+v", evs)
	}
}

func TestHTTPTurnCredentialsAndPreflightAndHealthz(t *testing.T) {
	const allowedOrigin = "https://patto.example.com"
	h := newTestHarness(t, []string{allowedOrigin})

	healthRes := h.httpReq(http.MethodGet, "/healthz", "$default", "", nil)
	if healthRes.StatusCode != http.StatusOK || healthRes.Body != `{"status":"ok"}` {
		t.Fatalf("healthz = %+v", healthRes)
	}
	if res := h.httpReq(http.MethodPost, "/healthz", "$default", "", nil); res.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST /healthz status = %d, want 405", res.StatusCode)
	}
	if res := h.httpReq(http.MethodGet, "/unknown", "$default", "", nil); res.StatusCode != http.StatusNotFound {
		t.Fatalf("GET /unknown status = %d, want 404", res.StatusCode)
	}
	if res := h.httpReq(http.MethodGet, "/api/turn-credentials", "$default", "", nil); res.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET /api/turn-credentials status = %d, want 405", res.StatusCode)
	}

	optOK := h.httpReq(http.MethodOptions, "/api/turn-credentials", "$default", "", map[string]string{
		"Origin": allowedOrigin,
	})
	if optOK.StatusCode != http.StatusNoContent {
		t.Fatalf("OPTIONS allowed status = %d, want 204", optOK.StatusCode)
	}
	if optOK.Headers["Access-Control-Allow-Origin"] != allowedOrigin {
		t.Fatalf("CORS Allow-Origin = %q, want %q", optOK.Headers["Access-Control-Allow-Origin"], allowedOrigin)
	}
	if _, hasCreds := optOK.Headers["Access-Control-Allow-Credentials"]; hasCreds {
		t.Fatal("Access-Control-Allow-Credentials must not be set")
	}

	optBad := h.httpReq(http.MethodOptions, "/api/turn-credentials", "$default", "", map[string]string{
		"Origin": "https://evil.example.com",
	})
	if optBad.StatusCode != http.StatusForbidden || optBad.Headers["Access-Control-Allow-Origin"] != "" {
		t.Fatalf("OPTIONS bad origin = %+v, want 403 without CORS", optBad)
	}

	hNoOrigin := newTestHarness(t, nil)
	optUnset := hNoOrigin.httpReq(http.MethodOptions, "/api/turn-credentials", "$default", "", map[string]string{
		"Origin": allowedOrigin,
	})
	if optUnset.StatusCode != http.StatusForbidden {
		t.Fatalf("OPTIONS with unset allowedOrigins status = %d, want 403", optUnset.StatusCode)
	}

	connA, connB, roomID := h.connectAndMatchPair(allowedOrigin)
	validBody := fmt.Sprintf(`{"roomId":%q,"userId":%q}`, roomID, testUUIDAlice)
	postHeaders := map[string]string{
		"Origin":       allowedOrigin,
		"Content-Type": "application/json; charset=utf-8",
	}

	if res := h.httpReq(http.MethodPost, "/api/turn-credentials", "$default", fmt.Sprintf(`{"roomId":%q,"userId":%q,"extra":1}`, roomID, testUUIDAlice), postHeaders); res.StatusCode != http.StatusBadRequest {
		t.Fatalf("unknown field status = %d, want 400", res.StatusCode)
	}
	if res := h.httpReq(http.MethodPost, "/api/turn-credentials", "$default", strings.Repeat(" ", maxTurnCredentialsBodyBytes+1), postHeaders); res.StatusCode != http.StatusBadRequest {
		t.Fatalf("oversized body status = %d, want 400", res.StatusCode)
	}
	if res := h.httpReq(http.MethodPost, "/api/turn-credentials", "$default", validBody+`{}`, postHeaders); res.StatusCode != http.StatusBadRequest {
		t.Fatalf("trailing json status = %d, want 400", res.StatusCode)
	}
	if res := h.httpReq(http.MethodPost, "/api/turn-credentials", "$default", validBody, map[string]string{
		"Origin":       allowedOrigin,
		"Content-Type": "text/plain",
	}); res.StatusCode != http.StatusBadRequest {
		t.Fatalf("non-json content-type status = %d, want 400", res.StatusCode)
	}
	if res := h.httpReq(http.MethodPost, "/api/turn-credentials", "$default", validBody, map[string]string{
		"Origin": allowedOrigin,
		"origin": "https://evil.example.com",
	}); res.StatusCode != http.StatusForbidden {
		t.Fatalf("duplicate origin header status = %d, want 403", res.StatusCode)
	}

	if res := h.httpReq(http.MethodPost, "/api/turn-credentials", "$default", validBody, postHeaders); res.StatusCode != http.StatusForbidden {
		t.Fatalf("unaccepted call status = %d, want 403", res.StatusCode)
	}
	outsiderBody := fmt.Sprintf(`{"roomId":%q,"userId":%q}`, roomID, testUUIDCarol)
	if res := h.httpReq(http.MethodPost, "/api/turn-credentials", "$default", outsiderBody, postHeaders); res.StatusCode != http.StatusForbidden {
		t.Fatalf("non-member status = %d, want 403", res.StatusCode)
	}

	h.wsDefault(connA, eventCallRequest, roomActionPayload{RoomID: roomID})
	h.wsDefault(connB, eventCallAccept, roomActionPayload{RoomID: roomID})

	encodedBody := base64.StdEncoding.EncodeToString([]byte(validBody))
	okRes := h.httpReqRaw(http.MethodPost, "/dev/api/turn-credentials", "dev", encodedBody, true, postHeaders)
	if okRes.StatusCode != http.StatusOK {
		t.Fatalf("valid POST status = %d, want 200 (body=%s)", okRes.StatusCode, okRes.Body)
	}
	if okRes.Headers["Cache-Control"] != "no-store" || okRes.Headers["Pragma"] != "no-cache" || okRes.Headers["Content-Type"] != "application/json" {
		t.Fatalf("unexpected security headers: %+v", okRes.Headers)
	}
	if okRes.Headers["Access-Control-Allow-Origin"] != allowedOrigin {
		t.Fatalf("missing CORS origin header: %+v", okRes.Headers)
	}
	var creds call.SessionCredentials
	if err := json.Unmarshal([]byte(okRes.Body), &creds); err != nil {
		t.Fatalf("unmarshal creds: %v", err)
	}
	if err := call.ValidateSessionCredentials(creds); err != nil {
		t.Fatalf("returned creds failed validation: %v", err)
	}

	h.turn.fn = func(_ context.Context, _ string, _ string) (call.SessionCredentials, error) {
		return call.SessionCredentials{
			ICEServers: []call.ICEServer{
				{URLs: []string{"stun:stun.example.com:3478"}, Username: "secret-user", Credential: "super-secret-cred"},
			},
			TTLSeconds: 300,
		}, nil
	}
	badTurnRes := h.httpReq(http.MethodPost, "/api/turn-credentials", "$default", validBody, postHeaders)
	if badTurnRes.StatusCode != http.StatusBadGateway {
		t.Fatalf("invalid turn response status = %d, want 502", badTurnRes.StatusCode)
	}
	if strings.Contains(badTurnRes.Body, "super-secret-cred") || strings.Contains(badTurnRes.Body, "stun.example.com") {
		t.Fatalf("502 response leaked upstream details: %s", badTurnRes.Body)
	}
	h.turn.fn = nil

	for i := range 2 {
		r := h.httpReq(http.MethodPost, "/api/turn-credentials", "$default", validBody, postHeaders)
		if r.StatusCode != http.StatusOK {
			t.Fatalf("pre-limit call %d status = %d, want 200", i, r.StatusCode)
		}
	}
	rlRes := h.httpReq(http.MethodPost, "/api/turn-credentials", "$default", validBody, postHeaders)
	if rlRes.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("rate limited status = %d, want 429 (body=%s)", rlRes.StatusCode, rlRes.Body)
	}
	retrySecs, err := strconv.Atoi(rlRes.Headers["Retry-After"])
	if err != nil || retrySecs < 1 {
		t.Fatalf("expected positive integer Retry-After header, got %q", rlRes.Headers["Retry-After"])
	}

	h.store.profiles[testUUIDBob] = ddb.UserProfile{UserID: testUUIDBob, Banned: true, BanReason: "spam"}
	bobBody := fmt.Sprintf(`{"roomId":%q,"userId":%q}`, roomID, testUUIDBob)
	if res := h.httpReq(http.MethodPost, "/api/turn-credentials", "$default", bobBody, postHeaders); res.StatusCode != http.StatusForbidden {
		t.Fatalf("banned user POST status = %d, want 403", res.StatusCode)
	}

	h.store.profiles[testUUIDBob] = ddb.UserProfile{UserID: testUUIDBob, Banned: false}
	_, _, _ = h.store.DeleteConnection(context.Background(), connA)
	if res := h.httpReq(http.MethodPost, "/api/turn-credentials", "$default", bobBody, postHeaders); res.StatusCode != http.StatusForbidden {
		t.Fatalf("disconnected room member POST status = %d, want 403", res.StatusCode)
	}
}

func TestDDBLambdaStoreConditionalAndAtomicOperations(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	items := make(map[string]map[string]ddbtypes.AttributeValue)
	keyOf := func(key map[string]ddbtypes.AttributeValue) string {
		return getDDBStringAttr(key, ddb.AttrPK) + "|" + getDDBStringAttr(key, ddb.AttrSK)
	}

	mockAPI := &conditionalMockDDB{
		getFn: func(_ context.Context, in *dynamodb.GetItemInput) (*dynamodb.GetItemOutput, error) {
			return &dynamodb.GetItemOutput{Item: items[keyOf(in.Key)]}, nil
		},
		putFn: func(_ context.Context, in *dynamodb.PutItemInput) (*dynamodb.PutItemOutput, error) {
			k := keyOf(in.Item)
			existing, exists := items[k]
			cond := aws.ToString(in.ConditionExpression)
			switch {
			case cond == "attribute_not_exists(PK) AND attribute_not_exists(SK)":
				if exists {
					return nil, &ddbtypes.ConditionalCheckFailedException{Message: aws.String("exists")}
				}
			case strings.Contains(cond, "callId = :expCallId"):
				if exists {
					expiredOK := false
					if strings.Contains(cond, "#ttl <= :now") {
						if curTTL, err := getDDBInt64Attr(existing, ddb.AttrTTL); err == nil {
							if nowAttr, ok := in.ExpressionAttributeValues[":now"].(*ddbtypes.AttributeValueMemberN); ok {
								if nowVal, pErr := strconv.ParseInt(nowAttr.Value, 10, 64); pErr == nil && curTTL > 0 && curTTL <= nowVal {
									expiredOK = true
								}
							}
						}
					}
					if !expiredOK {
						expCallID := in.ExpressionAttributeValues[":expCallId"].(*ddbtypes.AttributeValueMemberN).Value
						expState := in.ExpressionAttributeValues[":expState"].(*ddbtypes.AttributeValueMemberS).Value
						expProv := in.ExpressionAttributeValues[":expProv"].(*ddbtypes.AttributeValueMemberBOOL).Value
						curCallID := existing["callId"].(*ddbtypes.AttributeValueMemberN).Value
						curState := getDDBStringAttr(existing, "state")
						curProv := getDDBBoolAttr(existing, "provisioning")
						if curCallID != expCallID || curState != expState || curProv != expProv {
							return nil, &ddbtypes.ConditionalCheckFailedException{Message: aws.String("mismatch")}
						}
					}
				} else if !strings.Contains(cond, "attribute_not_exists(PK)") {
					return nil, &ddbtypes.ConditionalCheckFailedException{Message: aws.String("missing")}
				}
			}
			items[k] = in.Item
			return &dynamodb.PutItemOutput{}, nil
		},
		delFn: func(_ context.Context, in *dynamodb.DeleteItemInput) (*dynamodb.DeleteItemOutput, error) {
			k := keyOf(in.Key)
			existing, exists := items[k]
			if aws.ToString(in.ConditionExpression) != "" && !exists {
				return nil, &ddbtypes.ConditionalCheckFailedException{Message: aws.String("missing")}
			}
			delete(items, k)
			out := &dynamodb.DeleteItemOutput{}
			if in.ReturnValues == ddbtypes.ReturnValueAllOld && exists {
				out.Attributes = existing
			}
			return out, nil
		},
		txFn: func(_ context.Context, in *dynamodb.TransactWriteItemsInput) (*dynamodb.TransactWriteItemsOutput, error) {
			for i, item := range in.TransactItems {
				if item.ConditionCheck != nil {
					k := keyOf(item.ConditionCheck.Key)
					cur, exists := items[k]
					if !exists || getDDBStringAttr(cur, "roomId") != "" {
						reasons := make([]ddbtypes.CancellationReason, len(in.TransactItems))
						reasons[i] = ddbtypes.CancellationReason{Code: aws.String("ConditionalCheckFailed")}
						return nil, &ddbtypes.TransactionCanceledException{CancellationReasons: reasons}
					}
				}
				if item.Put != nil {
					k := keyOf(item.Put.Item)
					if _, exists := items[k]; exists {
						reasons := make([]ddbtypes.CancellationReason, len(in.TransactItems))
						reasons[i] = ddbtypes.CancellationReason{Code: aws.String("ConditionalCheckFailed")}
						return nil, &ddbtypes.TransactionCanceledException{CancellationReasons: reasons}
					}
				}
			}
			for _, item := range in.TransactItems {
				if item.Put != nil {
					items[keyOf(item.Put.Item)] = item.Put.Item
				}
			}
			return &dynamodb.TransactWriteItemsOutput{}, nil
		},
	}

	baseStore, err := ddb.NewStore(mockAPI, "patto-dev-main", ddb.WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatalf("ddb.NewStore: %v", err)
	}
	ls, err := newDDBLambdaStore(baseStore, mockAPI, func() time.Time { return now })
	if err != nil {
		t.Fatalf("newDDBLambdaStore: %v", err)
	}

	if ensureErr := ls.EnsureUserProfile(context.Background(), testUUIDAlice); ensureErr != nil {
		t.Fatalf("EnsureUserProfile initial: %v", ensureErr)
	}
	items[ddb.UserPK(testUUIDAlice)+"|"+ddb.UserProfileSK]["banned"] = &ddbtypes.AttributeValueMemberBOOL{Value: true}
	if ensureErr := ls.EnsureUserProfile(context.Background(), testUUIDAlice); ensureErr != nil {
		t.Fatalf("EnsureUserProfile existing: %v", ensureErr)
	}
	if !getDDBBoolAttr(items[ddb.UserPK(testUUIDAlice)+"|"+ddb.UserProfileSK], "banned") {
		t.Fatal("EnsureUserProfile must not overwrite existing banned state")
	}

	if _, enqErr := ls.EnqueueRandomIfIdle(context.Background(), ddb.QueueEntry{
		ConnectionID: "c-missing",
		UserID:       testUUIDAlice,
		Nickname:     "アリス",
		JoinedAt:     now,
	}); !errors.Is(enqErr, ErrConnectionNotIdle) {
		t.Fatalf("EnqueueRandomIfIdle missing conn = %v, want ErrConnectionNotIdle", enqErr)
	}

	if _, putErr := ls.PutConnection(context.Background(), ddb.Connection{
		ConnectionID: "c-1",
		UserID:       testUUIDAlice,
		RoomID:       "room-old",
		ConnectedAt:  now,
	}); putErr != nil {
		t.Fatalf("PutConnection: %v", putErr)
	}
	if _, enqErr := ls.EnqueueRandomIfIdle(context.Background(), ddb.QueueEntry{
		ConnectionID: "c-1",
		UserID:       testUUIDAlice,
		Nickname:     "アリス",
		JoinedAt:     now,
	}); !errors.Is(enqErr, ErrConnectionNotIdle) {
		t.Fatalf("EnqueueRandomIfIdle busy conn = %v, want ErrConnectionNotIdle", enqErr)
	}

	oldConn, existed, err := ls.DeleteConnection(context.Background(), "c-1")
	if err != nil || !existed || oldConn.RoomID != "room-old" {
		t.Fatalf("DeleteConnection ALL_OLD = (%+v, %v, %v), want room-old", oldConn, existed, err)
	}

	if _, putErr := ls.PutConnection(context.Background(), ddb.Connection{
		ConnectionID: "c-2",
		UserID:       testUUIDAlice,
		ConnectedAt:  now,
	}); putErr != nil {
		t.Fatalf("PutConnection c-2: %v", putErr)
	}
	if _, enqErr := ls.EnqueueRandomIfIdle(context.Background(), ddb.QueueEntry{
		ConnectionID: "c-2",
		UserID:       testUUIDAlice,
		Nickname:     "アリス",
		JoinedAt:     now,
	}); enqErr != nil {
		t.Fatalf("EnqueueRandomIfIdle idle conn: %v", enqErr)
	}
	removed, err := ls.DequeueRandomIfPresent(context.Background(), now, "c-2")
	if err != nil || !removed {
		t.Fatalf("first DequeueRandomIfPresent = (%v, %v), want (true, nil)", removed, err)
	}
	removedAgain, err := ls.DequeueRandomIfPresent(context.Background(), now, "c-2")
	if err != nil || removedAgain {
		t.Fatalf("second DequeueRandomIfPresent = (%v, %v), want (false, nil)", removedAgain, err)
	}

	sess0, err := ls.GetCallSession(context.Background(), "room-1")
	if err != nil || sess0.State != call.StateIdle {
		t.Fatalf("initial call session = %+v err=%v", sess0, err)
	}
	sess1, err := sess0.Request(testUUIDAlice, testUUIDBob)
	if err != nil {
		t.Fatalf("Request: %v", err)
	}
	if saveErr := ls.SaveCallSession(context.Background(), "room-1", sess0, sess1); saveErr != nil {
		t.Fatalf("SaveCallSession initial: %v", saveErr)
	}
	if saveErr := ls.SaveCallSession(context.Background(), "room-1", sess0, sess1); !errors.Is(saveErr, ErrCallStateConflict) {
		t.Fatalf("expected ErrCallStateConflict for stale expected session, got %v", saveErr)
	}
	loaded, err := ls.GetCallSession(context.Background(), "room-1")
	if err != nil || loaded != sess1 {
		t.Fatalf("GetCallSession = %+v, want %+v (err=%v)", loaded, sess1, err)
	}

	items[ddb.RoomPK("room-1")+"|"+roomCallSK][ddb.AttrTTL] = &ddbtypes.AttributeValueMemberN{Value: strconv.FormatInt(now.Unix()-1, 10)}
	expiredSess, err := ls.GetCallSession(context.Background(), "room-1")
	if err != nil || expiredSess.State != call.StateIdle {
		t.Fatalf("expired call session = %+v err=%v, want idle", expiredSess, err)
	}
	if saveErr := ls.SaveCallSession(context.Background(), "room-1", expiredSess, sess1); saveErr != nil {
		t.Fatalf("SaveCallSession over expired TTL item failed: %v", saveErr)
	}
}

type conditionalMockDDB struct {
	stubDDB
	getFn func(ctx context.Context, in *dynamodb.GetItemInput) (*dynamodb.GetItemOutput, error)
	putFn func(ctx context.Context, in *dynamodb.PutItemInput) (*dynamodb.PutItemOutput, error)
	delFn func(ctx context.Context, in *dynamodb.DeleteItemInput) (*dynamodb.DeleteItemOutput, error)
	txFn  func(ctx context.Context, in *dynamodb.TransactWriteItemsInput) (*dynamodb.TransactWriteItemsOutput, error)
}

func (m *conditionalMockDDB) GetItem(ctx context.Context, in *dynamodb.GetItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	return m.getFn(ctx, in)
}

func (m *conditionalMockDDB) PutItem(ctx context.Context, in *dynamodb.PutItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	return m.putFn(ctx, in)
}

func (m *conditionalMockDDB) DeleteItem(ctx context.Context, in *dynamodb.DeleteItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.DeleteItemOutput, error) {
	return m.delFn(ctx, in)
}

func (m *conditionalMockDDB) TransactWriteItems(ctx context.Context, in *dynamodb.TransactWriteItemsInput, _ ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	return m.txFn(ctx, in)
}

func TestSaveCallSessionEscapesProvisioningReservedKeyword(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	unaliasedProvisioningRE := regexp.MustCompile(`(?i)(^|[^#:a-z0-9_])provisioning([^a-z0-9_]|$)`)

	sess0 := call.NewSession()
	sess1, err := sess0.Request(testUUIDAlice, testUUIDBob)
	if err != nil {
		t.Fatalf("Request: %v", err)
	}
	sess2, err := sess1.BeginAccept(testUUIDBob)
	if err != nil {
		t.Fatalf("BeginAccept: %v", err)
	}
	sess3, err := sess2.CompleteAccept(sess2.CallID)
	if err != nil {
		t.Fatalf("CompleteAccept: %v", err)
	}

	tests := []struct {
		name            string
		expected        call.Session
		next            call.Session
		wantInitialCond bool
	}{
		{
			name:            "initial create (expected.CallID == 0)",
			expected:        sess0,
			next:            sess1,
			wantInitialCond: true,
		},
		{
			name:            "update existing session (provisioning=false)",
			expected:        sess1,
			next:            sess2,
			wantInitialCond: false,
		},
		{
			name:            "update provisioning session (provisioning=true)",
			expected:        sess2,
			next:            sess3,
			wantInitialCond: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var captured *dynamodb.PutItemInput
			mockAPI := &conditionalMockDDB{
				putFn: func(_ context.Context, in *dynamodb.PutItemInput) (*dynamodb.PutItemOutput, error) {
					captured = in
					return &dynamodb.PutItemOutput{}, nil
				},
			}
			baseStore, storeErr := ddb.NewStore(mockAPI, "patto-dev-main", ddb.WithClock(func() time.Time { return now }))
			if storeErr != nil {
				t.Fatalf("ddb.NewStore: %v", storeErr)
			}
			ls, lsErr := newDDBLambdaStore(baseStore, mockAPI, func() time.Time { return now })
			if lsErr != nil {
				t.Fatalf("newDDBLambdaStore: %v", lsErr)
			}

			if saveErr := ls.SaveCallSession(context.Background(), "room-1", tc.expected, tc.next); saveErr != nil {
				t.Fatalf("SaveCallSession: %v", saveErr)
			}
			if captured == nil {
				t.Fatal("expected PutItem to be called")
			}

			cond := aws.ToString(captured.ConditionExpression)
			if got := captured.ExpressionAttributeNames["#provisioning"]; got != "provisioning" {
				t.Fatalf("ExpressionAttributeNames[#provisioning] = %q, want %q", got, "provisioning")
			}
			if !strings.Contains(cond, "#provisioning = :expProv") {
				t.Fatalf("ConditionExpression must use #provisioning = :expProv, got %q", cond)
			}
			if unaliasedProvisioningRE.MatchString(cond) {
				t.Fatalf("ConditionExpression must not contain raw provisioning identifier, got %q", cond)
			}
			for nameKey := range captured.ExpressionAttributeNames {
				if !strings.Contains(cond, nameKey) {
					t.Fatalf("unused ExpressionAttributeNames key %q in ConditionExpression %q", nameKey, cond)
				}
			}
			for valueKey := range captured.ExpressionAttributeValues {
				if !strings.Contains(cond, valueKey) {
					t.Fatalf("unused ExpressionAttributeValues key %q in ConditionExpression %q", valueKey, cond)
				}
			}
			if tc.wantInitialCond {
				if !strings.Contains(cond, "attribute_not_exists(PK)") {
					t.Fatalf("expected initial create ConditionExpression, got %q", cond)
				}
			} else {
				if strings.Contains(cond, "attribute_not_exists(PK)") || !strings.Contains(cond, "attribute_exists(PK)") {
					t.Fatalf("expected update ConditionExpression, got %q", cond)
				}
			}
		})
	}
}

func TestSendDomainErrorLogsInternalError(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	newHarnessWithLogger := func(t *testing.T, logBuf *bytes.Buffer) *testHarness {
		t.Helper()
		h := &testHarness{
			t:         t,
			now:       now,
			notifier:  newStubEventNotifier(),
			turn:      &stubTurnProvider{},
			turnstile: &stubTurnstile{},
		}
		h.store = newStubLambdaStore(func() time.Time { return h.now })
		logger := slog.New(slog.NewJSONHandler(logBuf, nil))
		handler, err := NewHandler(HandlerConfig{
			Store:     h.store,
			Turn:      h.turn,
			Turnstile: h.turnstile,
			Notifier:  h.notifier,
			Clock:     func() time.Time { return h.now },
			Logger:    logger,
			NewID: func() string {
				n := h.idSeq.Add(1)
				return fmt.Sprintf("00000000-0000-4000-8000-%012d", n)
			},
		})
		if err != nil {
			t.Fatalf("NewHandler: %v", err)
		}
		h.handler = handler
		return h
	}

	t.Run("default branch sends internal_error and logs error details", func(t *testing.T) {
		var logBuf bytes.Buffer
		h := newHarnessWithLogger(t, &logBuf)
		connA, _, roomID := h.connectAndMatchPair("")
		h.notifier.reset()
		logBuf.Reset()

		boom := errors.New("ValidationException: Invalid ConditionExpression: reserved keyword: provisioning")
		h.store.onSaveCall = func(_ string, _ call.Session, _ call.Session) error {
			return boom
		}

		h.wsDefault(connA, eventCallRequest, roomActionPayload{RoomID: roomID})

		evs := h.notifier.eventsFor(connA)
		if len(evs) != 1 || evs[0].EventType != eventError {
			t.Fatalf("expected single error event for conn-a, got %+v", evs)
		}
		var errPayload errorPayload
		if err := json.Unmarshal(evs[0].Payload, &errPayload); err != nil {
			t.Fatalf("unmarshal error payload: %v", err)
		}
		if errPayload.Code != "internal_error" || errPayload.Message != "処理に失敗しました" {
			t.Fatalf("unexpected error payload: %+v", errPayload)
		}

		rawLog := strings.TrimSpace(logBuf.String())
		if rawLog == "" {
			t.Fatal("expected internal error to be logged, but log output was empty")
		}
		var entry map[string]any
		if err := json.Unmarshal([]byte(rawLog), &entry); err != nil {
			t.Fatalf("unmarshal log json (%q): %v", rawLog, err)
		}
		if entry["level"] != "ERROR" {
			t.Fatalf("log level = %v, want ERROR", entry["level"])
		}
		if entry["msg"] != "ws handler internal error" {
			t.Fatalf("log msg = %v, want %q", entry["msg"], "ws handler internal error")
		}
		if gotErr, _ := entry["error"].(string); !strings.Contains(gotErr, boom.Error()) {
			t.Fatalf("log error = %q, want substring %q", gotErr, boom.Error())
		}
	})

	t.Run("known domain error does not log internal error", func(t *testing.T) {
		var logBuf bytes.Buffer
		h := newHarnessWithLogger(t, &logBuf)
		connA, _, roomID := h.connectAndMatchPair("")
		h.notifier.reset()
		logBuf.Reset()

		h.store.onSaveCall = func(_ string, _ call.Session, _ call.Session) error {
			return ErrCallStateConflict
		}

		h.wsDefault(connA, eventCallRequest, roomActionPayload{RoomID: roomID})

		evs := h.notifier.eventsFor(connA)
		if len(evs) != 1 || evs[0].EventType != eventError {
			t.Fatalf("expected single error event for conn-a, got %+v", evs)
		}
		var errPayload errorPayload
		if err := json.Unmarshal(evs[0].Payload, &errPayload); err != nil {
			t.Fatalf("unmarshal error payload: %v", err)
		}
		if errPayload.Code != "invalid_call_state" {
			t.Fatalf("error code = %q, want invalid_call_state", errPayload.Code)
		}
		if strings.TrimSpace(logBuf.String()) != "" {
			t.Fatalf("expected no error log for known domain error, got %q", logBuf.String())
		}
	})
}
