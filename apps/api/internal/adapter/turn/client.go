package turn

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Keita-0025/patto/apps/api/internal/call"
)

const (
	DefaultBaseURL     = "https://rtc.live.cloudflare.com"
	DefaultTTLSeconds  = 300
	MinTTLSeconds      = 60
	MaxTTLSeconds      = 600
	DefaultHTTPTimeout = 5 * time.Second

	redactedValue    = "[REDACTED]"
	maxResponseBytes = 64 * 1024
)

var (
	ErrInvalidConfig   = errors.New("turn: invalid config")
	ErrInvalidTTL      = errors.New("turn: ttl must be between 60 and 600 seconds")
	ErrInvalidTimeout  = errors.New("turn: http timeout must be positive")
	ErrInvalidSubject  = errors.New("turn: room id and user id are required")
	ErrRateLimited     = errors.New("turn: credential issuance rate limited")
	ErrUpstreamStatus  = errors.New("turn: upstream returned non-success status")
	ErrInvalidResponse = errors.New("turn: invalid credentials response")
)

var _ call.Provider = (*Client)(nil)

// SecretString stores the raw value in a closure so reflect-based fmt formatting of
// structs containing unexported SecretString fields cannot print the plaintext secret.
type SecretString struct {
	reveal func() string
}

func NewSecretString(raw string) SecretString {
	if raw == "" {
		return SecretString{}
	}
	v := raw
	return SecretString{
		reveal: func() string { return v },
	}
}

func (s SecretString) raw() string {
	if s.reveal == nil {
		return ""
	}
	return s.reveal()
}

func (s SecretString) IsEmpty() bool {
	return strings.TrimSpace(s.raw()) == ""
}

func (s SecretString) String() string {
	return redactedValue
}

func (s SecretString) GoString() string {
	return redactedValue
}

func (s SecretString) MarshalJSON() ([]byte, error) {
	return []byte(`"` + redactedValue + `"`), nil
}

func (s SecretString) MarshalText() ([]byte, error) {
	return []byte(redactedValue), nil
}

func (s SecretString) LogValue() slog.Value {
	return slog.StringValue(redactedValue)
}

type UpstreamError struct {
	StatusCode int
}

func (e *UpstreamError) Error() string {
	return fmt.Sprintf("turn: upstream returned HTTP %d", e.StatusCode)
}

func (e *UpstreamError) Unwrap() error {
	return ErrUpstreamStatus
}

type RateLimiter interface {
	Allow(ctx context.Context, roomID string, userID string) error
}

type RateLimitFunc func(ctx context.Context, roomID string, userID string) error

func (f RateLimitFunc) Allow(ctx context.Context, roomID string, userID string) error {
	return f(ctx, roomID, userID)
}

type Config struct {
	KeyID       string
	APIToken    SecretString
	BaseURL     string
	TTLSeconds  int
	Timeout     time.Duration
	HTTPClient  *http.Client
	RateLimiter RateLimiter
}

type Client struct {
	endpoint    string
	apiToken    SecretString
	ttlSeconds  int
	httpClient  *http.Client
	rateLimiter RateLimiter
}

func (c *Client) String() string {
	if c == nil {
		return "turn.Client<nil>"
	}
	return fmt.Sprintf("turn.Client{endpoint:%q, ttlSeconds:%d, apiToken:%s}", c.endpoint, c.ttlSeconds, redactedValue)
}

func (c *Client) GoString() string {
	return c.String()
}

func (c *Client) LogValue() slog.Value {
	return slog.StringValue(c.String())
}

func NewClient(cfg Config) (*Client, error) {
	keyID := strings.TrimSpace(cfg.KeyID)
	if !isValidKeyID(keyID) {
		return nil, fmt.Errorf("%w: invalid turn key id", ErrInvalidConfig)
	}
	if !isValidAPIToken(cfg.APIToken.raw()) {
		return nil, fmt.Errorf("%w: invalid turn api token", ErrInvalidConfig)
	}

	ttl := cfg.TTLSeconds
	if ttl == 0 {
		ttl = DefaultTTLSeconds
	}
	if ttl < MinTTLSeconds || ttl > MaxTTLSeconds {
		return nil, ErrInvalidTTL
	}

	baseURL, err := normalizeBaseURL(cfg.BaseURL)
	if err != nil {
		return nil, err
	}

	httpClient, err := buildHTTPClient(cfg.HTTPClient, cfg.Timeout)
	if err != nil {
		return nil, err
	}

	endpoint := baseURL + "/v1/turn/keys/" + url.PathEscape(keyID) + "/credentials/generate"
	return &Client{
		endpoint:    endpoint,
		apiToken:    cfg.APIToken,
		ttlSeconds:  ttl,
		httpClient:  httpClient,
		rateLimiter: cfg.RateLimiter,
	}, nil
}

func (c *Client) TTLSeconds() int {
	if c == nil {
		return 0
	}
	return c.ttlSeconds
}

func (c *Client) IssueCredentials(ctx context.Context, roomID string, userID string) (call.SessionCredentials, error) {
	if c == nil || c.httpClient == nil || c.endpoint == "" || !isValidAPIToken(c.apiToken.raw()) {
		return call.SessionCredentials{}, ErrInvalidConfig
	}
	if c.ttlSeconds < MinTTLSeconds || c.ttlSeconds > MaxTTLSeconds {
		return call.SessionCredentials{}, ErrInvalidTTL
	}
	if !isValidIdentifier(roomID) || !isValidIdentifier(userID) {
		return call.SessionCredentials{}, ErrInvalidSubject
	}

	if c.rateLimiter != nil {
		if err := c.rateLimiter.Allow(ctx, roomID, userID); err != nil {
			if errors.Is(err, ErrRateLimited) {
				return call.SessionCredentials{}, err
			}
			return call.SessionCredentials{}, fmt.Errorf("%w: %w", ErrRateLimited, err)
		}
	}

	reqBody, err := json.Marshal(generateCredentialsRequest{TTL: c.ttlSeconds})
	if err != nil {
		return call.SessionCredentials{}, fmt.Errorf("turn: marshal request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(reqBody))
	if err != nil {
		return call.SessionCredentials{}, fmt.Errorf("turn: build request: %w", err)
	}
	secretRaw := c.apiToken.raw()
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+secretRaw)

	resp, err := c.httpClient.Do(req)
	if resp != nil && resp.Body != nil {
		defer func() {
			_ = resp.Body.Close()
		}()
	}
	if err != nil {
		return call.SessionCredentials{}, sanitizeTransportError(err, secretRaw)
	}

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return call.SessionCredentials{}, &UpstreamError{StatusCode: resp.StatusCode}
	}

	rawBody, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return call.SessionCredentials{}, fmt.Errorf("turn: read response: %w", err)
	}
	if len(rawBody) > maxResponseBytes {
		return call.SessionCredentials{}, fmt.Errorf("%w: response too large", ErrInvalidResponse)
	}

	servers, err := parseCloudflareICEServers(rawBody)
	if err != nil {
		return call.SessionCredentials{}, err
	}

	return call.SessionCredentials{
		ICEServers: servers,
		TTLSeconds: c.ttlSeconds,
	}, nil
}

type generateCredentialsRequest struct {
	TTL int `json:"ttl"`
}

type cloudflareResponse struct {
	ICEServers json.RawMessage `json:"iceServers"`
}

type rawICEServer struct {
	URLs       json.RawMessage `json:"urls"`
	Username   string          `json:"username"`
	Credential string          `json:"credential"`
}

func parseCloudflareICEServers(body []byte) ([]call.ICEServer, error) {
	var envelope cloudflareResponse
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, fmt.Errorf("%w: decode response", ErrInvalidResponse)
	}
	raw := bytes.TrimSpace(envelope.ICEServers)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil, fmt.Errorf("%w: missing iceServers", ErrInvalidResponse)
	}

	// Cloudflare /credentials/generate returns iceServers as a single object, while
	// /credentials/generate-ice-servers returns an array; accept both shapes.
	var entries []rawICEServer
	switch raw[0] {
	case '{':
		var single rawICEServer
		if err := json.Unmarshal(raw, &single); err != nil {
			return nil, fmt.Errorf("%w: decode iceServers object", ErrInvalidResponse)
		}
		entries = []rawICEServer{single}
	case '[':
		if err := json.Unmarshal(raw, &entries); err != nil {
			return nil, fmt.Errorf("%w: decode iceServers list", ErrInvalidResponse)
		}
	default:
		return nil, fmt.Errorf("%w: unexpected iceServers JSON type", ErrInvalidResponse)
	}

	servers := make([]call.ICEServer, 0, len(entries))
	for _, entry := range entries {
		urls, err := parseRawURLs(entry.URLs)
		if err != nil {
			return nil, err
		}
		turnURLs := filterTurnURLs(urls)
		if len(turnURLs) == 0 {
			continue
		}
		if strings.TrimSpace(entry.Username) == "" || strings.TrimSpace(entry.Credential) == "" {
			return nil, fmt.Errorf("%w: missing turn username or credential", ErrInvalidResponse)
		}
		servers = append(servers, call.ICEServer{
			URLs:       turnURLs,
			Username:   entry.Username,
			Credential: entry.Credential,
		})
	}
	if len(servers) == 0 {
		return nil, fmt.Errorf("%w: no relay turn servers returned", ErrInvalidResponse)
	}
	return servers, nil
}

func parseRawURLs(raw json.RawMessage) ([]string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, fmt.Errorf("%w: missing iceServer urls", ErrInvalidResponse)
	}
	switch trimmed[0] {
	case '"':
		var single string
		if err := json.Unmarshal(trimmed, &single); err != nil {
			return nil, fmt.Errorf("%w: decode url string", ErrInvalidResponse)
		}
		return []string{single}, nil
	case '[':
		var list []string
		if err := json.Unmarshal(trimmed, &list); err != nil {
			return nil, fmt.Errorf("%w: decode url list", ErrInvalidResponse)
		}
		return list, nil
	default:
		return nil, fmt.Errorf("%w: invalid urls type", ErrInvalidResponse)
	}
}

func filterTurnURLs(rawURLs []string) []string {
	out := make([]string, 0, len(rawURLs))
	for _, raw := range rawURLs {
		if cleaned, ok := validateTurnURL(raw); ok {
			out = append(out, cleaned)
		}
	}
	return out
}

func validateTurnURL(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || !isPrintableASCIINoSpace(trimmed) || strings.ContainsAny(trimmed, "/@#\\") {
		return "", false
	}
	lower := strings.ToLower(trimmed)
	var rest string
	switch {
	case strings.HasPrefix(lower, "turns:"):
		rest = trimmed[len("turns:"):]
	case strings.HasPrefix(lower, "turn:"):
		rest = trimmed[len("turn:"):]
	default:
		return "", false
	}

	hostPart := rest
	if qIdx := strings.IndexByte(rest, '?'); qIdx != -1 {
		hostPart = rest[:qIdx]
		query := strings.ToLower(rest[qIdx+1:])
		if query != "transport=udp" && query != "transport=tcp" {
			return "", false
		}
	}

	if strings.HasPrefix(hostPart, "[") {
		closeIdx := strings.IndexByte(hostPart, ']')
		if closeIdx <= 1 {
			return "", false
		}
		ipLiteral := hostPart[1:closeIdx]
		addr, err := netip.ParseAddr(ipLiteral)
		if err != nil || !addr.Is6() || addr.Zone() != "" {
			return "", false
		}
		after := hostPart[closeIdx+1:]
		if after != "" {
			if !strings.HasPrefix(after, ":") || !isValidPort(after[1:]) {
				return "", false
			}
		}
		return trimmed, true
	}

	host := hostPart
	if cIdx := strings.IndexByte(hostPart, ':'); cIdx != -1 {
		host = hostPart[:cIdx]
		if !isValidPort(hostPart[cIdx+1:]) {
			return "", false
		}
	}
	if !isValidHostname(host) {
		return "", false
	}
	return trimmed, true
}

func buildHTTPClient(custom *http.Client, timeout time.Duration) (*http.Client, error) {
	if timeout < 0 {
		return nil, ErrInvalidTimeout
	}
	rejectRedirect := func(*http.Request, []*http.Request) error {
		return errors.New("turn: redirects are not allowed")
	}

	if custom == nil {
		if timeout == 0 {
			timeout = DefaultHTTPTimeout
		}
		return &http.Client{
			Timeout:       timeout,
			CheckRedirect: rejectRedirect,
		}, nil
	}

	cloned := *custom
	if timeout > 0 {
		cloned.Timeout = timeout
	}
	if cloned.Timeout <= 0 {
		return nil, ErrInvalidTimeout
	}
	cloned.CheckRedirect = rejectRedirect
	return &cloned, nil
}

func normalizeBaseURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return DefaultBaseURL, nil
	}
	if strings.ContainsAny(trimmed, "?#") {
		return "", fmt.Errorf("%w: base url must not contain query or fragment", ErrInvalidConfig)
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("%w: invalid base url", ErrInvalidConfig)
	}
	hostname := parsed.Hostname()
	if hostname == "" || parsed.User != nil || parsed.ForceQuery || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", fmt.Errorf("%w: invalid base url", ErrInvalidConfig)
	}
	switch parsed.Scheme {
	case "https":
	case "http":
		if !isLoopbackHost(hostname) {
			return "", fmt.Errorf("%w: base url must use https for non-loopback hosts", ErrInvalidConfig)
		}
	default:
		return "", fmt.Errorf("%w: base url must use https", ErrInvalidConfig)
	}
	return strings.TrimRight(parsed.String(), "/"), nil
}

func isLoopbackHost(hostname string) bool {
	if strings.EqualFold(hostname, "localhost") {
		return true
	}
	addr, err := netip.ParseAddr(hostname)
	return err == nil && addr.IsLoopback()
}

func sanitizeTransportError(err error, secret string) error {
	if secret != "" && strings.Contains(err.Error(), secret) {
		return errors.New("turn: request failed")
	}
	return fmt.Errorf("turn: request failed: %w", err)
}

func isValidKeyID(raw string) bool {
	if raw == "" || strings.Contains(raw, "..") || strings.ContainsAny(raw, "/\\?#") {
		return false
	}
	return isPrintableASCIINoSpace(raw)
}

func isValidAPIToken(raw string) bool {
	if strings.TrimSpace(raw) == "" {
		return false
	}
	return !strings.ContainsAny(raw, "\r\n\x00")
}

func isValidIdentifier(raw string) bool {
	if raw == "" || strings.TrimSpace(raw) != raw {
		return false
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] <= 0x20 || raw[i] == 0x7f {
			return false
		}
	}
	return true
}

func isPrintableASCIINoSpace(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x21 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

func isValidPort(s string) bool {
	if len(s) == 0 || len(s) > 5 || s[0] < '1' || s[0] > '9' {
		return false
	}
	p, err := strconv.Atoi(s)
	return err == nil && p >= 1 && p <= 65535
}

func isValidHostname(host string) bool {
	if host == "" || len(host) > 253 {
		return false
	}
	labels := strings.Split(host, ".")
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 {
			return false
		}
		if !isAlphaNum(label[0]) || !isAlphaNum(label[len(label)-1]) {
			return false
		}
		for i := 1; i < len(label)-1; i++ {
			if !isAlphaNum(label[i]) && label[i] != '-' {
				return false
			}
		}
	}
	return true
}

func isAlphaNum(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z')
}
