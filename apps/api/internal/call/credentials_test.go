package call_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/Keita-0025/patto/apps/api/internal/call"
)

func TestValidateTurnServerURL(t *testing.T) {
	host254 := strings.Repeat("a", 63) + "." + strings.Repeat("b", 63) + "." + strings.Repeat("c", 63) + "." + strings.Repeat("d", 62)

	tests := []struct {
		name    string
		raw     string
		wantErr error
	}{
		{"valid turn ipv4 udp", "turn:127.0.0.1:3478?transport=udp", nil},
		{"valid turns hostname tcp", "turns:turn.example.com:5349?transport=tcp", nil},
		{"valid turn without port or query", "turn:turn.example.com", nil},
		{"valid uppercase scheme and query", "TURNS:turn.example.com:443?TRANSPORT=TCP", nil},
		{"valid ipv6 bracketed with port", "turn:[2001:db8::1]:3478?transport=udp", nil},
		{"valid ipv6 bracketed without port", "turns:[2001:db8::1]", nil},
		{"reject stun scheme", "stun:stun.example.com:3478", call.ErrInvalidTurnURL},
		{"reject stuns scheme", "stuns:stun.example.com:5349", call.ErrInvalidTurnURL},
		{"reject empty", "", call.ErrInvalidTurnURL},
		{"reject surrounding whitespace", " turn:turn.example.com:3478 ", call.ErrInvalidTurnURL},
		{"reject path slash", "turn:turn.example.com:3478/path", call.ErrInvalidTurnURL},
		{"reject userinfo at-sign", "turn:user@turn.example.com:3478", call.ErrInvalidTurnURL},
		{"reject unsupported query", "turn:turn.example.com:3478?transport=sctp", call.ErrInvalidTurnURL},
		{"reject extra query", "turn:turn.example.com:3478?transport=udp&foo=bar", call.ErrInvalidTurnURL},
		{"reject port zero", "turn:turn.example.com:0", call.ErrInvalidTurnURL},
		{"reject leading zero port", "turn:turn.example.com:03478", call.ErrInvalidTurnURL},
		{"reject empty port", "turn:turn.example.com:", call.ErrInvalidTurnURL},
		{"reject ipv6 empty port", "turn:[2001:db8::1]:", call.ErrInvalidTurnURL},
		{"reject port overflow", "turn:turn.example.com:65536", call.ErrInvalidTurnURL},
		{"reject ipv6 zone", "turn:[fe80::1%eth0]:3478", call.ErrInvalidTurnURL},
		{"reject ipv4-mapped ipv6", "turn:[::ffff:192.0.2.1]:3478", call.ErrInvalidTurnURL},
		{"reject invalid numeric ipv4 octets", "turn:999.999.999.999:3478", call.ErrInvalidTurnURL},
		{"reject invalid ipv4 256", "turn:127.0.0.256:3478", call.ErrInvalidTurnURL},
		{"reject five-octet numeric host", "turn:1.2.3.4.5:3478", call.ErrInvalidTurnURL},
		{"reject leading hyphen label", "turn:-bad.example.com:3478", call.ErrInvalidTurnURL},
		{"reject trailing hyphen label", "turn:bad-.example.com:3478", call.ErrInvalidTurnURL},
		{"reject host exceeding 253 chars", "turn:" + host254 + ":3478", call.ErrInvalidTurnURL},
		{"reject empty host", "turn::3478", call.ErrInvalidTurnURL},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := call.ValidateTurnServerURL(tc.raw)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("ValidateTurnServerURL(%q) = %v, want %v", tc.raw, err, tc.wantErr)
			}
		})
	}
}

func TestValidateSessionCredentials(t *testing.T) {
	valid := call.SessionCredentials{
		ICEServers: []call.ICEServer{
			{
				URLs:       []string{"turns:turn.example.com:5349?transport=tcp"},
				Username:   "temp-user",
				Credential: "temp-secret",
			},
		},
		TTLSeconds: 300,
	}
	if err := call.ValidateSessionCredentials(valid); err != nil {
		t.Fatalf("expected valid credentials, got %v", err)
	}

	atMin := valid
	atMin.TTLSeconds = call.MinTurnTTLSeconds
	if err := call.ValidateSessionCredentials(atMin); err != nil {
		t.Fatalf("expected min TTL valid, got %v", err)
	}

	atMax := valid
	atMax.TTLSeconds = call.MaxTurnTTLSeconds
	if err := call.ValidateSessionCredentials(atMax); err != nil {
		t.Fatalf("expected max TTL valid, got %v", err)
	}

	cases := []struct {
		name    string
		creds   call.SessionCredentials
		wantErr error
	}{
		{
			name:    "ttl below min",
			creds:   call.SessionCredentials{ICEServers: valid.ICEServers, TTLSeconds: 59},
			wantErr: call.ErrInvalidTurnTTL,
		},
		{
			name:    "ttl above max",
			creds:   call.SessionCredentials{ICEServers: valid.ICEServers, TTLSeconds: 601},
			wantErr: call.ErrInvalidTurnTTL,
		},
		{
			name:    "empty ice servers",
			creds:   call.SessionCredentials{ICEServers: nil, TTLSeconds: 300},
			wantErr: call.ErrInvalidCredentials,
		},
		{
			name: "empty urls list",
			creds: call.SessionCredentials{
				ICEServers: []call.ICEServer{{URLs: nil, Username: "u", Credential: "c"}},
				TTLSeconds: 300,
			},
			wantErr: call.ErrInvalidTurnURL,
		},
		{
			name: "mixed stun and turn urls rejected",
			creds: call.SessionCredentials{
				ICEServers: []call.ICEServer{{
					URLs:       []string{"turns:turn.example.com:5349?transport=tcp", "stun:stun.example.com:3478"},
					Username:   "u",
					Credential: "c",
				}},
				TTLSeconds: 300,
			},
			wantErr: call.ErrInvalidTurnURL,
		},
		{
			name: "empty username rejected",
			creds: call.SessionCredentials{
				ICEServers: []call.ICEServer{{
					URLs:       []string{"turn:turn.example.com:3478?transport=udp"},
					Username:   "   ",
					Credential: "c",
				}},
				TTLSeconds: 300,
			},
			wantErr: call.ErrInvalidCredentials,
		},
		{
			name: "empty credential rejected",
			creds: call.SessionCredentials{
				ICEServers: []call.ICEServer{{
					URLs:       []string{"turn:turn.example.com:3478?transport=udp"},
					Username:   "u",
					Credential: "",
				}},
				TTLSeconds: 300,
			},
			wantErr: call.ErrInvalidCredentials,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := call.ValidateSessionCredentials(tc.creds)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("ValidateSessionCredentials() = %v, want %v", err, tc.wantErr)
			}
		})
	}
}
