package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/Keita-0025/patto/apps/api/internal/call"
	"github.com/Keita-0025/patto/apps/api/internal/matching"
	"github.com/Keita-0025/patto/apps/api/internal/safety"
)

type wsTestClient struct {
	t      *testing.T
	conn   *websocket.Conn
	userID string
}

func dialTestClient(t *testing.T, serverURL string, queryUserID string) *wsTestClient {
	t.Helper()
	wsURL := "ws" + strings.TrimPrefix(serverURL, "http") + "/ws"
	if queryUserID != "" {
		wsURL += "?userId=" + queryUserID
	}
	conn, resp, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		t.Fatalf("dial ws %s: %v", wsURL, err)
	}
	client := &wsTestClient{t: t, conn: conn}
	t.Cleanup(func() {
		_ = conn.Close()
	})

	env := client.readEnvelope()
	if env.Type != eventSessionReady {
		t.Fatalf("expected %s, got %s", eventSessionReady, env.Type)
	}
	var ready sessionReadyPayload
	if err := json.Unmarshal(env.Payload, &ready); err != nil {
		t.Fatalf("unmarshal session.ready: %v", err)
	}
	if !uuidV4Pattern.MatchString(ready.UserID) {
		t.Fatalf("expected valid uuid v4, got %q", ready.UserID)
	}
	client.userID = ready.UserID
	return client
}

func (c *wsTestClient) send(eventType string, payload any) {
	c.t.Helper()
	raw, err := marshalEnvelope(eventType, payload)
	if err != nil {
		c.t.Fatalf("marshal %s: %v", eventType, err)
	}
	if err := c.conn.SetWriteDeadline(time.Now().Add(3 * time.Second)); err != nil {
		c.t.Fatalf("set write deadline: %v", err)
	}
	if err := c.conn.WriteMessage(websocket.TextMessage, raw); err != nil {
		c.t.Fatalf("write %s: %v", eventType, err)
	}
}

func (c *wsTestClient) readEnvelope() envelope {
	c.t.Helper()
	if err := c.conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		c.t.Fatalf("set read deadline: %v", err)
	}
	_, data, err := c.conn.ReadMessage()
	if err != nil {
		c.t.Fatalf("read ws message: %v", err)
	}
	var env envelope
	if err := json.Unmarshal(data, &env); err != nil {
		c.t.Fatalf("unmarshal envelope: %v", err)
	}
	return env
}

func (c *wsTestClient) expectEvent(wantType string, dest any) {
	c.t.Helper()
	env := c.readEnvelope()
	if env.Type != wantType {
		c.t.Fatalf("expected event %s, got %s (payload=%s)", wantType, env.Type, string(env.Payload))
	}
	if dest != nil {
		if err := json.Unmarshal(env.Payload, dest); err != nil {
			c.t.Fatalf("unmarshal %s payload: %v", wantType, err)
		}
	}
}

func TestGuestUserIDCarryOverAndValidation(t *testing.T) {
	srv := httptest.NewServer(newHandler())
	defer srv.Close()

	existingID := "123e4567-e89b-42d3-a456-426614174000"
	c1 := dialTestClient(t, srv.URL, existingID)
	if c1.userID != existingID {
		t.Fatalf("expected carried-over userId %s, got %s", existingID, c1.userID)
	}

	c2 := dialTestClient(t, srv.URL, "not-a-valid-uuid")
	if c2.userID == "not-a-valid-uuid" || !uuidV4Pattern.MatchString(c2.userID) {
		t.Fatalf("expected newly generated uuid v4 for invalid query, got %q", c2.userID)
	}
}

func TestConcurrentMatchJoinNoDoubleMatch(t *testing.T) {
	store := NewInMemoryStore()
	const totalUsers = 20

	var wg sync.WaitGroup
	results := make(chan joinResult, totalUsers)
	errs := make(chan error, totalUsers)
	start := make(chan struct{})

	for i := range totalUsers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			uid := fmt.Sprintf("user-%02d", idx)
			res, err := store.JoinQueue(uid, fmt.Sprintf("ユーザー%d", idx), func(string) bool { return true }, nil)
			if err != nil {
				errs <- err
				return
			}
			results <- res
		}(i)
	}

	close(start)
	wg.Wait()
	close(results)
	close(errs)

	for err := range errs {
		t.Fatalf("concurrent JoinQueue error: %v", err)
	}

	matchedUsers := make(map[matching.UserID]matching.RoomID)
	roomCount := 0
	for res := range results {
		if !res.Matched {
			continue
		}
		roomCount++
		if res.Match.UserA == res.Match.UserB {
			t.Fatalf("self match detected: %+v", res.Match)
		}
		if prev, exists := matchedUsers[res.Match.UserA]; exists {
			t.Fatalf("double match for %s in rooms %s and %s", res.Match.UserA, prev, res.Match.RoomID)
		}
		if prev, exists := matchedUsers[res.Match.UserB]; exists {
			t.Fatalf("double match for %s in rooms %s and %s", res.Match.UserB, prev, res.Match.RoomID)
		}
		matchedUsers[res.Match.UserA] = res.Match.RoomID
		matchedUsers[res.Match.UserB] = res.Match.RoomID
	}

	if roomCount != totalUsers/2 {
		t.Fatalf("expected %d rooms, got %d", totalUsers/2, roomCount)
	}
	if len(matchedUsers) != totalUsers {
		t.Fatalf("expected %d unique matched users, got %d", totalUsers, len(matchedUsers))
	}
}

func TestTwoClientFullFlowChatCallSignalingAndLeave(t *testing.T) {
	store := NewInMemoryStore()
	hub := NewHub(store, NewLocalCallProviderFromEnv())
	srv := httptest.NewServer(newHandlerWithHub(hub))
	defer srv.Close()

	alice := dialTestClient(t, srv.URL, "")
	bob := dialTestClient(t, srv.URL, "")

	alice.send(eventMatchJoin, matchJoinPayload{Nickname: "アリス"})
	var queued matchQueuedPayload
	alice.expectEvent(eventMatchQueued, &queued)
	if queued.Nickname != "アリス" {
		t.Fatalf("unexpected queued nickname: %q", queued.Nickname)
	}

	bob.send(eventMatchJoin, matchJoinPayload{Nickname: ""})

	var aliceFound, bobFound matchFoundPayload
	alice.expectEvent(eventMatchFound, &aliceFound)
	bob.expectEvent(eventMatchFound, &bobFound)

	if aliceFound.RoomID == "" || aliceFound.RoomID != bobFound.RoomID {
		t.Fatalf("room ids mismatch: alice=%+v bob=%+v", aliceFound, bobFound)
	}
	if aliceFound.PeerNickname != matching.DefaultNickname || bobFound.PeerNickname != "アリス" {
		t.Fatalf("unexpected peer nicknames: alice=%+v bob=%+v", aliceFound, bobFound)
	}
	if !aliceFound.IsCaller || bobFound.IsCaller {
		t.Fatalf("unexpected caller flags: alice=%v bob=%v", aliceFound.IsCaller, bobFound.IsCaller)
	}
	roomID := aliceFound.RoomID

	alice.send(eventChatSend, chatSendPayload{RoomID: roomID, Text: "こんにちは！"})
	var bobMsg, aliceEcho chatMessagePayload
	bob.expectEvent(eventChatMessage, &bobMsg)
	alice.expectEvent(eventChatMessage, &aliceEcho)
	if bobMsg.Text != "こんにちは！" || bobMsg.FromSelf || bobMsg.SenderNickname != "アリス" {
		t.Fatalf("unexpected bob chat message: %+v", bobMsg)
	}
	if !aliceEcho.FromSelf || aliceEcho.Text != "こんにちは！" {
		t.Fatalf("unexpected alice chat echo: %+v", aliceEcho)
	}

	alice.send(eventChatSend, chatSendPayload{RoomID: roomID, Text: "   "})
	var emptyErr errorPayload
	alice.expectEvent(eventError, &emptyErr)
	if emptyErr.Code != "empty_message" {
		t.Fatalf("expected empty_message error, got %+v", emptyErr)
	}

	alice.send(eventCallRequest, roomActionPayload{RoomID: roomID})
	alice.expectEvent(eventCallRinging, nil)
	var incoming callIncomingPayload
	bob.expectEvent(eventCallIncoming, &incoming)
	if incoming.RoomID != roomID || incoming.FromNickname != "アリス" {
		t.Fatalf("unexpected call.incoming: %+v", incoming)
	}

	alice.send(eventCallAccept, roomActionPayload{RoomID: roomID})
	var selfAcceptErr errorPayload
	alice.expectEvent(eventError, &selfAcceptErr)
	if selfAcceptErr.Code != "invalid_call_state" {
		t.Fatalf("caller self-accept must fail, got %+v", selfAcceptErr)
	}

	bob.send(eventCallAccept, roomActionPayload{RoomID: roomID})
	var aliceReady, bobReady callReadyPayload
	alice.expectEvent(eventCallReady, &aliceReady)
	bob.expectEvent(eventCallReady, &bobReady)
	if len(aliceReady.ICEServers) == 0 || !aliceReady.IsCaller || bobReady.IsCaller {
		t.Fatalf("unexpected call.ready: alice=%+v bob=%+v", aliceReady, bobReady)
	}

	offerSDP := "v=0\r\ns=offer\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111\r\n"
	alice.send(eventWebRTCOffer, sdpPayload{RoomID: roomID, SDP: offerSDP})
	var receivedOffer sdpPayload
	bob.expectEvent(eventWebRTCOffer, &receivedOffer)
	if receivedOffer.SDP != offerSDP {
		t.Fatalf("unexpected offer: %+v", receivedOffer)
	}

	answerSDP := "v=0\r\ns=answer\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111\r\n"
	bob.send(eventWebRTCAnswer, sdpPayload{RoomID: roomID, SDP: answerSDP})
	var receivedAnswer sdpPayload
	alice.expectEvent(eventWebRTCAnswer, &receivedAnswer)
	if receivedAnswer.SDP != answerSDP {
		t.Fatalf("unexpected answer: %+v", receivedAnswer)
	}

	alice.send(eventWebRTCICE, icePayload{
		RoomID:    roomID,
		Candidate: "candidate:1 1 udp 2122260223 203.0.113.10 54321 typ host generation 0",
	})
	var nonRelayErr errorPayload
	alice.expectEvent(eventError, &nonRelayErr)
	if nonRelayErr.Code != "invalid_ice_candidate" {
		t.Fatalf("expected non-relay candidate rejection, got %+v", nonRelayErr)
	}

	validRelay := "candidate:842163049 1 udp 1677729535 203.0.113.10 54321 typ relay raddr 0.0.0.0 rport 0 generation 0"
	sdpMid := "0"
	mLine := 0
	alice.send(eventWebRTCICE, icePayload{
		RoomID:        roomID,
		Candidate:     validRelay,
		SDPMid:        &sdpMid,
		SDPMLineIndex: &mLine,
	})
	var receivedICE icePayload
	bob.expectEvent(eventWebRTCICE, &receivedICE)
	if receivedICE.Candidate != validRelay {
		t.Fatalf("expected relay candidate forwarded, got %+v", receivedICE)
	}

	bob.send(eventCallEnd, roomActionPayload{RoomID: roomID})
	var aliceEnded, bobEnded callEndedPayload
	alice.expectEvent(eventCallEnded, &aliceEnded)
	bob.expectEvent(eventCallEnded, &bobEnded)
	if aliceEnded.Reason != "ended" || bobEnded.Reason != "ended" {
		t.Fatalf("unexpected call.ended: alice=%+v bob=%+v", aliceEnded, bobEnded)
	}

	alice.send(eventRoomLeave, roomActionPayload{RoomID: roomID})
	alice.expectEvent(eventRoomLeft, nil)
	var peerLeft peerLeftPayload
	bob.expectEvent(eventPeerLeft, &peerLeft)
	if peerLeft.RoomID != roomID || peerLeft.Reason != "left" {
		t.Fatalf("unexpected peer.left: %+v", peerLeft)
	}
}

func TestBlockPreventsRematchAndReportAndBanEnforced(t *testing.T) {
	store := NewInMemoryStore()
	hub := NewHub(store, NewLocalCallProviderFromEnv())
	srv := httptest.NewServer(newHandlerWithHub(hub))
	defer srv.Close()

	alice := dialTestClient(t, srv.URL, "")
	bob := dialTestClient(t, srv.URL, "")
	carol := dialTestClient(t, srv.URL, "")

	alice.send(eventMatchJoin, matchJoinPayload{Nickname: "アリス"})
	alice.expectEvent(eventMatchQueued, nil)
	bob.send(eventMatchJoin, matchJoinPayload{Nickname: "ボブ"})

	var aliceFound, bobFound matchFoundPayload
	alice.expectEvent(eventMatchFound, &aliceFound)
	bob.expectEvent(eventMatchFound, &bobFound)

	alice.send(eventUserReport, userReportPayload{RoomID: aliceFound.RoomID, Reason: "不適切な発言"})
	alice.expectEvent(eventUserReported, nil)
	if got := len(store.Reports()); got != 1 {
		t.Fatalf("expected 1 report recorded, got %d", got)
	}

	alice.send(eventUserBlock, roomActionPayload{RoomID: aliceFound.RoomID})
	alice.expectEvent(eventUserBlocked, nil)
	var bobLeft peerLeftPayload
	bob.expectEvent(eventPeerLeft, &bobLeft)
	if bobLeft.Reason != "left" {
		t.Fatalf("block should notify peer with generic left reason, got %+v", bobLeft)
	}

	alice.send(eventMatchJoin, matchJoinPayload{Nickname: "アリス"})
	alice.expectEvent(eventMatchQueued, nil)
	bob.send(eventMatchJoin, matchJoinPayload{Nickname: "ボブ"})
	bob.expectEvent(eventMatchQueued, nil)

	carol.send(eventMatchJoin, matchJoinPayload{Nickname: "キャロル"})
	var aliceFound2, carolFound matchFoundPayload
	alice.expectEvent(eventMatchFound, &aliceFound2)
	carol.expectEvent(eventMatchFound, &carolFound)
	if aliceFound2.PeerNickname != "キャロル" || carolFound.PeerNickname != "アリス" {
		t.Fatalf("expected alice and carol to match skipping blocked bob: alice=%+v carol=%+v", aliceFound2, carolFound)
	}

	store.AddBan(safety.BanRecord{
		UserID:    safety.UserID(alice.userID),
		Reason:    "policy",
		CreatedAt: time.Now(),
	})
	alice.send(eventChatSend, chatSendPayload{RoomID: aliceFound2.RoomID, Text: "ban後の送信"})
	var banErr errorPayload
	alice.expectEvent(eventError, &banErr)
	if banErr.Code != "banned" {
		t.Fatalf("expected banned error, got %+v", banErr)
	}
}

func TestDisconnectCleansUpQueueAndNotifiesPeer(t *testing.T) {
	store := NewInMemoryStore()
	hub := NewHub(store, NewLocalCallProviderFromEnv())
	srv := httptest.NewServer(newHandlerWithHub(hub))
	defer srv.Close()

	ghost := dialTestClient(t, srv.URL, "")
	ghost.send(eventMatchJoin, matchJoinPayload{Nickname: "切断ユーザー"})
	ghost.expectEvent(eventMatchQueued, nil)
	if err := ghost.conn.Close(); err != nil {
		t.Fatalf("close ghost: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for hub.isConnected(ghost.userID) {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for ghost disconnect cleanup")
		}
		runtime.Gosched()
	}

	alice := dialTestClient(t, srv.URL, "")
	bob := dialTestClient(t, srv.URL, "")

	alice.send(eventMatchJoin, matchJoinPayload{Nickname: "アリス"})
	alice.expectEvent(eventMatchQueued, nil)
	bob.send(eventMatchJoin, matchJoinPayload{Nickname: "ボブ"})

	var aliceFound, bobFound matchFoundPayload
	alice.expectEvent(eventMatchFound, &aliceFound)
	bob.expectEvent(eventMatchFound, &bobFound)
	if aliceFound.PeerNickname != "ボブ" {
		t.Fatalf("must not match with disconnected ghost, got %+v", aliceFound)
	}

	if err := alice.conn.Close(); err != nil {
		t.Fatalf("close alice: %v", err)
	}
	var peerLeft peerLeftPayload
	bob.expectEvent(eventPeerLeft, &peerLeft)
	if peerLeft.RoomID != bobFound.RoomID || peerLeft.Reason != "disconnected" {
		t.Fatalf("expected disconnected peer.left, got %+v", peerLeft)
	}
}

func TestLocalCallProviderRejectsNonTurnURL(t *testing.T) {
	bad := &LocalCallProvider{turnURL: "stun:example.com:3478", ttlSeconds: 300}
	if _, err := bad.IssueCredentials(context.Background(), "room-1", "user-1"); err == nil {
		t.Fatal("expected non-turn url to be rejected")
	}
	good := &LocalCallProvider{turnURL: "turns:turn.example.com:5349?transport=tcp", ttlSeconds: 300}
	creds, err := good.IssueCredentials(context.Background(), "room-1", "user-1")
	if err != nil {
		t.Fatalf("expected valid turns url to succeed: %v", err)
	}
	if len(creds.ICEServers) != 1 || creds.TTLSeconds != 300 || creds.ICEServers[0].Username == "" || creds.ICEServers[0].Credential == "" {
		t.Fatalf("unexpected creds: %+v", creds)
	}
}

type failingCallProvider struct {
	err error
}

func (f failingCallProvider) IssueCredentials(_ context.Context, _ string, _ string) (call.SessionCredentials, error) {
	return call.SessionCredentials{}, f.err
}

func TestSDPNonRelayRejectionAndCallRejectAndMatchCancel(t *testing.T) {
	store := NewInMemoryStore()
	hub := NewHub(store, NewLocalCallProviderFromEnv())
	srv := httptest.NewServer(newHandlerWithHub(hub))
	defer srv.Close()

	alice := dialTestClient(t, srv.URL, "")
	alice.send(eventMatchJoin, matchJoinPayload{Nickname: "アリス"})
	alice.expectEvent(eventMatchQueued, nil)
	alice.send(eventMatchCancel, struct{}{})
	alice.expectEvent(eventMatchCancelled, nil)

	bob := dialTestClient(t, srv.URL, "")
	alice.send(eventMatchJoin, matchJoinPayload{Nickname: "アリス"})
	alice.expectEvent(eventMatchQueued, nil)
	bob.send(eventMatchJoin, matchJoinPayload{Nickname: "ボブ"})

	var aliceFound, bobFound matchFoundPayload
	alice.expectEvent(eventMatchFound, &aliceFound)
	bob.expectEvent(eventMatchFound, &bobFound)
	roomID := aliceFound.RoomID

	alice.send(eventChatSend, chatSendPayload{RoomID: "", Text: "空ルームID"})
	var roomErr errorPayload
	alice.expectEvent(eventError, &roomErr)
	if roomErr.Code != "not_in_room" {
		t.Fatalf("expected empty roomId rejected with not_in_room, got %+v", roomErr)
	}

	alice.send(eventCallRequest, roomActionPayload{RoomID: roomID})
	alice.expectEvent(eventCallRinging, nil)
	bob.expectEvent(eventCallIncoming, nil)

	bob.send(eventCallReject, roomActionPayload{RoomID: roomID})
	var aliceRejected, bobRejected callEndedPayload
	alice.expectEvent(eventCallEnded, &aliceRejected)
	bob.expectEvent(eventCallEnded, &bobRejected)
	if aliceRejected.Reason != "rejected" || bobRejected.Reason != "rejected" {
		t.Fatalf("unexpected reject payloads: alice=%+v bob=%+v", aliceRejected, bobRejected)
	}

	alice.send(eventCallRequest, roomActionPayload{RoomID: roomID})
	alice.expectEvent(eventCallRinging, nil)
	bob.expectEvent(eventCallIncoming, nil)
	bob.send(eventCallAccept, roomActionPayload{RoomID: roomID})
	alice.expectEvent(eventCallReady, nil)
	bob.expectEvent(eventCallReady, nil)

	alice.send(eventWebRTCOffer, sdpPayload{
		RoomID: roomID,
		SDP:    "v=0\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111\r\na=candidate:1 1 udp 2122260223 203.0.113.10 54321 typ host generation 0\r\n",
	})
	var sdpErr errorPayload
	alice.expectEvent(eventError, &sdpErr)
	if sdpErr.Code != "invalid_ice_candidate" {
		t.Fatalf("expected embedded non-relay candidate rejection, got %+v", sdpErr)
	}

	alice.send(eventWebRTCOffer, sdpPayload{
		RoomID: roomID,
		SDP:    "v=0\r\nm=video 9 UDP/TLS/RTP/SAVPF 96\r\n",
	})
	var nonAudioErr errorPayload
	alice.expectEvent(eventError, &nonAudioErr)
	if nonAudioErr.Code != "invalid_sdp" {
		t.Fatalf("expected non-audio offer SDP rejection, got %+v", nonAudioErr)
	}

	bob.send(eventWebRTCAnswer, sdpPayload{
		RoomID: roomID,
		SDP:    "v=0\r\nm=video 9 UDP/TLS/RTP/SAVPF 96\r\n",
	})
	var nonAudioAnswerErr errorPayload
	bob.expectEvent(eventError, &nonAudioAnswerErr)
	if nonAudioAnswerErr.Code != "invalid_sdp" {
		t.Fatalf("expected non-audio answer SDP rejection, got %+v", nonAudioAnswerErr)
	}

	alice.send(eventUserReport, userReportPayload{RoomID: roomID, Reason: "スパム"})
	alice.expectEvent(eventUserReported, nil)
	alice.send(eventUserReport, userReportPayload{RoomID: roomID, Reason: "スパム再送"})
	alice.expectEvent(eventUserReported, nil)
	if got := len(store.Reports()); got != 1 {
		t.Fatalf("expected idempotent single report per room/pair, got %d", got)
	}
}

func TestCallProviderFailureAbortsAndNotifies(t *testing.T) {
	store := NewInMemoryStore()
	hub := NewHub(store, failingCallProvider{err: errors.New("turn unavailable")})
	srv := httptest.NewServer(newHandlerWithHub(hub))
	defer srv.Close()

	alice := dialTestClient(t, srv.URL, "")
	bob := dialTestClient(t, srv.URL, "")

	alice.send(eventMatchJoin, matchJoinPayload{Nickname: "アリス"})
	alice.expectEvent(eventMatchQueued, nil)
	bob.send(eventMatchJoin, matchJoinPayload{Nickname: "ボブ"})

	var aliceFound, bobFound matchFoundPayload
	alice.expectEvent(eventMatchFound, &aliceFound)
	bob.expectEvent(eventMatchFound, &bobFound)

	alice.send(eventCallRequest, roomActionPayload{RoomID: aliceFound.RoomID})
	alice.expectEvent(eventCallRinging, nil)
	bob.expectEvent(eventCallIncoming, nil)

	bob.send(eventCallAccept, roomActionPayload{RoomID: bobFound.RoomID})
	var aliceEnded, bobEnded callEndedPayload
	alice.expectEvent(eventCallEnded, &aliceEnded)
	bob.expectEvent(eventCallEnded, &bobEnded)
	var bobErr errorPayload
	bob.expectEvent(eventError, &bobErr)
	if aliceEnded.Reason != "failed" || bobEnded.Reason != "failed" || bobErr.Code != "call_provider_failed" {
		t.Fatalf("unexpected failure flow: alice=%+v bob=%+v err=%+v", aliceEnded, bobEnded, bobErr)
	}
}

func TestReconnectSameUserIDDoesNotCorruptNewSession(t *testing.T) {
	store := NewInMemoryStore()
	hub := NewHub(store, NewLocalCallProviderFromEnv())
	srv := httptest.NewServer(newHandlerWithHub(hub))
	defer srv.Close()

	fixedID := "223e4567-e89b-42d3-a456-426614174000"
	oldAlice := dialTestClient(t, srv.URL, fixedID)
	newAlice := dialTestClient(t, srv.URL, fixedID)
	bob := dialTestClient(t, srv.URL, "")

	_ = oldAlice.conn.Close()

	newAlice.send(eventMatchJoin, matchJoinPayload{Nickname: "新アリス"})
	newAlice.expectEvent(eventMatchQueued, nil)
	bob.send(eventMatchJoin, matchJoinPayload{Nickname: "ボブ"})

	var aliceFound, bobFound matchFoundPayload
	newAlice.expectEvent(eventMatchFound, &aliceFound)
	bob.expectEvent(eventMatchFound, &bobFound)

	newAlice.send(eventChatSend, chatSendPayload{RoomID: aliceFound.RoomID, Text: "新接続は正常"})
	var bobMsg chatMessagePayload
	bob.expectEvent(eventChatMessage, &bobMsg)
	if bobMsg.Text != "新接続は正常" {
		t.Fatalf("unexpected message after reconnect: %+v", bobMsg)
	}
}

func TestIsAllowedOriginValidation(t *testing.T) {
	tests := []struct {
		name   string
		host   string
		origin string
		want   bool
	}{
		{"empty origin", "127.0.0.1:8080", "", true},
		{"localhost dev", "127.0.0.1:8080", "http://localhost:5173", true},
		{"same host https", "patto.example", "https://patto.example", true},
		{"non-http scheme", "127.0.0.1:8080", "evil://localhost", false},
		{"userinfo spoofing", "127.0.0.1:8080", "http://evil.com@localhost", false},
		{"origin with path", "127.0.0.1:8080", "http://localhost/path", false},
		{"cross origin", "patto.example", "https://evil.example", false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "http://"+tc.host+"/ws", nil)
			req.Host = tc.host
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			if got := isAllowedOrigin(req); got != tc.want {
				t.Fatalf("isAllowedOrigin(%q) = %v, want %v", tc.origin, got, tc.want)
			}
		})
	}
}

func TestConcurrentRegisterConnKeepsHubAndStoreInSync(t *testing.T) {
	store := NewInMemoryStore()
	hub := NewHub(store, NewLocalCallProviderFromEnv())
	srv := httptest.NewServer(newHandlerWithHub(hub))
	defer srv.Close()

	const sharedUserID = "323e4567-e89b-42d3-a456-426614174000"
	const attempts = 8

	var wg sync.WaitGroup
	start := make(chan struct{})
	conns := make([]*websocket.Conn, attempts)
	var mu sync.Mutex

	for i := range attempts {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws?userId=" + sharedUserID
			c, resp, err := websocket.DefaultDialer.Dial(wsURL, nil)
			if resp != nil && resp.Body != nil {
				_ = resp.Body.Close()
			}
			if err != nil {
				return
			}
			mu.Lock()
			conns[idx] = c
			mu.Unlock()
		}(i)
	}
	close(start)
	wg.Wait()

	defer func() {
		for _, c := range conns {
			if c != nil {
				_ = c.Close()
			}
		}
	}()

	latest := dialTestClient(t, srv.URL, sharedUserID)
	bob := dialTestClient(t, srv.URL, "")

	latest.send(eventMatchJoin, matchJoinPayload{Nickname: "最新アリス"})
	latest.expectEvent(eventMatchQueued, nil)
	bob.send(eventMatchJoin, matchJoinPayload{Nickname: "ボブ"})

	var aliceFound, bobFound matchFoundPayload
	latest.expectEvent(eventMatchFound, &aliceFound)
	bob.expectEvent(eventMatchFound, &bobFound)

	if err := latest.conn.Close(); err != nil {
		t.Fatalf("close latest: %v", err)
	}
	var peerLeft peerLeftPayload
	bob.expectEvent(eventPeerLeft, &peerLeft)
	if peerLeft.RoomID != bobFound.RoomID || peerLeft.Reason != "disconnected" {
		t.Fatalf("expected peer.left disconnected on latest close, got %+v", peerLeft)
	}
}

func TestMatchCancelAfterMatchFoundPreservesRoom(t *testing.T) {
	store := NewInMemoryStore()
	hub := NewHub(store, NewLocalCallProviderFromEnv())
	srv := httptest.NewServer(newHandlerWithHub(hub))
	defer srv.Close()

	alice := dialTestClient(t, srv.URL, "")
	bob := dialTestClient(t, srv.URL, "")

	alice.send(eventMatchJoin, matchJoinPayload{Nickname: "アリス"})
	alice.expectEvent(eventMatchQueued, nil)
	bob.send(eventMatchJoin, matchJoinPayload{Nickname: "ボブ"})

	var aliceFound, bobFound matchFoundPayload
	alice.expectEvent(eventMatchFound, &aliceFound)
	bob.expectEvent(eventMatchFound, &bobFound)

	alice.send(eventMatchCancel, struct{}{})
	alice.send(eventChatSend, chatSendPayload{RoomID: aliceFound.RoomID, Text: "キャンセル後も継続"})

	var aliceMsg, bobMsg chatMessagePayload
	alice.expectEvent(eventChatMessage, &aliceMsg)
	bob.expectEvent(eventChatMessage, &bobMsg)
	if aliceMsg.Text != "キャンセル後も継続" || bobMsg.Text != "キャンセル後も継続" {
		t.Fatalf("expected active room preserved after late cancel: alice=%+v bob=%+v", aliceMsg, bobMsg)
	}
}

func TestCallRejectAndEndOrderBeforeReRequest(t *testing.T) {
	store := NewInMemoryStore()
	hub := NewHub(store, NewLocalCallProviderFromEnv())
	srv := httptest.NewServer(newHandlerWithHub(hub))
	defer srv.Close()

	alice := dialTestClient(t, srv.URL, "")
	bob := dialTestClient(t, srv.URL, "")

	alice.send(eventMatchJoin, matchJoinPayload{Nickname: "アリス"})
	alice.expectEvent(eventMatchQueued, nil)
	bob.send(eventMatchJoin, matchJoinPayload{Nickname: "ボブ"})

	var aliceFound, bobFound matchFoundPayload
	alice.expectEvent(eventMatchFound, &aliceFound)
	bob.expectEvent(eventMatchFound, &bobFound)
	roomID := aliceFound.RoomID

	for i := range 10 {
		alice.send(eventCallRequest, roomActionPayload{RoomID: roomID})
		alice.expectEvent(eventCallRinging, nil)
		bob.expectEvent(eventCallIncoming, nil)

		done := make(chan struct{})
		go func() {
			defer close(done)
			alice.expectEvent(eventCallEnded, nil)
			alice.send(eventCallRequest, roomActionPayload{RoomID: roomID})
			alice.expectEvent(eventCallRinging, nil)
		}()

		if i%2 == 0 {
			bob.send(eventCallReject, roomActionPayload{RoomID: roomID})
		} else {
			bob.send(eventCallEnd, roomActionPayload{RoomID: roomID})
		}

		first := bob.readEnvelope()
		second := bob.readEnvelope()
		<-done

		if first.Type != eventCallEnded || second.Type != eventCallIncoming {
			t.Fatalf("iter %d: expected [call.ended, call.incoming], got [%s, %s]", i, first.Type, second.Type)
		}

		bob.send(eventCallReject, roomActionPayload{RoomID: roomID})
		alice.expectEvent(eventCallEnded, nil)
		bob.expectEvent(eventCallEnded, nil)
	}
}
