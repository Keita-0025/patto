package main

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/Keita-0025/patto/apps/api/internal/call"
)

const (
	eventSessionReady   = "session.ready"
	eventMatchJoin      = "match.join"
	eventMatchQueued    = "match.queued"
	eventMatchCancel    = "match.cancel"
	eventMatchCancelled = "match.cancelled"
	eventMatchFound     = "match.found"
	eventChatSend       = "chat.send"
	eventChatMessage    = "chat.message"
	eventCallRequest    = "call.request"
	eventCallRinging    = "call.ringing"
	eventCallIncoming   = "call.incoming"
	eventCallAccept     = "call.accept"
	eventCallReady      = "call.ready"
	eventCallReject     = "call.reject"
	eventCallEnd        = "call.end"
	eventCallEnded      = "call.ended"
	eventWebRTCOffer    = "webrtc.offer"
	eventWebRTCAnswer   = "webrtc.answer"
	eventWebRTCICE      = "webrtc.ice"
	eventRoomLeave      = "room.leave"
	eventRoomLeft       = "room.left"
	eventPeerLeft       = "peer.left"
	eventUserBlock      = "user.block"
	eventUserBlocked    = "user.blocked"
	eventUserReport     = "user.report"
	eventUserReported   = "user.reported"
	eventError          = "error"
)

var uuidV4Pattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

type envelope struct {
	Type    string          `json:"type"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

type outboundEnvelope struct {
	Type    string `json:"type"`
	Payload any    `json:"payload,omitempty"`
}

type sessionReadyPayload struct {
	UserID string `json:"userId"`
}

type matchJoinPayload struct {
	Nickname       string `json:"nickname"`
	TurnstileToken string `json:"turnstileToken,omitempty"`
}

type matchQueuedPayload struct {
	Nickname string `json:"nickname"`
}

type matchFoundPayload struct {
	RoomID       string `json:"roomId"`
	PeerNickname string `json:"peerNickname"`
	IsCaller     bool   `json:"isCaller"`
}

type chatSendPayload struct {
	RoomID string `json:"roomId"`
	Text   string `json:"text"`
}

type chatMessagePayload struct {
	RoomID         string `json:"roomId"`
	MessageID      string `json:"messageId"`
	SenderNickname string `json:"senderNickname"`
	Text           string `json:"text"`
	SentAt         string `json:"sentAt"`
	FromSelf       bool   `json:"fromSelf"`
}

type roomActionPayload struct {
	RoomID string `json:"roomId"`
}

type callIncomingPayload struct {
	RoomID       string `json:"roomId"`
	FromNickname string `json:"fromNickname"`
}

type callReadyPayload struct {
	RoomID     string           `json:"roomId"`
	ICEServers []call.ICEServer `json:"iceServers"`
	TTLSeconds int              `json:"ttlSeconds"`
	IsCaller   bool             `json:"isCaller"`
}

type callEndedPayload struct {
	RoomID string `json:"roomId"`
	Reason string `json:"reason"`
}

type sdpPayload struct {
	RoomID string `json:"roomId"`
	SDP    string `json:"sdp"`
}

type icePayload struct {
	RoomID        string  `json:"roomId"`
	Candidate     string  `json:"candidate"`
	SDPMid        *string `json:"sdpMid,omitempty"`
	SDPMLineIndex *int    `json:"sdpMLineIndex,omitempty"`
}

type peerLeftPayload struct {
	RoomID string `json:"roomId"`
	Reason string `json:"reason"`
}

type userReportPayload struct {
	RoomID string `json:"roomId"`
	Reason string `json:"reason"`
}

type errorPayload struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func generateUUIDv4() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("crypto/rand failed: " + err.Error())
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func resolveGuestUserID(raw string) string {
	normalized := strings.ToLower(strings.TrimSpace(raw))
	if uuidV4Pattern.MatchString(normalized) {
		return normalized
	}
	return generateUUIDv4()
}

func marshalEnvelope(eventType string, payload any) ([]byte, error) {
	return json.Marshal(outboundEnvelope{
		Type:    eventType,
		Payload: payload,
	})
}
