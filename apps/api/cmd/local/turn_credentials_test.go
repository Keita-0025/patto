package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Keita-0025/patto/apps/api/internal/call"
	"github.com/Keita-0025/patto/apps/api/internal/safety"
)

type spyCallProvider struct {
	calls atomic.Int64
	fn    func(ctx context.Context, roomID string, userID string) (call.SessionCredentials, error)
}

func (s *spyCallProvider) IssueCredentials(ctx context.Context, roomID string, userID string) (call.SessionCredentials, error) {
	s.calls.Add(1)
	if s.fn != nil {
		return s.fn(ctx, roomID, userID)
	}
	return call.SessionCredentials{
		ICEServers: []call.ICEServer{
			{
				URLs:       []string{"turns:turn.example.com:5349?transport=tcp"},
				Username:   "user-" + userID,
				Credential: "secret-token-" + roomID,
			},
		},
		TTLSeconds: 300,
	}, nil
}

type stubTurnstileVerifier struct {
	mu       sync.Mutex
	tokens   []string
	ips      []string
	verifyFn func(ctx context.Context, token string, remoteIP string) error
}

func (s *stubTurnstileVerifier) Verify(ctx context.Context, token string, remoteIP string) error {
	s.mu.Lock()
	s.tokens = append(s.tokens, token)
	s.ips = append(s.ips, remoteIP)
	fn := s.verifyFn
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx, token, remoteIP)
	}
	return nil
}

func setupMatchedRoomAndCall(t *testing.T, srv *httptest.Server, acceptCall bool, markActive bool) (*wsTestClient, *wsTestClient, string) {
	t.Helper()
	alice := dialTestClient(t, srv.URL, "")
	bob := dialTestClient(t, srv.URL, "")

	alice.send(eventMatchJoin, matchJoinPayload{Nickname: "アリス"})
	alice.expectEvent(eventMatchQueued, nil)
	bob.send(eventMatchJoin, matchJoinPayload{Nickname: "ボブ"})

	var aliceFound, bobFound matchFoundPayload
	alice.expectEvent(eventMatchFound, &aliceFound)
	bob.expectEvent(eventMatchFound, &bobFound)
	roomID := aliceFound.RoomID

	if !acceptCall {
		return alice, bob, roomID
	}

	alice.send(eventCallRequest, roomActionPayload{RoomID: roomID})
	alice.expectEvent(eventCallRinging, nil)
	bob.expectEvent(eventCallIncoming, nil)

	bob.send(eventCallAccept, roomActionPayload{RoomID: roomID})
	alice.expectEvent(eventCallReady, nil)
	bob.expectEvent(eventCallReady, nil)

	if markActive {
		alice.send(eventWebRTCOffer, sdpPayload{RoomID: roomID, SDP: "v=0\r\ns=offer\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111\r\n"})
		bob.expectEvent(eventWebRTCOffer, nil)
		bob.send(eventWebRTCAnswer, sdpPayload{RoomID: roomID, SDP: "v=0\r\ns=answer\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111\r\n"})
		alice.expectEvent(eventWebRTCAnswer, nil)
	}

	return alice, bob, roomID
}

type httpTestResult struct {
	statusCode int
	header     http.Header
	body       []byte
}

func postTurnCredentialsWithHeaders(t *testing.T, serverURL string, body string, headers http.Header) httpTestResult {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, serverURL+"/api/turn-credentials", strings.NewReader(body))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	for k, vals := range headers {
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do request: %v", err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response body: %v", err)
	}
	return httpTestResult{
		statusCode: resp.StatusCode,
		header:     resp.Header.Clone(),
		body:       raw,
	}
}

func postTurnCredentials(t *testing.T, serverURL string, body string, origin string) httpTestResult {
	t.Helper()
	headers := make(http.Header)
	headers.Set("Content-Type", "application/json")
	if origin != "" {
		headers.Set("Origin", origin)
	}
	return postTurnCredentialsWithHeaders(t, serverURL, body, headers)
}

func TestTurnCredentialsEndpointSuccessInConnectingAndActiveStates(t *testing.T) {
	store := NewInMemoryStore()
	provider := &spyCallProvider{}
	hub := NewHub(store, provider)
	srv := httptest.NewServer(newHandlerWithHub(hub))
	defer srv.Close()

	alice, bob, roomID := setupMatchedRoomAndCall(t, srv, true, false)

	payload, err := json.Marshal(turnCredentialsRequest{RoomID: roomID, UserID: alice.userID})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}

	res := postTurnCredentials(t, srv.URL, string(payload), "http://localhost:5173")
	if res.statusCode != http.StatusOK {
		t.Fatalf("connecting state: status = %d, want 200 (body=%s)", res.statusCode, string(res.body))
	}
	if got := res.header.Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}
	if got := res.header.Get("Pragma"); got != "no-cache" {
		t.Fatalf("Pragma = %q, want no-cache", got)
	}
	if got := res.header.Get("Content-Type"); !strings.HasPrefix(got, "application/json") {
		t.Fatalf("Content-Type = %q, want application/json", got)
	}

	var creds call.SessionCredentials
	if unmarshalErr := json.Unmarshal(res.body, &creds); unmarshalErr != nil {
		t.Fatalf("unmarshal response: %v", unmarshalErr)
	}
	if validateErr := call.ValidateSessionCredentials(creds); validateErr != nil {
		t.Fatalf("returned credentials failed validation: %v", validateErr)
	}
	if creds.TTLSeconds != 300 || len(creds.ICEServers) != 1 {
		t.Fatalf("unexpected credentials payload: %+v", creds)
	}

	alice.send(eventWebRTCOffer, sdpPayload{RoomID: roomID, SDP: "v=0\r\ns=offer\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111\r\n"})
	bob.expectEvent(eventWebRTCOffer, nil)
	bob.send(eventWebRTCAnswer, sdpPayload{RoomID: roomID, SDP: "v=0\r\ns=answer\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111\r\n"})
	alice.expectEvent(eventWebRTCAnswer, nil)

	bobPayload, err := json.Marshal(turnCredentialsRequest{RoomID: roomID, UserID: bob.userID})
	if err != nil {
		t.Fatalf("marshal bob request: %v", err)
	}
	res2 := postTurnCredentials(t, srv.URL, string(bobPayload), "")
	if res2.statusCode != http.StatusOK {
		t.Fatalf("active state: status = %d, want 200 (body=%s)", res2.statusCode, string(res2.body))
	}
}

func TestTurnCredentialsEndpointAuthorizationAndBanFailClosed(t *testing.T) {
	store := NewInMemoryStore()
	provider := &spyCallProvider{}
	hub := NewHub(store, provider)
	srv := httptest.NewServer(newHandlerWithHub(hub))
	defer srv.Close()

	alice, bob, roomID := setupMatchedRoomAndCall(t, srv, false, false)
	outsider := dialTestClient(t, srv.URL, "")
	outsider.send(eventMatchJoin, matchJoinPayload{Nickname: "待機中"})
	outsider.expectEvent(eventMatchQueued, nil)

	beforeCalls := provider.calls.Load()

	check403 := func(name string, reqBody turnCredentialsRequest, origin string) {
		t.Helper()
		b, marshalErr := json.Marshal(reqBody)
		if marshalErr != nil {
			t.Fatalf("%s: marshal: %v", name, marshalErr)
		}
		res := postTurnCredentials(t, srv.URL, string(b), origin)
		if res.statusCode != http.StatusForbidden {
			t.Fatalf("%s: status = %d, want 403 (body=%s)", name, res.statusCode, string(res.body))
		}
		if provider.calls.Load() != beforeCalls {
			t.Fatalf("%s: provider must not be called on 403", name)
		}
	}

	check403("idle call state", turnCredentialsRequest{RoomID: roomID, UserID: alice.userID}, "")
	check403("queued non-member", turnCredentialsRequest{RoomID: roomID, UserID: outsider.userID}, "")
	check403("unknown room", turnCredentialsRequest{RoomID: "non-existent-room", UserID: alice.userID}, "")

	alice.send(eventCallRequest, roomActionPayload{RoomID: roomID})
	alice.expectEvent(eventCallRinging, nil)
	bob.expectEvent(eventCallIncoming, nil)
	check403("offering unaccepted call", turnCredentialsRequest{RoomID: roomID, UserID: alice.userID}, "")
	check403("ringing unaccepted call", turnCredentialsRequest{RoomID: roomID, UserID: bob.userID}, "")

	bob.send(eventCallAccept, roomActionPayload{RoomID: roomID})
	alice.expectEvent(eventCallReady, nil)
	bob.expectEvent(eventCallReady, nil)
	beforeCalls = provider.calls.Load()

	check403("disallowed origin", turnCredentialsRequest{RoomID: roomID, UserID: alice.userID}, "https://evil.example")
	check403("origin with force query", turnCredentialsRequest{RoomID: roomID, UserID: alice.userID}, "http://localhost?")

	dupOriginBody, _ := json.Marshal(turnCredentialsRequest{RoomID: roomID, UserID: alice.userID})
	dupHeaders := http.Header{
		"Content-Type": {"application/json"},
		"Origin":       {"http://localhost:5173", "https://evil.example"},
	}
	dupRes := postTurnCredentialsWithHeaders(t, srv.URL, string(dupOriginBody), dupHeaders)
	if dupRes.statusCode != http.StatusForbidden {
		t.Fatalf("duplicate origin headers: status = %d, want 403", dupRes.statusCode)
	}

	store.AddBan(safety.BanRecord{
		UserID:    safety.UserID(alice.userID),
		Reason:    "abuse",
		CreatedAt: time.Now(),
	})
	check403("banned user", turnCredentialsRequest{RoomID: roomID, UserID: alice.userID}, "")
	check403("peer of banned user", turnCredentialsRequest{RoomID: roomID, UserID: bob.userID}, "")

	outsider.send(eventMatchCancel, struct{}{})
	outsider.expectEvent(eventMatchCancelled, nil)

	alice2, bob2, roomID2 := setupMatchedRoomAndCall(t, srv, true, true)
	alice2.send(eventCallEnd, roomActionPayload{RoomID: roomID2})
	alice2.expectEvent(eventCallEnded, nil)
	bob2.expectEvent(eventCallEnded, nil)
	beforeCalls = provider.calls.Load()
	check403("ended call", turnCredentialsRequest{RoomID: roomID2, UserID: alice2.userID}, "")
}

func TestTurnCredentialsEndpointTOCTOUReAuthorizationDuringProviderCall(t *testing.T) {
	store := NewInMemoryStore()
	hub := NewHub(store, NewLocalCallProviderFromEnv())
	srv := httptest.NewServer(newHandlerWithHub(hub))
	defer srv.Close()

	alice, _, roomID := setupMatchedRoomAndCall(t, srv, true, true)
	hub.SetCallProvider(&spyCallProvider{
		fn: func(_ context.Context, rID string, uID string) (call.SessionCredentials, error) {
			store.AddBan(safety.BanRecord{
				UserID:    safety.UserID(uID),
				Reason:    "mid-flight-ban",
				CreatedAt: time.Now(),
			})
			return call.SessionCredentials{
				ICEServers: []call.ICEServer{{
					URLs:       []string{"turns:turn.example.com:5349?transport=tcp"},
					Username:   "u",
					Credential: "MUST_NOT_BE_RETURNED_AFTER_BAN",
				}},
				TTLSeconds: 300,
			}, nil
		},
	})

	reqBytes, _ := json.Marshal(turnCredentialsRequest{RoomID: roomID, UserID: alice.userID})
	res := postTurnCredentials(t, srv.URL, string(reqBytes), "")
	if res.statusCode != http.StatusForbidden {
		t.Fatalf("mid-flight ban: status = %d, want 403 (body=%s)", res.statusCode, string(res.body))
	}
	if bytes.Contains(res.body, []byte("MUST_NOT_BE_RETURNED_AFTER_BAN")) {
		t.Fatalf("credentials leaked after mid-flight ban: %s", string(res.body))
	}
}

func TestTurnCredentialsEndpointRateLimitPerUserRoomAndConcurrency(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	store := NewInMemoryStore()
	store.nowFn = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	provider := &spyCallProvider{}
	hub := NewHub(store, provider)
	srv := httptest.NewServer(newHandlerWithHub(hub))
	defer srv.Close()

	alice, bob, roomID := setupMatchedRoomAndCall(t, srv, true, true)
	hub.SetTurnRateLimiters(
		safety.NewRateLimiter(2, 10*time.Minute),
		safety.NewRateLimiter(3, 10*time.Minute),
	)

	aliceReq, _ := json.Marshal(turnCredentialsRequest{RoomID: roomID, UserID: alice.userID})
	bobReq, _ := json.Marshal(turnCredentialsRequest{RoomID: roomID, UserID: bob.userID})

	for i := range 2 {
		res := postTurnCredentials(t, srv.URL, string(aliceReq), "")
		if res.statusCode != http.StatusOK {
			t.Fatalf("alice attempt %d: status = %d, want 200 (body=%s)", i+1, res.statusCode, string(res.body))
		}
	}

	callsBeforeLimit := provider.calls.Load()
	res := postTurnCredentials(t, srv.URL, string(aliceReq), "")
	if res.statusCode != http.StatusTooManyRequests {
		t.Fatalf("alice 3rd attempt: status = %d, want 429 (body=%s)", res.statusCode, string(res.body))
	}
	retrySecs, parseErr := strconv.Atoi(res.header.Get("Retry-After"))
	if parseErr != nil || retrySecs != 600 {
		t.Fatalf("alice Retry-After = %q, want integer 600", res.header.Get("Retry-After"))
	}
	if provider.calls.Load() != callsBeforeLimit {
		t.Fatal("provider must not be called when user rate limit is exceeded")
	}

	resBob1 := postTurnCredentials(t, srv.URL, string(bobReq), "")
	if resBob1.statusCode != http.StatusOK {
		t.Fatalf("bob 1st attempt should succeed (alice's 429 must not consume room quota): status=%d body=%s", resBob1.statusCode, string(resBob1.body))
	}

	advance(30*time.Second + 500*time.Millisecond)
	callsBeforeRoomLimit := provider.calls.Load()
	resBob2 := postTurnCredentials(t, srv.URL, string(bobReq), "")
	if resBob2.statusCode != http.StatusTooManyRequests {
		t.Fatalf("bob 2nd attempt (room limit=3): status = %d, want 429 (body=%s)", resBob2.statusCode, string(resBob2.body))
	}
	roomRetrySecs, parseErr := strconv.Atoi(resBob2.header.Get("Retry-After"))
	if parseErr != nil || roomRetrySecs != 570 {
		t.Fatalf("room Retry-After = %q, want integer 570 (ceil of 569.5s)", resBob2.header.Get("Retry-After"))
	}
	if provider.calls.Load() != callsBeforeRoomLimit {
		t.Fatal("provider must not be called when room rate limit is exceeded")
	}

	advance(10 * time.Minute)
	hub.SetTurnRateLimiters(
		safety.NewRateLimiter(5, 10*time.Minute),
		safety.NewRateLimiter(4, 10*time.Minute),
	)

	const totalConcurrent = 10
	type concurrentOutcome struct {
		status int
		err    error
	}
	outcomes := make(chan concurrentOutcome, totalConcurrent)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range totalConcurrent {
		wg.Add(1)
		body := string(aliceReq)
		if i%2 == 1 {
			body = string(bobReq)
		}
		go func(reqBody string) {
			defer wg.Done()
			<-start
			req, reqErr := http.NewRequest(http.MethodPost, srv.URL+"/api/turn-credentials", strings.NewReader(reqBody))
			if reqErr != nil {
				outcomes <- concurrentOutcome{err: reqErr}
				return
			}
			req.Header.Set("Content-Type", "application/json")
			resp, doErr := http.DefaultClient.Do(req)
			if doErr != nil {
				outcomes <- concurrentOutcome{err: doErr}
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			outcomes <- concurrentOutcome{status: resp.StatusCode}
		}(body)
	}
	close(start)
	wg.Wait()
	close(outcomes)

	okCount := 0
	limitCount := 0
	for out := range outcomes {
		if out.err != nil {
			t.Fatalf("concurrent request failed: %v", out.err)
		}
		switch out.status {
		case http.StatusOK:
			okCount++
		case http.StatusTooManyRequests:
			limitCount++
		default:
			t.Fatalf("unexpected concurrent status: %d", out.status)
		}
	}
	if okCount != 4 || limitCount != totalConcurrent-4 {
		t.Fatalf("concurrent dual-limiter: ok=%d limited=%d, want 4/%d", okCount, limitCount, totalConcurrent-4)
	}
}

func TestCallAcceptEnforcesRateLimitAndValidatesProviderOutput(t *testing.T) {
	store := NewInMemoryStore()
	provider := &spyCallProvider{}
	hub := NewHub(store, provider)
	hub.SetTurnRateLimiters(
		safety.NewRateLimiter(1, 10*time.Minute),
		safety.NewRateLimiter(2, 10*time.Minute),
	)
	srv := httptest.NewServer(newHandlerWithHub(hub))
	defer srv.Close()

	alice, bob, roomID := setupMatchedRoomAndCall(t, srv, true, false)
	alice.send(eventCallEnd, roomActionPayload{RoomID: roomID})
	alice.expectEvent(eventCallEnded, nil)
	bob.expectEvent(eventCallEnded, nil)

	callsBeforeSecond := provider.calls.Load()
	alice.send(eventCallRequest, roomActionPayload{RoomID: roomID})
	alice.expectEvent(eventCallRinging, nil)
	bob.expectEvent(eventCallIncoming, nil)

	bob.send(eventCallAccept, roomActionPayload{RoomID: roomID})
	var aliceEnded, bobEnded callEndedPayload
	alice.expectEvent(eventCallEnded, &aliceEnded)
	bob.expectEvent(eventCallEnded, &bobEnded)
	var bobErr errorPayload
	bob.expectEvent(eventError, &bobErr)
	if aliceEnded.Reason != "failed" || bobEnded.Reason != "failed" || bobErr.Code != "rate_limit_exceeded" {
		t.Fatalf("expected ws call.accept rate limit failure, got alice=%+v bob=%+v err=%+v", aliceEnded, bobEnded, bobErr)
	}
	if provider.calls.Load() != callsBeforeSecond {
		t.Fatal("provider must not be called when ws call.accept exceeds rate limit")
	}

	hub.SetTurnRateLimiters(
		safety.NewRateLimiter(5, 10*time.Minute),
		safety.NewRateLimiter(10, 10*time.Minute),
	)
	hub.SetCallProvider(&spyCallProvider{
		fn: func(_ context.Context, _ string, _ string) (call.SessionCredentials, error) {
			return call.SessionCredentials{
				ICEServers: []call.ICEServer{{
					URLs:       []string{"stun:stun.example.com:3478"},
					Username:   "u",
					Credential: "c",
				}},
				TTLSeconds: 300,
			}, nil
		},
	})

	alice.send(eventCallRequest, roomActionPayload{RoomID: roomID})
	alice.expectEvent(eventCallRinging, nil)
	bob.expectEvent(eventCallIncoming, nil)
	bob.send(eventCallAccept, roomActionPayload{RoomID: roomID})
	alice.expectEvent(eventCallEnded, &aliceEnded)
	bob.expectEvent(eventCallEnded, &bobEnded)
	bob.expectEvent(eventError, &bobErr)
	if bobErr.Code != "call_provider_failed" {
		t.Fatalf("expected call_provider_failed for stun url on ws call.accept, got %+v", bobErr)
	}

	hub.SetCallProvider(nil)
	alice.send(eventCallRequest, roomActionPayload{RoomID: roomID})
	alice.expectEvent(eventCallRinging, nil)
	bob.expectEvent(eventCallIncoming, nil)
	bob.send(eventCallAccept, roomActionPayload{RoomID: roomID})
	alice.expectEvent(eventCallEnded, &aliceEnded)
	bob.expectEvent(eventCallEnded, &bobEnded)
	bob.expectEvent(eventError, &bobErr)
	if bobErr.Code != "call_provider_failed" {
		t.Fatalf("expected call_provider_failed for nil provider on ws call.accept, got %+v", bobErr)
	}
}

func TestTurnCredentialsEndpointMethodAndPayloadValidation(t *testing.T) {
	store := NewInMemoryStore()
	hub := NewHub(store, &spyCallProvider{})
	srv := httptest.NewServer(newHandlerWithHub(hub))
	defer srv.Close()

	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
		req, err := http.NewRequest(method, srv.URL+"/api/turn-credentials", nil)
		if err != nil {
			t.Fatalf("new %s request: %v", method, err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("do %s request: %v", method, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("%s status = %d, want 405", method, resp.StatusCode)
		}
		if allow := resp.Header.Get("Allow"); allow != http.MethodPost {
			t.Fatalf("%s Allow header = %q, want POST", method, allow)
		}
	}

	textRes := postTurnCredentialsWithHeaders(t, srv.URL, `{"roomId":"r1","userId":"u1"}`, http.Header{
		"Content-Type": {"text/plain"},
	})
	if textRes.statusCode != http.StatusBadRequest {
		t.Fatalf("text/plain Content-Type: status = %d, want 400", textRes.statusCode)
	}

	oversized := `{"roomId":"` + strings.Repeat("a", maxTurnCredentialsBodyBytes+64) + `","userId":"u1"}`
	badBodies := []struct {
		name string
		body string
	}{
		{"empty body", ""},
		{"invalid json", "{not-json"},
		{"unknown field", `{"roomId":"r1","userId":"u1","extra":"x"}`},
		{"trailing json", `{"roomId":"r1","userId":"u1"}{"a":1}`},
		{"empty roomId", `{"roomId":"","userId":"u1"}`},
		{"whitespace userId", `{"roomId":"r1","userId":"   "}`},
		{"padded roomId", `{"roomId":" r1 ","userId":"u1"}`},
		{"oversized body", oversized},
	}

	for _, tc := range badBodies {
		t.Run(tc.name, func(t *testing.T) {
			res := postTurnCredentials(t, srv.URL, tc.body, "")
			if res.statusCode != http.StatusBadRequest {
				t.Fatalf("%s: status = %d, want 400 (body=%s)", tc.name, res.statusCode, string(res.body))
			}
		})
	}
}

func TestTurnCredentialsEndpointRejectsUnsafeProviderOutputWith502NoLeak(t *testing.T) {
	const leakedSecret = "SUPER_SECRET_TURN_API_KEY_DO_NOT_LEAK"

	cases := []struct {
		name     string
		provider call.Provider
	}{
		{
			name:     "nil provider",
			provider: nil,
		},
		{
			name: "provider returns stun url",
			provider: &spyCallProvider{
				fn: func(_ context.Context, _ string, _ string) (call.SessionCredentials, error) {
					return call.SessionCredentials{
						ICEServers: []call.ICEServer{{
							URLs:       []string{"stun:stun.example.com:3478"},
							Username:   "u",
							Credential: leakedSecret,
						}},
						TTLSeconds: 300,
					}, nil
				},
			},
		},
		{
			name: "provider returns empty credential",
			provider: &spyCallProvider{
				fn: func(_ context.Context, _ string, _ string) (call.SessionCredentials, error) {
					return call.SessionCredentials{
						ICEServers: []call.ICEServer{{
							URLs:       []string{"turns:turn.example.com:5349?transport=tcp"},
							Username:   "u",
							Credential: "",
						}},
						TTLSeconds: 300,
					}, nil
				},
			},
		},
		{
			name: "provider returns ttl below 60",
			provider: &spyCallProvider{
				fn: func(_ context.Context, _ string, _ string) (call.SessionCredentials, error) {
					return call.SessionCredentials{
						ICEServers: []call.ICEServer{{
							URLs:       []string{"turns:turn.example.com:5349?transport=tcp"},
							Username:   "u",
							Credential: leakedSecret,
						}},
						TTLSeconds: 30,
					}, nil
				},
			},
		},
		{
			name: "provider returns ttl above 600",
			provider: &spyCallProvider{
				fn: func(_ context.Context, _ string, _ string) (call.SessionCredentials, error) {
					return call.SessionCredentials{
						ICEServers: []call.ICEServer{{
							URLs:       []string{"turns:turn.example.com:5349?transport=tcp"},
							Username:   "u",
							Credential: leakedSecret,
						}},
						TTLSeconds: 86400,
					}, nil
				},
			},
		},
		{
			name: "provider returns error containing secret",
			provider: &spyCallProvider{
				fn: func(_ context.Context, _ string, _ string) (call.SessionCredentials, error) {
					return call.SessionCredentials{}, errors.New("upstream failed with key " + leakedSecret)
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := NewInMemoryStore()
			hub := NewHub(store, NewLocalCallProviderFromEnv())
			srv := httptest.NewServer(newHandlerWithHub(hub))
			defer srv.Close()

			alice, _, roomID := setupMatchedRoomAndCall(t, srv, true, true)
			hub.SetCallProvider(tc.provider)

			reqBytes, _ := json.Marshal(turnCredentialsRequest{RoomID: roomID, UserID: alice.userID})
			res := postTurnCredentials(t, srv.URL, string(reqBytes), "")
			if res.statusCode != http.StatusBadGateway {
				t.Fatalf("status = %d, want 502 (body=%s)", res.statusCode, string(res.body))
			}
			if bytes.Contains(res.body, []byte(leakedSecret)) || bytes.Contains(res.body, []byte("stun:")) {
				t.Fatalf("response must not leak secrets or raw provider output: %s", string(res.body))
			}
		})
	}
}

func TestMatchJoinTurnstileVerifierFailClosedPreValidationAndReconnect(t *testing.T) {
	store := NewInMemoryStore()
	hub := NewHub(store, NewLocalCallProviderFromEnv())
	verifier := &stubTurnstileVerifier{
		verifyFn: func(_ context.Context, token string, _ string) error {
			if token != "valid-turnstile-token" {
				return errors.New("invalid turnstile token")
			}
			return nil
		},
	}
	hub.SetTurnstileVerifier(verifier)
	srv := httptest.NewServer(newHandlerWithHub(hub))
	defer srv.Close()

	bot := dialTestClient(t, srv.URL, "")
	bot.send(eventMatchJoin, matchJoinPayload{Nickname: "ボット", TurnstileToken: strings.Repeat("a", maxTurnstileTokenBytes+1)})
	var oversizedErr errorPayload
	bot.expectEvent(eventError, &oversizedErr)
	if oversizedErr.Code != "turnstile_failed" {
		t.Fatalf("expected turnstile_failed for oversized token, got %+v", oversizedErr)
	}

	bot.send(eventMatchJoin, matchJoinPayload{Nickname: "ボット", TurnstileToken: "bad token\nnewline"})
	var badCharErr errorPayload
	bot.expectEvent(eventError, &badCharErr)
	if badCharErr.Code != "turnstile_failed" {
		t.Fatalf("expected turnstile_failed for malformed token, got %+v", badCharErr)
	}

	verifier.mu.Lock()
	callsAfterMalformed := len(verifier.tokens)
	verifier.mu.Unlock()
	if callsAfterMalformed != 0 {
		t.Fatalf("malformed turnstile tokens must be rejected before verifier call, got %d calls", callsAfterMalformed)
	}

	bot.send(eventMatchJoin, matchJoinPayload{Nickname: "ボット", TurnstileToken: "bad-token"})
	var botErr errorPayload
	bot.expectEvent(eventError, &botErr)
	if botErr.Code != "turnstile_failed" {
		t.Fatalf("expected turnstile_failed error, got %+v", botErr)
	}

	bot.send(eventMatchJoin, matchJoinPayload{Nickname: "ボット"})
	var emptyTokenErr errorPayload
	bot.expectEvent(eventError, &emptyTokenErr)
	if emptyTokenErr.Code != "turnstile_failed" {
		t.Fatalf("expected turnstile_failed for missing token, got %+v", emptyTokenErr)
	}

	alice := dialTestClient(t, srv.URL, "")
	bob := dialTestClient(t, srv.URL, "")

	alice.send(eventMatchJoin, matchJoinPayload{Nickname: "アリス", TurnstileToken: "valid-turnstile-token"})
	alice.expectEvent(eventMatchQueued, nil)

	bob.send(eventMatchJoin, matchJoinPayload{Nickname: "ボブ", TurnstileToken: "valid-turnstile-token"})
	var aliceFound, bobFound matchFoundPayload
	alice.expectEvent(eventMatchFound, &aliceFound)
	bob.expectEvent(eventMatchFound, &bobFound)
	if aliceFound.PeerNickname != "ボブ" || bobFound.PeerNickname != "アリス" {
		t.Fatalf("expected alice and bob to match (rejected bot must not be queued): alice=%+v bob=%+v", aliceFound, bobFound)
	}

	verifier.mu.Lock()
	if len(verifier.tokens) != 4 {
		verifier.mu.Unlock()
		t.Fatalf("expected 4 verifier invocations, got %d", len(verifier.tokens))
	}
	for i, ip := range verifier.ips {
		if ip == "" {
			verifier.mu.Unlock()
			t.Fatalf("invocation %d: expected non-empty remoteIP", i)
		}
	}
	verifier.mu.Unlock()

	verifyStarted := make(chan struct{})
	verifyCanceled := make(chan struct{})
	hub.SetTurnstileVerifier(&stubTurnstileVerifier{
		verifyFn: func(ctx context.Context, token string, _ string) error {
			if token == "slow-old-token" {
				close(verifyStarted)
				<-ctx.Done()
				close(verifyCanceled)
				return ctx.Err()
			}
			return nil
		},
	})

	const reconnectUserID = "423e4567-e89b-42d3-a456-426614174000"
	oldConn := dialTestClient(t, srv.URL, reconnectUserID)
	oldConn.send(eventMatchJoin, matchJoinPayload{Nickname: "旧接続", TurnstileToken: "slow-old-token"})
	<-verifyStarted

	newConn := dialTestClient(t, srv.URL, reconnectUserID)
	<-verifyCanceled

	newConn.send(eventMatchJoin, matchJoinPayload{Nickname: "新接続", TurnstileToken: "fast-new-token"})
	var queued matchQueuedPayload
	newConn.expectEvent(eventMatchQueued, &queued)
	if queued.Nickname != "新接続" {
		t.Fatalf("new connection must not receive stale turnstile_failed error, got queued=%+v", queued)
	}
}

func TestRetryAfterSecondsRounding(t *testing.T) {
	tests := []struct {
		d    time.Duration
		want int
	}{
		{-time.Second, 1},
		{0, 1},
		{time.Nanosecond, 1},
		{time.Second, 1},
		{time.Second + time.Nanosecond, 2},
		{569*time.Second + 500*time.Millisecond, 570},
	}
	for _, tc := range tests {
		if got := retryAfterSeconds(tc.d); got != tc.want {
			t.Fatalf("retryAfterSeconds(%v) = %d, want %d", tc.d, got, tc.want)
		}
	}
}
