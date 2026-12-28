package call

import (
	"errors"
	"net/netip"
	"strconv"
	"strings"
)

const (
	MinTurnTTLSeconds = 60
	MaxTurnTTLSeconds = 600
)

var (
	ErrInvalidCredentials = errors.New("call: invalid turn credentials")
	ErrInvalidTurnURL     = errors.New("call: invalid turn server url")
	ErrInvalidTurnTTL     = errors.New("call: turn ttl out of range")
)

func isPrintableASCIINoSpace(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 0x21 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isValidTurnHost(host string) bool {
	if host == "" || len(host) > 253 {
		return false
	}
	labels := strings.Split(host, ".")
	if isAllDigits(labels[len(labels)-1]) {
		addr, err := netip.ParseAddr(host)
		return err == nil && addr.Is4()
	}
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 {
			return false
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if (c >= '0' && c <= '9') || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '-' {
				continue
			}
			return false
		}
	}
	return true
}

func isValidPort(raw string) bool {
	if !isPositiveDecimal(raw) {
		return false
	}
	port, err := strconv.Atoi(raw)
	return err == nil && port >= 1 && port <= 65535
}

// ValidateTurnServerURL enforces RFC 7065 turn:/turns: URI syntax so stun: or malformed URLs are never issued.
func ValidateTurnServerURL(raw string) error {
	if raw == "" || strings.TrimSpace(raw) != raw || !isPrintableASCIINoSpace(raw) {
		return ErrInvalidTurnURL
	}
	if strings.ContainsAny(raw, "/@#\\") {
		return ErrInvalidTurnURL
	}
	lower := strings.ToLower(raw)
	var rest string
	switch {
	case strings.HasPrefix(lower, "turns:"):
		rest = raw[len("turns:"):]
	case strings.HasPrefix(lower, "turn:"):
		rest = raw[len("turn:"):]
	default:
		return ErrInvalidTurnURL
	}

	hostPart := rest
	if qIdx := strings.IndexByte(rest, '?'); qIdx != -1 {
		hostPart = rest[:qIdx]
		query := strings.ToLower(rest[qIdx+1:])
		if query != "transport=udp" && query != "transport=tcp" {
			return ErrInvalidTurnURL
		}
	}

	if strings.HasPrefix(hostPart, "[") {
		closeIdx := strings.IndexByte(hostPart, ']')
		if closeIdx <= 1 {
			return ErrInvalidTurnURL
		}
		ipRaw := hostPart[1:closeIdx]
		if strings.Contains(ipRaw, "%") {
			return ErrInvalidTurnURL
		}
		addr, err := netip.ParseAddr(ipRaw)
		if err != nil || !addr.Is6() || addr.Is4In6() || addr.Zone() != "" {
			return ErrInvalidTurnURL
		}
		after := hostPart[closeIdx+1:]
		if after != "" {
			if !strings.HasPrefix(after, ":") || !isValidPort(after[1:]) {
				return ErrInvalidTurnURL
			}
		}
		return nil
	}

	host := hostPart
	if cIdx := strings.IndexByte(hostPart, ':'); cIdx != -1 {
		host = hostPart[:cIdx]
		if !isValidPort(hostPart[cIdx+1:]) {
			return ErrInvalidTurnURL
		}
	}
	if !isValidTurnHost(host) {
		return ErrInvalidTurnURL
	}
	return nil
}

func ValidateSessionCredentials(creds SessionCredentials) error {
	if creds.TTLSeconds < MinTurnTTLSeconds || creds.TTLSeconds > MaxTurnTTLSeconds {
		return ErrInvalidTurnTTL
	}
	if len(creds.ICEServers) == 0 {
		return ErrInvalidCredentials
	}
	for _, srv := range creds.ICEServers {
		if len(srv.URLs) == 0 {
			return ErrInvalidTurnURL
		}
		for _, rawURL := range srv.URLs {
			if err := ValidateTurnServerURL(rawURL); err != nil {
				return err
			}
		}
		if strings.TrimSpace(srv.Username) == "" || strings.TrimSpace(srv.Credential) == "" {
			return ErrInvalidCredentials
		}
	}
	return nil
}
