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
	chromeOffer := strings.Join([]string{
		"v=0",
		"o=- 7017624586836067756 2 IN IP4 127.0.0.1",
		"s=-",
		"t=0 0",
		"a=group:BUNDLE 0",
		"a=extmap-allow-mixed",
		"a=msid-semantic: WMS stream-id",
		"m=audio 9 UDP/TLS/RTP/SAVPF 111 63 9 0 8 13 110 126",
		"c=IN IP4 0.0.0.0",
		"a=rtcp:9 IN IP4 0.0.0.0",
		"a=ice-ufrag:abcd",
		"a=ice-pwd:123456789012345678901234",
		"a=ice-options:trickle",
		"a=fingerprint:sha-256 00:11:22:33:44:55:66:77:88:99:AA:BB:CC:DD:EE:FF:00:11:22:33:44:55:66:77:88:99:AA:BB:CC:DD:EE:FF",
		"a=setup:actpass",
		"a=mid:0",
		"a=extmap:1 urn:ietf:params:rtp-hdrext:ssrc-audio-level",
		"a=sendrecv",
		"a=msid:stream-id track-id",
		"a=rtcp-mux",
		"a=rtpmap:111 opus/48000/2",
		"a=fmtp:111 minptime=10;useinbandfec=1",
		"a=ssrc:123456 cname:patto-audio",
		"a=candidate:842163049 1 udp 1677729535 203.0.113.10 54321 typ relay raddr 0.0.0.0 rport 0 generation 0",
		"a=end-of-candidates",
		"",
	}, "\r\n")

	firefoxAnswer := strings.Join([]string{
		"v=0",
		"o=mozilla...THIS_IS_SDPARTA-99.0 123456789 0 IN IP4 0.0.0.0",
		"s=-",
		"t=0 0",
		"a=group:BUNDLE 0",
		"a=ice-options:trickle",
		"m=audio 9 UDP/TLS/RTP/SAVPF 109 9 0 8 101",
		"c=IN IP4 0.0.0.0",
		"a=sendrecv",
		"a=fmtp:109 maxplaybackrate=48000;stereo=1;useinbandfec=1",
		"a=ice-pwd:abcdefghijklmnopqrstuvwx",
		"a=ice-ufrag:efgh",
		"a=mid:0",
		"a=rtcp-mux",
		"a=rtpmap:109 opus/48000/2",
		"a=setup:active",
		"",
	}, "\n")

	safariOffer := strings.Join([]string{
		"v=0",
		"o=- 5289612345678901234 2 IN IP4 127.0.0.1",
		"s= ",
		"t=0 0",
		"a=group:BUNDLE 0",
		"m=audio 9 UDP/TLS/RTP/SAVPF 111 103 104 9 0 8 106 105 13 110 112 113 126",
		"c=IN IP4 0.0.0.0",
		"a=rtcp:9 IN IP4 0.0.0.0",
		"a=ice-options:trickle renomination",
		"a=setup:actpass",
		"a=mid:0",
		"a=sendrecv",
		"",
	}, "\r\n")

	baseValidSDP := "v=0\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111\r\na=x:"
	exactMaxSDP := baseValidSDP + strings.Repeat("a", call.MaxSDPLength-len(baseValidSDP))
	overMaxSDP := exactMaxSDP + "a"

	tests := []struct {
		name    string
		kind    string
		sdp     string
		wantErr error
	}{
		{
			name:    "valid chrome audio offer with CRLF and relay candidate",
			kind:    "offer",
			sdp:     chromeOffer,
			wantErr: nil,
		},
		{
			name:    "valid firefox audio answer with LF and no embedded candidates",
			kind:    "answer",
			sdp:     firefoxAnswer,
			wantErr: nil,
		},
		{
			name:    "valid safari audio offer with single-space session name",
			kind:    "offer",
			sdp:     safariOffer,
			wantErr: nil,
		},
		{
			name:    "valid rejected/inactive audio line with port 0",
			kind:    "answer",
			sdp:     "v=0\r\no=- 1 1 IN IP4 0.0.0.0\r\ns=-\r\nt=0 0\r\nm=audio 0 UDP/TLS/RTP/SAVPF 111\r\n",
			wantErr: nil,
		},
		{
			name:    "valid audio max port 65535 and TCP DTLS SRTP profile",
			kind:    "offer",
			sdp:     "v=0\r\nm=audio 65535 TCP/DTLS/RTP/SAVPF 0 127\r\n",
			wantErr: nil,
		},
		{
			name:    "valid audio port count upper bound 65535/1",
			kind:    "offer",
			sdp:     "v=0\r\nm=audio 65535/1 RTP/SAVPF 111\r\n",
			wantErr: nil,
		},
		{
			name:    "valid audio port count syntax per RFC 8866",
			kind:    "offer",
			sdp:     "v=0\r\nm=audio 49170/2 RTP/SAVPF 111\r\n",
			wantErr: nil,
		},
		{
			name:    "valid audio SDP at exact MaxSDPLength",
			kind:    "offer",
			sdp:     exactMaxSDP,
			wantErr: nil,
		},
		{
			name: "valid multiple audio sections up to limit for renegotiation",
			kind: "offer",
			sdp: "v=0\r\n" +
				"m=audio 0 UDP/TLS/RTP/SAVPF 111\r\n" +
				"m=audio 0 UDP/TLS/RTP/SAVPF 111\r\n" +
				"m=audio 0 UDP/TLS/RTP/SAVPF 111\r\n" +
				"m=audio 9 UDP/TLS/RTP/SAVPF 111\r\n",
			wantErr: nil,
		},
		{
			name: "reject excessive audio sections exceeding limit",
			kind: "offer",
			sdp: "v=0\r\n" +
				"m=audio 9 UDP/TLS/RTP/SAVPF 111\r\n" +
				"m=audio 9 UDP/TLS/RTP/SAVPF 111\r\n" +
				"m=audio 9 UDP/TLS/RTP/SAVPF 111\r\n" +
				"m=audio 9 UDP/TLS/RTP/SAVPF 111\r\n" +
				"m=audio 9 UDP/TLS/RTP/SAVPF 111\r\n",
			wantErr: call.ErrInvalidSDP,
		},
		{
			name:    "reject SDP with zero media lines",
			kind:    "offer",
			sdp:     "v=0\r\no=- 1 1 IN IP4 0.0.0.0\r\ns=-\r\nt=0 0\r\n",
			wantErr: call.ErrInvalidSDP,
		},
		{
			name:    "reject SDP with relay candidate but no m=audio line",
			kind:    "offer",
			sdp:     "v=0\r\na=candidate:4 1 udp 1677729535 203.0.113.10 54321 typ relay raddr 0.0.0.0 rport 0\r\n",
			wantErr: call.ErrInvalidSDP,
		},
		{
			name:    "reject video-only offer SDP",
			kind:    "offer",
			sdp:     "v=0\r\nm=video 9 UDP/TLS/RTP/SAVPF 96\r\n",
			wantErr: call.ErrInvalidSDP,
		},
		{
			name:    "reject video-only answer SDP",
			kind:    "answer",
			sdp:     "v=0\r\nm=video 9 UDP/TLS/RTP/SAVPF 96\r\n",
			wantErr: call.ErrInvalidSDP,
		},
		{
			name:    "reject mixed audio and video SDP",
			kind:    "offer",
			sdp:     "v=0\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111\r\nm=video 9 UDP/TLS/RTP/SAVPF 96\r\n",
			wantErr: call.ErrInvalidSDP,
		},
		{
			name:    "reject application DataChannel offer SDP",
			kind:    "offer",
			sdp:     "v=0\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111\r\nm=application 9 UDP/DTLS/SCTP webrtc-datachannel\r\n",
			wantErr: call.ErrInvalidSDP,
		},
		{
			name:    "reject application DataChannel answer SDP",
			kind:    "answer",
			sdp:     "v=0\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111\r\nm=application 9 UDP/DTLS/SCTP webrtc-datachannel\r\n",
			wantErr: call.ErrInvalidSDP,
		},
		{
			name:    "reject SCTP protocol spoofed under m=audio",
			kind:    "offer",
			sdp:     "v=0\r\nm=audio 9 UDP/DTLS/SCTP webrtc-datachannel\r\n",
			wantErr: call.ErrInvalidSDP,
		},
		{
			name:    "reject unencrypted RTP/AVP under m=audio",
			kind:    "offer",
			sdp:     "v=0\r\nm=audio 9 RTP/AVP 0\r\n",
			wantErr: call.ErrInvalidSDP,
		},
		{
			name:    "reject unknown protocol under m=audio",
			kind:    "offer",
			sdp:     "v=0\r\nm=audio 9 foo/bar 111\r\n",
			wantErr: call.ErrInvalidSDP,
		},
		{
			name:    "reject RTP payload type above 127",
			kind:    "offer",
			sdp:     "v=0\r\nm=audio 9 UDP/TLS/RTP/SAVPF 128\r\n",
			wantErr: call.ErrInvalidSDP,
		},
		{
			name:    "reject leading zero RTP payload type",
			kind:    "offer",
			sdp:     "v=0\r\nm=audio 9 UDP/TLS/RTP/SAVPF 00\r\n",
			wantErr: call.ErrInvalidSDP,
		},
		{
			name:    "reject duplicate RTP payload type",
			kind:    "offer",
			sdp:     "v=0\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111 111\r\n",
			wantErr: call.ErrInvalidSDP,
		},
		{
			name:    "reject non-numeric fmt under m=audio",
			kind:    "offer",
			sdp:     "v=0\r\nm=audio 9 UDP/TLS/RTP/SAVPF opus\r\n",
			wantErr: call.ErrInvalidSDP,
		},
		{
			name:    "reject text media SDP",
			kind:    "offer",
			sdp:     "v=0\r\nm=text 9 UDP/TLS/RTP/SAVPF 98\r\n",
			wantErr: call.ErrInvalidSDP,
		},
		{
			name:    "reject message media SDP",
			kind:    "offer",
			sdp:     "v=0\r\nm=message 9 TCP/TLS/MSRP *\r\n",
			wantErr: call.ErrInvalidSDP,
		},
		{
			name:    "reject unknown media type",
			kind:    "offer",
			sdp:     "v=0\r\nm=image 9 udptl t38\r\n",
			wantErr: call.ErrInvalidSDP,
		},
		{
			name:    "reject uppercase M=VIDEO smuggling",
			kind:    "offer",
			sdp:     "v=0\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111\r\nM=VIDEO 9 UDP/TLS/RTP/SAVPF 96\r\n",
			wantErr: call.ErrInvalidSDP,
		},
		{
			name:    "reject uppercase M=audio",
			kind:    "offer",
			sdp:     "v=0\r\nM=audio 9 UDP/TLS/RTP/SAVPF 111\r\n",
			wantErr: call.ErrInvalidSDP,
		},
		{
			name:    "reject uppercase m=AUDIO",
			kind:    "offer",
			sdp:     "v=0\r\nm=AUDIO 9 UDP/TLS/RTP/SAVPF 111\r\n",
			wantErr: call.ErrInvalidSDP,
		},
		{
			name:    "reject uppercase SDP line type V=0",
			kind:    "offer",
			sdp:     "V=0\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111\r\n",
			wantErr: call.ErrInvalidSDP,
		},
		{
			name:    "reject uppercase A=CANDIDATE even with valid relay candidate",
			kind:    "offer",
			sdp:     "v=0\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111\r\nA=CANDIDATE:842163049 1 udp 1677729535 203.0.113.10 54321 typ relay raddr 0.0.0.0 rport 0\r\n",
			wantErr: call.ErrInvalidSDP,
		},
		{
			name:    "reject mixed-case a=Candidate even with valid relay candidate",
			kind:    "offer",
			sdp:     "v=0\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111\r\na=Candidate:842163049 1 udp 1677729535 203.0.113.10 54321 typ relay raddr 0.0.0.0 rport 0\r\n",
			wantErr: call.ErrInvalidSDP,
		},
		{
			name:    "reject leading space before M=VIDEO",
			kind:    "offer",
			sdp:     "v=0\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111\r\n M=VIDEO 9 UDP/TLS/RTP/SAVPF 96\r\n",
			wantErr: call.ErrInvalidSDP,
		},
		{
			name:    "reject leading space before m=audio",
			kind:    "offer",
			sdp:     "v=0\r\n m=audio 9 UDP/TLS/RTP/SAVPF 111\r\n",
			wantErr: call.ErrInvalidSDP,
		},
		{
			name:    "reject leading space before valid relay candidate",
			kind:    "offer",
			sdp:     "v=0\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111\r\n a=candidate:842163049 1 udp 1677729535 203.0.113.10 54321 typ relay raddr 0.0.0.0 rport 0\r\n",
			wantErr: call.ErrInvalidSDP,
		},
		{
			name:    "reject trailing space on m=audio line",
			kind:    "offer",
			sdp:     "v=0\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111 \r\n",
			wantErr: call.ErrInvalidSDP,
		},
		{
			name:    "reject double space in m=audio line",
			kind:    "offer",
			sdp:     "v=0\r\nm=audio  9 UDP/TLS/RTP/SAVPF 111\r\n",
			wantErr: call.ErrInvalidSDP,
		},
		{
			name:    "reject tab-delimited m=video smuggling",
			kind:    "offer",
			sdp:     "v=0\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111\r\nm=video\t9 UDP/TLS/RTP/SAVPF 96\r\n",
			wantErr: call.ErrInvalidSDP,
		},
		{
			name:    "reject tab-delimited m=audio",
			kind:    "offer",
			sdp:     "v=0\r\nm=audio\t9 UDP/TLS/RTP/SAVPF 111\r\n",
			wantErr: call.ErrInvalidSDP,
		},
		{
			name:    "reject bare CR smuggling m=video",
			kind:    "offer",
			sdp:     "v=0\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111\r\na=sendrecv\rm=video 9 UDP/TLS/RTP/SAVPF 96\r\n",
			wantErr: call.ErrInvalidSDP,
		},
		{
			name:    "reject unicode line separator smuggling m=video",
			kind:    "offer",
			sdp:     "v=0\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111\r\na=sendrecv\u2028m=video 9 UDP/TLS/RTP/SAVPF 96\r\n",
			wantErr: call.ErrInvalidSDP,
		},
		{
			name:    "reject unicode paragraph separator smuggling m=video",
			kind:    "offer",
			sdp:     "v=0\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111\r\na=sendrecv\u2029m=video 9 UDP/TLS/RTP/SAVPF 96\r\n",
			wantErr: call.ErrInvalidSDP,
		},
		{
			name:    "reject empty m= line",
			kind:    "offer",
			sdp:     "v=0\r\nm=\r\n",
			wantErr: call.ErrInvalidSDP,
		},
		{
			name:    "reject m=audio missing port proto and fmt",
			kind:    "offer",
			sdp:     "v=0\r\nm=audio\r\n",
			wantErr: call.ErrInvalidSDP,
		},
		{
			name:    "reject m=audio missing fmt",
			kind:    "offer",
			sdp:     "v=0\r\nm=audio 9 UDP/TLS/RTP/SAVPF\r\n",
			wantErr: call.ErrInvalidSDP,
		},
		{
			name:    "reject m=audio with invalid port above 65535",
			kind:    "offer",
			sdp:     "v=0\r\nm=audio 65536 UDP/TLS/RTP/SAVPF 111\r\n",
			wantErr: call.ErrInvalidSDP,
		},
		{
			name:    "reject m=audio with leading zero port",
			kind:    "offer",
			sdp:     "v=0\r\nm=audio 09 UDP/TLS/RTP/SAVPF 111\r\n",
			wantErr: call.ErrInvalidSDP,
		},
		{
			name:    "reject m=audio with port 0 and port count",
			kind:    "offer",
			sdp:     "v=0\r\nm=audio 0/2 UDP/TLS/RTP/SAVPF 111\r\n",
			wantErr: call.ErrInvalidSDP,
		},
		{
			name:    "reject m=audio with zero port count",
			kind:    "offer",
			sdp:     "v=0\r\nm=audio 49170/0 RTP/SAVPF 111\r\n",
			wantErr: call.ErrInvalidSDP,
		},
		{
			name:    "reject m=audio with leading zero port count",
			kind:    "offer",
			sdp:     "v=0\r\nm=audio 49170/02 RTP/SAVPF 111\r\n",
			wantErr: call.ErrInvalidSDP,
		},
		{
			name:    "reject m=audio with port range overflow",
			kind:    "offer",
			sdp:     "v=0\r\nm=audio 65535/2 UDP/TLS/RTP/SAVPF 111\r\n",
			wantErr: call.ErrInvalidSDP,
		},
		{
			name:    "reject m=audio with empty proto segment",
			kind:    "offer",
			sdp:     "v=0\r\nm=audio 9 UDP//RTP 111\r\n",
			wantErr: call.ErrInvalidSDP,
		},
		{
			name:    "reject m=audio with invalid fmt character",
			kind:    "offer",
			sdp:     "v=0\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111;evil\r\n",
			wantErr: call.ErrInvalidSDP,
		},
		{
			name:    "reject non-relay host candidate in audio SDP with ErrNonRelayCandidate",
			kind:    "offer",
			sdp:     "v=0\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111\r\na=candidate:1 1 udp 2122260223 203.0.113.10 54321 typ host generation 0\r\n",
			wantErr: call.ErrNonRelayCandidate,
		},
		{
			name:    "reject raddr leak in uppercase A=CANDIDATE with ErrNonRelayCandidate",
			kind:    "answer",
			sdp:     "v=0\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111\r\nA=CANDIDATE:1 1 udp 1677729535 203.0.113.10 54321 typ relay raddr 198.51.100.42 rport 0\r\n",
			wantErr: call.ErrNonRelayCandidate,
		},
		{
			name:    "preserve ErrNonRelayCandidate for leading-space host candidate",
			kind:    "offer",
			sdp:     "v=0\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111\r\n a=candidate:1 1 udp 2122260223 203.0.113.10 54321 typ host generation 0\r\n",
			wantErr: call.ErrNonRelayCandidate,
		},
		{
			name:    "preserve ErrNonRelayCandidate for trailing-tab host candidate",
			kind:    "offer",
			sdp:     "v=0\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111\r\na=candidate:1 1 udp 2122260223 203.0.113.10 54321 typ host\t\r\n",
			wantErr: call.ErrNonRelayCandidate,
		},
		{
			name:    "preserve ErrNonRelayCandidate for bare-CR smuggled host candidate",
			kind:    "offer",
			sdp:     "v=0\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111\r\na=sendrecv\ra=candidate:1 1 udp 2122260223 203.0.113.10 54321 typ host generation 0\r\n",
			wantErr: call.ErrNonRelayCandidate,
		},
		{
			name:    "preserve ErrNonRelayCandidate for unicode-LS smuggled host candidate",
			kind:    "offer",
			sdp:     "v=0\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111\r\na=sendrecv\u2028a=candidate:1 1 udp 2122260223 203.0.113.10 54321 typ host generation 0\r\n",
			wantErr: call.ErrNonRelayCandidate,
		},
		{
			name:    "preserve ErrNonRelayCandidate even when m=video is also present",
			kind:    "offer",
			sdp:     "v=0\r\nm=video 9 UDP/TLS/RTP/SAVPF 96\r\na=candidate:1 1 udp 2122260223 203.0.113.10 54321 typ host generation 0\r\n",
			wantErr: call.ErrNonRelayCandidate,
		},
		{
			name:    "reject malformed candidate inside audio SDP with ErrInvalidCandidateFormat",
			kind:    "offer",
			sdp:     "v=0\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111\r\na=candidate:1 1 udp 100 192.168.1.10 443 typ relay\r\n",
			wantErr: call.ErrInvalidCandidateFormat,
		},
		{
			name:    "reject invalid sdp kind",
			kind:    "pranswer",
			sdp:     "v=0\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111\r\n",
			wantErr: call.ErrInvalidSDP,
		},
		{
			name:    "reject empty sdp",
			kind:    "offer",
			sdp:     "   ",
			wantErr: call.ErrInvalidSDP,
		},
		{
			name:    "reject nul byte in sdp",
			kind:    "offer",
			sdp:     "v=0\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111\x00\r\n",
			wantErr: call.ErrInvalidSDP,
		},
		{
			name:    "reject invalid utf-8 in sdp",
			kind:    "offer",
			sdp:     "v=0\r\ns=\xff\xfe\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111\r\n",
			wantErr: call.ErrInvalidSDP,
		},
		{
			name:    "reject oversized valid-structured audio sdp",
			kind:    "offer",
			sdp:     overMaxSDP,
			wantErr: call.ErrInvalidSDP,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := call.ValidateSDP(tc.kind, tc.sdp)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("ValidateSDP(%q, %q) = %v, want %v", tc.kind, tc.sdp, err, tc.wantErr)
			}
		})
	}
}
