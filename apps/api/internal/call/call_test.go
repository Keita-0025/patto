package call_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/Keita-0025/patto/apps/api/internal/call"
)

func TestTransitionValidPaths(t *testing.T) {
	tests := []struct {
		name    string
		current call.State
		event   call.Event
		want    call.State
	}{
		{"caller starts offer", call.StateIdle, call.EventStartOffer, call.StateOffering},
		{"callee receives offer", call.StateIdle, call.EventReceiveOffer, call.StateRinging},
		{"offering accepted", call.StateOffering, call.EventAccept, call.StateConnecting},
		{"ringing accepted", call.StateRinging, call.EventAccept, call.StateConnecting},
		{"ringing rejected", call.StateRinging, call.EventReject, call.StateEnded},
		{"connecting established", call.StateConnecting, call.EventConnect, call.StateActive},
		{"active ended", call.StateActive, call.EventEnd, call.StateEnded},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := call.Transition(tc.current, tc.event)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %s, want %s", got, tc.want)
			}
		})
	}
}

func TestTransitionInvalidPaths(t *testing.T) {
	tests := []struct {
		name    string
		current call.State
		event   call.Event
	}{
		{"idle cannot connect directly", call.StateIdle, call.EventConnect},
		{"idle cannot end", call.StateIdle, call.EventEnd},
		{"ended cannot restart", call.StateEnded, call.EventStartOffer},
		{"active cannot accept", call.StateActive, call.EventAccept},
		{"unknown state", call.State("unknown"), call.EventEnd},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := call.Transition(tc.current, tc.event); !errors.Is(err, call.ErrInvalidTransition) {
				t.Fatalf("expected ErrInvalidTransition, got %v", err)
			}
		})
	}
}

func TestValidateRelayCandidate(t *testing.T) {
	foundation32 := strings.Repeat("a", 32)
	foundation33 := strings.Repeat("a", 33)

	tests := []struct {
		name      string
		candidate string
		wantErr   error
	}{
		{
			name:      "valid ipv4 udp relay candidate with zero raddr/rport",
			candidate: "candidate:842163049 1 udp 1677729535 203.0.113.10 54321 typ relay raddr 0.0.0.0 rport 0 generation 0",
			wantErr:   nil,
		},
		{
			name:      "valid max RFC 8839 bounds",
			candidate: "candidate:" + foundation32 + " 256 udp 2147483647 100.63.255.255 65535 typ relay",
			wantErr:   nil,
		},
		{
			name:      "valid address right above CGNAT range",
			candidate: "candidate:1 1 udp 1000 100.128.0.1 443 typ relay",
			wantErr:   nil,
		},
		{
			name:      "valid ipv6 tcp relay candidate with zero raddr/rport",
			candidate: "candidate:12345 1 tcp 1000000 2001:db8::1 443 typ relay raddr :: rport 0",
			wantErr:   nil,
		},
		{
			name:      "reject foundation exceeding 32 chars",
			candidate: "candidate:" + foundation33 + " 1 udp 1000 203.0.113.10 443 typ relay",
			wantErr:   call.ErrInvalidCandidateFormat,
		},
		{
			name:      "reject component id exceeding 256",
			candidate: "candidate:1 257 udp 1000 203.0.113.10 443 typ relay",
			wantErr:   call.ErrInvalidCandidateFormat,
		},
		{
			name:      "reject priority exceeding 2147483647",
			candidate: "candidate:1 1 udp 2147483648 203.0.113.10 443 typ relay",
			wantErr:   call.ErrInvalidCandidateFormat,
		},
		{
			name:      "reject host candidate",
			candidate: "candidate:842163049 1 udp 2122260223 203.0.113.10 54321 typ host generation 0",
			wantErr:   call.ErrNonRelayCandidate,
		},
		{
			name:      "reject srflx candidate",
			candidate: "candidate:842163049 1 udp 1686052607 198.51.100.42 54321 typ srflx raddr 0.0.0.0 rport 0",
			wantErr:   call.ErrNonRelayCandidate,
		},
		{
			name:      "reject prflx candidate",
			candidate: "candidate:842163049 1 udp 1853824767 198.51.100.99 54321 typ prflx raddr 0.0.0.0 rport 0",
			wantErr:   call.ErrNonRelayCandidate,
		},
		{
			name:      "reject relay candidate leaking client IP in raddr",
			candidate: "candidate:1 1 udp 1000 203.0.113.10 443 typ relay raddr 198.51.100.42 rport 0",
			wantErr:   call.ErrNonRelayCandidate,
		},
		{
			name:      "reject relay candidate leaking client port in rport",
			candidate: "candidate:1 1 udp 1000 203.0.113.10 443 typ relay raddr 0.0.0.0 rport 54321",
			wantErr:   call.ErrNonRelayCandidate,
		},
		{
			name:      "reject CGNAT lower boundary 100.64.0.0",
			candidate: "candidate:1 1 udp 1000 100.64.0.0 443 typ relay",
			wantErr:   call.ErrInvalidCandidateFormat,
		},
		{
			name:      "reject CGNAT upper boundary 100.127.255.255",
			candidate: "candidate:1 1 udp 1000 100.127.255.255 443 typ relay",
			wantErr:   call.ErrInvalidCandidateFormat,
		},
		{
			name:      "reject 0.0.0.0/8 this-network address",
			candidate: "candidate:1 1 udp 1000 0.1.2.3 443 typ relay",
			wantErr:   call.ErrInvalidCandidateFormat,
		},
		{
			name:      "reject 240.0.0.0/4 reserved address",
			candidate: "candidate:1 1 udp 1000 240.1.2.3 443 typ relay",
			wantErr:   call.ErrInvalidCandidateFormat,
		},
		{
			name:      "reject private ipv4 connection address",
			candidate: "candidate:1 1 udp 1000 192.168.1.10 443 typ relay",
			wantErr:   call.ErrInvalidCandidateFormat,
		},
		{
			name:      "reject loopback connection address",
			candidate: "candidate:1 1 udp 1000 127.0.0.1 443 typ relay",
			wantErr:   call.ErrInvalidCandidateFormat,
		},
		{
			name:      "reject ipv4-mapped ipv6 private address",
			candidate: "candidate:1 1 udp 1000 ::ffff:c0a8:101 443 typ relay",
			wantErr:   call.ErrInvalidCandidateFormat,
		},
		{
			name:      "reject link-local ipv6 connection address",
			candidate: "candidate:1 1 udp 1000 fe80::1 443 typ relay",
			wantErr:   call.ErrInvalidCandidateFormat,
		},
		{
			name:      "reject fqdn hostname connection address",
			candidate: "candidate:1 1 udp 1000 leak.example.com 443 typ relay",
			wantErr:   call.ErrInvalidCandidateFormat,
		},
		{
			name:      "reject mdns local hostname",
			candidate: "candidate:1 1 udp 1000 abc.local 443 typ relay",
			wantErr:   call.ErrInvalidCandidateFormat,
		},
		{
			name:      "reject uppercase RELAY",
			candidate: "candidate:842163049 1 udp 1677729535 203.0.113.10 54321 typ RELAY",
			wantErr:   call.ErrNonRelayCandidate,
		},
		{
			name:      "reject empty string",
			candidate: "",
			wantErr:   call.ErrEmptyCandidate,
		},
		{
			name:      "reject whitespace only",
			candidate: "   \t  ",
			wantErr:   call.ErrEmptyCandidate,
		},
		{
			name:      "reject newline injection smuggling host candidate",
			candidate: "candidate:1 1 udp 100 203.0.113.10 443 typ relay\ncandidate:2 1 udp 200 203.0.113.11 5555 typ host",
			wantErr:   call.ErrInvalidCandidateFormat,
		},
		{
			name:      "reject double space",
			candidate: "candidate:1 1 udp 100 203.0.113.10  443 typ relay",
			wantErr:   call.ErrInvalidCandidateFormat,
		},
		{
			name:      "reject duplicate typ keyword",
			candidate: "candidate:1 1 udp 100 203.0.113.10 443 typ relay typ host",
			wantErr:   call.ErrInvalidCandidateFormat,
		},
		{
			name:      "reject odd trailing extension tokens",
			candidate: "candidate:1 1 udp 100 203.0.113.10 443 typ relay generation",
			wantErr:   call.ErrInvalidCandidateFormat,
		},
		{
			name:      "reject duplicate extension key",
			candidate: "candidate:1 1 udp 100 203.0.113.10 443 typ relay raddr 0.0.0.0 raddr 0.0.0.0",
			wantErr:   call.ErrInvalidCandidateFormat,
		},
		{
			name:      "reject port zero",
			candidate: "candidate:1 1 udp 100 203.0.113.10 0 typ relay",
			wantErr:   call.ErrInvalidCandidateFormat,
		},
		{
			name:      "reject signed port",
			candidate: "candidate:1 1 udp 100 203.0.113.10 +443 typ relay",
			wantErr:   call.ErrInvalidCandidateFormat,
		},
		{
			name:      "reject port above 65535",
			candidate: "candidate:1 1 udp 100 203.0.113.10 70000 typ relay",
			wantErr:   call.ErrInvalidCandidateFormat,
		},
		{
			name:      "reject missing candidate prefix",
			candidate: "842163049 1 udp 1677729535 203.0.113.10 54321 typ relay",
			wantErr:   call.ErrInvalidCandidateFormat,
		},
		{
			name:      "reject truncated candidate",
			candidate: "candidate:1 1 udp 100 203.0.113.10 443 typ",
			wantErr:   call.ErrInvalidCandidateFormat,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := call.ValidateRelayCandidate(tc.candidate)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("ValidateRelayCandidate(%q) = %v, want %v", tc.candidate, err, tc.wantErr)
			}
			wantOK := tc.wantErr == nil
			if got := call.IsRelayCandidate(tc.candidate); got != wantOK {
				t.Fatalf("IsRelayCandidate(%q) = %v, want %v", tc.candidate, got, wantOK)
			}
		})
	}
}

func TestCallSessionLifecycle(t *testing.T) {
	s := call.NewSession()
	s, err := s.Request("user-a", "user-b")
	if err != nil {
		t.Fatalf("request call: %v", err)
	}
	if s.State != call.StateOffering || s.CanRelaySignaling() {
		t.Fatalf("unexpected offering state: %+v", s)
	}

	if _, acceptErr := s.Accept("user-a"); !errors.Is(acceptErr, call.ErrUnauthorizedActor) {
		t.Fatalf("caller must not accept own request: got %v", acceptErr)
	}
	if _, rejectErr := s.Reject("user-a"); !errors.Is(rejectErr, call.ErrUnauthorizedActor) {
		t.Fatalf("caller must not reject own request: got %v", rejectErr)
	}

	s, err = s.Accept("user-b")
	if err != nil {
		t.Fatalf("accept call: %v", err)
	}
	if s.State != call.StateConnecting || !s.CanRelaySignaling() {
		t.Fatalf("unexpected connecting state: %+v", s)
	}

	s, err = s.MarkActive()
	if err != nil {
		t.Fatalf("mark active: %v", err)
	}
	if s.State != call.StateActive || !s.CanRelaySignaling() {
		t.Fatalf("unexpected active state: %+v", s)
	}

	if _, endErr := s.End("user-c"); !errors.Is(endErr, call.ErrUnauthorizedActor) {
		t.Fatalf("outsider must not end call: got %v", endErr)
	}
	s, err = s.End("user-a")
	if err != nil {
		t.Fatalf("end call: %v", err)
	}
	if s.State != call.StateEnded || s.CanRelaySignaling() {
		t.Fatalf("unexpected ended state: %+v", s)
	}

	restarted, err := s.Request("user-b", "user-a")
	if err != nil {
		t.Fatalf("restart call after end: %v", err)
	}
	if restarted.State != call.StateOffering || restarted.CallerID != "user-b" || restarted.CallID != 2 {
		t.Fatalf("unexpected restarted session: %+v", restarted)
	}
	if _, padErr := restarted.Request(" user-a ", "user-b"); !errors.Is(padErr, call.ErrUnauthorizedActor) {
		t.Fatalf("padded actor id must be rejected: got %v", padErr)
	}
	prov, err := restarted.BeginAccept("user-a")
	if err != nil {
		t.Fatalf("begin accept: %v", err)
	}
	if prov.CanRelaySignaling() {
		t.Fatal("signaling must stay disabled during provisioning")
	}
	if _, wrongIDErr := prov.CompleteAccept(999); !errors.Is(wrongIDErr, call.ErrInvalidTransition) {
		t.Fatalf("wrong call id must not complete accept: got %v", wrongIDErr)
	}
	if _, wrongAbortErr := prov.AbortProvisioning(999); !errors.Is(wrongAbortErr, call.ErrInvalidTransition) {
		t.Fatalf("wrong call id must not abort provisioning: got %v", wrongAbortErr)
	}
	aborted, err := prov.AbortProvisioning(prov.CallID)
	if err != nil || aborted.State != call.StateEnded {
		t.Fatalf("abort provisioning failed: state=%+v err=%v", aborted, err)
	}
}

func TestValidateSDP(t *testing.T) {
	if err := call.ValidateSDP("offer", "v=0\r\no=- 1 1 IN IP4 0.0.0.0\r\n"); err != nil {
		t.Fatalf("valid offer rejected: %v", err)
	}
	if err := call.ValidateSDP("offer", "v=0\r\na=candidate:4 1 udp 1677729535 203.0.113.10 54321 typ relay raddr 0.0.0.0 rport 0\r\n"); err != nil {
		t.Fatalf("valid relay candidate in SDP rejected: %v", err)
	}
	if err := call.ValidateSDP("answer", "v=0\r\n"); err != nil {
		t.Fatalf("valid answer rejected: %v", err)
	}
	if err := call.ValidateSDP("offer", "v=0\r\na=candidate:1 1 udp 2122260223 203.0.113.10 54321 typ host generation 0\r\n"); !errors.Is(err, call.ErrNonRelayCandidate) {
		t.Fatalf("host candidate in SDP must be rejected: got %v", err)
	}
	if err := call.ValidateSDP("answer", "v=0\r\nA=CANDIDATE:1 1 udp 1677729535 203.0.113.10 54321 typ relay raddr 198.51.100.42 rport 0\r\n"); !errors.Is(err, call.ErrNonRelayCandidate) {
		t.Fatalf("raddr leak in SDP must be rejected: got %v", err)
	}
	if err := call.ValidateSDP("pranswer", "v=0\r\n"); !errors.Is(err, call.ErrInvalidSDP) {
		t.Fatalf("invalid sdp kind accepted: %v", err)
	}
	if err := call.ValidateSDP("offer", "   "); !errors.Is(err, call.ErrInvalidSDP) {
		t.Fatalf("empty sdp accepted: %v", err)
	}
	if err := call.ValidateSDP("offer", "v=0\x00"); !errors.Is(err, call.ErrInvalidSDP) {
		t.Fatalf("nul sdp accepted: %v", err)
	}
	if err := call.ValidateSDP("offer", strings.Repeat("a", call.MaxSDPLength+1)); !errors.Is(err, call.ErrInvalidSDP) {
		t.Fatalf("oversized sdp accepted: %v", err)
	}
}
