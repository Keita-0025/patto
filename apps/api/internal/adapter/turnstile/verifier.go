package turnstile

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	DefaultEndpoint  = "https://challenges.cloudflare.com/turnstile/v0/siteverify"
	DefaultTimeout   = 5 * time.Second
	MaxTokenBytes    = 2048
	MaxResponseBytes = 64 * 1024

	maxReportedErrorCodes = 8
	maxErrorCodeLen       = 64
)

var (
	ErrEmptySecret          = errors.New("turnstile: secret is required")
	ErrInvalidEndpoint      = errors.New("turnstile: endpoint must be a valid https URL")
	ErrInvalidConfig        = errors.New("turnstile: invalid configuration")
	ErrNilContext           = errors.New("turnstile: context is required")
	ErrInvalidToken         = errors.New("turnstile: invalid token")
	ErrRedirectNotAllowed   = errors.New("turnstile: redirects are not allowed")
	ErrRequestFailed        = errors.New("turnstile: verification request failed")
	ErrUnexpectedStatus     = errors.New("turnstile: unexpected response status")
	ErrResponseTooLarge     = errors.New("turnstile: response body exceeds limit")
	ErrInvalidResponse      = errors.New("turnstile: invalid verification response")
	ErrVerificationRejected = errors.New("turnstile: verification rejected")
	ErrHostnameMismatch     = errors.New("turnstile: hostname mismatch")
	ErrActionMismatch       = errors.New("turnstile: action mismatch")
)

type Verifier interface {
	Verify(ctx context.Context, token string, remoteIP string) error
}

var (
	_ Verifier = (*NoopVerifier)(nil)
	_ Verifier = (*HTTPVerifier)(nil)
)

type NoopVerifier struct{}

func NewNoopVerifier() *NoopVerifier {
	return &NoopVerifier{}
}

func (v *NoopVerifier) Verify(_ context.Context, _ string, _ string) error {
	return nil
}

type Config struct {
	Secret           SecretString
	ExpectedHostname string
	ExpectedAction   string
	Endpoint         string
	Timeout          time.Duration
	HTTPClient       *http.Client
}

type HTTPVerifier struct {
	secret           SecretString
	expectedHostname string
	expectedAction   string
	endpoint         string
	client           *http.Client
}

type siteVerifyResponse struct {
	Success    bool     `json:"success"`
	Hostname   string   `json:"hostname"`
	Action     string   `json:"action"`
	ErrorCodes []string `json:"error-codes"`
}

func NewHTTPVerifier(cfg Config) (*HTTPVerifier, error) {
	if strings.TrimSpace(cfg.Secret.expose()) == "" {
		return nil, ErrEmptySecret
	}
	if cfg.Timeout < 0 {
		return nil, ErrInvalidConfig
	}

	var expectedHostname string
	if cfg.ExpectedHostname != "" {
		expectedHostname = strings.ToLower(strings.TrimSpace(cfg.ExpectedHostname))
		if expectedHostname == "" {
			return nil, ErrInvalidConfig
		}
	}

	var expectedAction string
	if cfg.ExpectedAction != "" {
		if strings.TrimSpace(cfg.ExpectedAction) == "" {
			return nil, ErrInvalidConfig
		}
		expectedAction = cfg.ExpectedAction
	}

	rawEndpoint := cfg.Endpoint
	if rawEndpoint == "" {
		rawEndpoint = DefaultEndpoint
	}
	endpoint, err := validateEndpoint(rawEndpoint)
	if err != nil {
		return nil, err
	}

	var client http.Client
	if cfg.HTTPClient != nil {
		client = *cfg.HTTPClient
	}
	if cfg.Timeout > 0 {
		client.Timeout = cfg.Timeout
	} else if client.Timeout <= 0 {
		client.Timeout = DefaultTimeout
	}
	client.Jar = nil
	client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return ErrRedirectNotAllowed
	}

	return &HTTPVerifier{
		secret:           cfg.Secret,
		expectedHostname: expectedHostname,
		expectedAction:   expectedAction,
		endpoint:         endpoint,
		client:           &client,
	}, nil
}

func validateEndpoint(raw string) (string, error) {
	if raw == "" || strings.TrimSpace(raw) != raw {
		return "", ErrInvalidEndpoint
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", ErrInvalidEndpoint
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return "", ErrInvalidEndpoint
	}
	if u.Host == "" || u.Hostname() == "" || u.User != nil {
		return "", ErrInvalidEndpoint
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(raw, "#") {
		return "", ErrInvalidEndpoint
	}
	return u.String(), nil
}

func (v *HTTPVerifier) Verify(ctx context.Context, token string, remoteIP string) error {
	if v == nil || v.client == nil || v.secret.IsEmpty() {
		return ErrInvalidConfig
	}
	if ctx == nil {
		return ErrNilContext
	}
	if len(token) == 0 || len(token) > MaxTokenBytes || strings.TrimSpace(token) == "" {
		return ErrInvalidToken
	}

	form := url.Values{}
	form.Set("secret", v.secret.expose())
	form.Set("response", token)
	if ip := strings.TrimSpace(remoteIP); ip != "" {
		form.Set("remoteip", ip)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, v.endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return ErrRequestFailed
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := v.client.Do(req)
	if resp != nil && resp.Body != nil {
		defer func() {
			_ = resp.Body.Close()
		}()
	}
	if err != nil {
		if errors.Is(err, ErrRedirectNotAllowed) {
			return ErrRedirectNotAllowed
		}
		var urlErr *url.Error
		if errors.As(err, &urlErr) && urlErr.Err != nil {
			return fmt.Errorf("%w: %w", ErrRequestFailed, urlErr.Err)
		}
		return ErrRequestFailed
	}
	if resp == nil || resp.Body == nil {
		return ErrInvalidResponse
	}

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, MaxResponseBytes))
		return fmt.Errorf("%w: status %d", ErrUnexpectedStatus, resp.StatusCode)
	}

	rawBody, err := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBytes+1))
	if err != nil {
		return fmt.Errorf("%w: %w", ErrRequestFailed, err)
	}
	if len(rawBody) > MaxResponseBytes {
		return ErrResponseTooLarge
	}

	trimmed := bytes.TrimSpace(rawBody)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return ErrInvalidResponse
	}

	var payload siteVerifyResponse
	if err = json.Unmarshal(trimmed, &payload); err != nil {
		return ErrInvalidResponse
	}

	if !payload.Success {
		codes := sanitizeErrorCodes(payload.ErrorCodes)
		if len(codes) == 0 {
			return ErrVerificationRejected
		}
		return fmt.Errorf("%w: %s", ErrVerificationRejected, strings.Join(codes, ","))
	}

	if v.expectedHostname != "" {
		gotHostname := strings.ToLower(strings.TrimSpace(payload.Hostname))
		if gotHostname != v.expectedHostname {
			return ErrHostnameMismatch
		}
	}

	if v.expectedAction != "" && payload.Action != v.expectedAction {
		return ErrActionMismatch
	}

	return nil
}

func sanitizeErrorCodes(codes []string) []string {
	if len(codes) == 0 {
		return nil
	}
	out := make([]string, 0, min(len(codes), maxReportedErrorCodes))
	for _, code := range codes {
		if len(out) >= maxReportedErrorCodes {
			break
		}
		if isSafeErrorCode(code) {
			out = append(out, code)
		}
	}
	return out
}

func isSafeErrorCode(code string) bool {
	if len(code) == 0 || len(code) > maxErrorCodeLen {
		return false
	}
	for i := range len(code) {
		c := code[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' {
			continue
		}
		return false
	}
	return true
}
