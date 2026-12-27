package call

import (
	"errors"
	"net/netip"
	"strconv"
	"strings"
)

var (
	ErrInvalidTransition      = errors.New("call: invalid state transition")
	ErrEmptyCandidate         = errors.New("call: empty ice candidate")
	ErrInvalidCandidateFormat = errors.New("call: invalid ice candidate format")
	ErrNonRelayCandidate      = errors.New("call: non-relay ice candidate rejected")
)

const (
	maxFoundationLen = 32
	maxComponentID   = 256
	maxPriority      = 2147483647
)

type State string

const (
	StateIdle       State = "idle"
	StateOffering   State = "offering"
	StateRinging    State = "ringing"
	StateConnecting State = "connecting"
	StateActive     State = "active"
	StateEnded      State = "ended"
)

type Event string

const (
	EventStartOffer   Event = "start_offer"
	EventReceiveOffer Event = "receive_offer"
	EventAccept       Event = "accept"
	EventConnect      Event = "connect"
	EventEnd          Event = "end"
	EventReject       Event = "reject"
)

var transitions = map[State]map[Event]State{
	StateIdle: {
		EventStartOffer:   StateOffering,
		EventReceiveOffer: StateRinging,
	},
	StateOffering: {
		EventAccept: StateConnecting,
		EventReject: StateEnded,
		EventEnd:    StateEnded,
	},
	StateRinging: {
		EventAccept: StateConnecting,
		EventReject: StateEnded,
		EventEnd:    StateEnded,
	},
	StateConnecting: {
		EventConnect: StateActive,
		EventEnd:     StateEnded,
	},
	StateActive: {
		EventEnd: StateEnded,
	},
	StateEnded: {},
}

func Transition(current State, event Event) (State, error) {
	nextStates, ok := transitions[current]
	if !ok {
		return "", ErrInvalidTransition
	}
	next, ok := nextStates[event]
	if !ok {
		return "", ErrInvalidTransition
	}
	return next, nil
}

type ICECandidate struct {
	Candidate     string
	SDPMid        string
	SDPMLineIndex *int
}

func isPrintableASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

func isPositiveDecimal(s string) bool {
	if len(s) == 0 || s[0] < '1' || s[0] > '9' {
		return false
	}
	for i := 1; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isValidFoundation(s string) bool {
	if len(s) == 0 || len(s) > maxFoundationLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= '0' && c <= '9') || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '+' || c == '/' {
			continue
		}
		return false
	}
	return true
}

func isPublicIP(raw string) bool {
	addr, err := netip.ParseAddr(raw)
	if err != nil || addr.Zone() != "" || addr.Is4In6() {
		return false
	}
	if !addr.IsGlobalUnicast() || addr.IsPrivate() || addr.IsLinkLocalUnicast() || addr.IsLoopback() || addr.IsUnspecified() || addr.IsMulticast() {
		return false
	}
	if addr.Is4() {
		v4 := addr.As4()
		if v4[0] == 0 || v4[0] >= 224 {
			return false
		}
		if v4[0] == 100 && v4[1] >= 64 && v4[1] <= 127 {
			return false
		}
	}
	return true
}

// ValidateRelayCandidate enforces RFC 8839 syntax, public IP literals, and zeroed raddr/rport
// so host/srflx/prflx candidates or embedded client IPs never leak through signaling.
func ValidateRelayCandidate(raw string) error {
	if strings.TrimSpace(raw) == "" {
		return ErrEmptyCandidate
	}
	if !isPrintableASCII(raw) || raw[0] == ' ' || raw[len(raw)-1] == ' ' || strings.Contains(raw, "  ") {
		return ErrInvalidCandidateFormat
	}

	fields := strings.Split(raw, " ")
	if len(fields) < 8 {
		return ErrInvalidCandidateFormat
	}

	foundation, ok := strings.CutPrefix(fields[0], "candidate:")
	if !ok || !isValidFoundation(foundation) {
		return ErrInvalidCandidateFormat
	}
	if !isPositiveDecimal(fields[1]) {
		return ErrInvalidCandidateFormat
	}
	compID, err := strconv.ParseUint(fields[1], 10, 32)
	if err != nil || compID < 1 || compID > maxComponentID {
		return ErrInvalidCandidateFormat
	}
	transport := strings.ToLower(fields[2])
	if transport != "udp" && transport != "tcp" {
		return ErrInvalidCandidateFormat
	}
	if !isPositiveDecimal(fields[3]) {
		return ErrInvalidCandidateFormat
	}
	priority, err := strconv.ParseUint(fields[3], 10, 32)
	if err != nil || priority < 1 || priority > maxPriority {
		return ErrInvalidCandidateFormat
	}
	if !isPublicIP(fields[4]) {
		return ErrInvalidCandidateFormat
	}
	if !isPositiveDecimal(fields[5]) {
		return ErrInvalidCandidateFormat
	}
	port, err := strconv.Atoi(fields[5])
	if err != nil || port < 1 || port > 65535 {
		return ErrInvalidCandidateFormat
	}
	if fields[6] != "typ" {
		return ErrInvalidCandidateFormat
	}
	if fields[7] != "relay" {
		return ErrNonRelayCandidate
	}

	extra := fields[8:]
	if len(extra)%2 != 0 {
		return ErrInvalidCandidateFormat
	}
	seenKeys := make(map[string]bool, len(extra)/2)
	for i := 0; i < len(extra); i += 2 {
		key := strings.ToLower(extra[i])
		val := extra[i+1]
		if key == "" || key == "typ" || seenKeys[key] {
			return ErrInvalidCandidateFormat
		}
		seenKeys[key] = true

		switch key {
		case "raddr":
			if val != "0.0.0.0" && val != "::" {
				return ErrNonRelayCandidate
			}
		case "rport":
			if val != "0" {
				return ErrNonRelayCandidate
			}
		}
	}
	return nil
}

func IsRelayCandidate(raw string) bool {
	return ValidateRelayCandidate(raw) == nil
}
