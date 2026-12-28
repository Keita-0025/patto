package turn_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Keita-0025/patto/apps/api/internal/adapter/turn"
)

func TestSecretStringRedaction(t *testing.T) {
	const rawSecret = "sample-turn-parent-secret-value-not-real"
	secret := turn.NewSecretString(rawSecret)

	if secret.IsEmpty() {
		t.Fatal("expected non-empty secret")
	}
	if !(turn.SecretString{}).IsEmpty() {
		t.Fatal("expected zero SecretString to be empty")
	}
	if got := secret.String(); got != "[REDACTED]" {
		t.Fatalf("String() = %q, want [REDACTED]", got)
	}
	if got := secret.GoString(); got != "[REDACTED]" {
		t.Fatalf("GoString() = %q, want [REDACTED]", got)
	}
	if got := fmt.Sprintf("%s %v %#v", secret, secret, secret); strings.Contains(got, rawSecret) {
		t.Fatalf("fmt formatting leaked secret: %q", got)
	}

	type holder struct {
		token turn.SecretString
	}
	if got := fmt.Sprintf("%+v %#v", holder{token: secret}, holder{token: secret}); strings.Contains(got, rawSecret) {
		t.Fatalf("unexported struct field formatting leaked secret: %q", got)
	}

	client, err := turn.NewClient(turn.Config{
		KeyID:    "key-redaction",
		APIToken: secret,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if got := fmt.Sprintf("%s %+v %#v", client, client, client); strings.Contains(got, rawSecret) {
		t.Fatalf("Client formatting leaked secret: %q", got)
	}
	if got := fmt.Sprintf("%+v", *client); strings.Contains(got, rawSecret) {
		t.Fatalf("Client value formatting leaked secret: %q", got)
	}

	jsonBytes, err := json.Marshal(struct {
		Token turn.SecretString `json:"token"`
	}{Token: secret})
	if err != nil {
		t.Fatalf("json.Marshal failed: %v", err)
	}
	if strings.Contains(string(jsonBytes), rawSecret) || string(jsonBytes) != `{"token":"[REDACTED]"}` {
		t.Fatalf("json.Marshal = %s, want redacted JSON", string(jsonBytes))
	}

	textBytes, err := secret.MarshalText()
	if err != nil {
		t.Fatalf("MarshalText failed: %v", err)
	}
	if string(textBytes) != "[REDACTED]" {
		t.Fatalf("MarshalText = %q, want [REDACTED]", string(textBytes))
	}

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
	logger.Info("init", "token", secret, "client", client)
	if strings.Contains(logBuf.String(), rawSecret) {
		t.Fatalf("slog output leaked secret: %s", logBuf.String())
	}
	if !strings.Contains(logBuf.String(), "[REDACTED]") {
		t.Fatalf("expected [REDACTED] in slog output: %s", logBuf.String())
	}
}

func TestNewClientValidation(t *testing.T) {
	validToken := turn.NewSecretString("sample-token-for-validation-test")

	t.Run("default TTL is 300 seconds", func(t *testing.T) {
		client, err := turn.NewClient(turn.Config{
			KeyID:    "key-123",
			APIToken: validToken,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if client.TTLSeconds() != 300 {
			t.Fatalf("TTLSeconds() = %d, want 300", client.TTLSeconds())
		}
	})

	ttlCases := []struct {
		name    string
		ttl     int
		wantErr error
	}{
		{"min boundary 60", 60, nil},
		{"max boundary 600", 600, nil},
		{"below min 59", 59, turn.ErrInvalidTTL},
		{"above max 601", 601, turn.ErrInvalidTTL},
		{"cloudflare default 86400 rejected", 86400, turn.ErrInvalidTTL},
		{"negative rejected", -10, turn.ErrInvalidTTL},
	}

	for _, tc := range ttlCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := turn.NewClient(turn.Config{
				KeyID:      "key-123",
				APIToken:   validToken,
				TTLSeconds: tc.ttl,
			})
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
		})
	}

	configCases := []struct {
		name    string
		cfg     turn.Config
		wantErr error
	}{
		{
			name:    "empty key id",
			cfg:     turn.Config{APIToken: validToken},
			wantErr: turn.ErrInvalidConfig,
		},
		{
			name:    "path traversal in key id",
			cfg:     turn.Config{KeyID: "../other", APIToken: validToken},
			wantErr: turn.ErrInvalidConfig,
		},
		{
			name:    "empty api token",
			cfg:     turn.Config{KeyID: "key-123"},
			wantErr: turn.ErrInvalidConfig,
		},
		{
			name:    "newline in api token rejected",
			cfg:     turn.Config{KeyID: "key-123", APIToken: turn.NewSecretString("tok\r\nX-Injected: 1")},
			wantErr: turn.ErrInvalidConfig,
		},
		{
			name:    "negative timeout rejected",
			cfg:     turn.Config{KeyID: "key-123", APIToken: validToken, Timeout: -time.Second},
			wantErr: turn.ErrInvalidTimeout,
		},
		{
			name: "custom http client without timeout rejected",
			cfg: turn.Config{
				KeyID:      "key-123",
				APIToken:   validToken,
				HTTPClient: &http.Client{},
			},
			wantErr: turn.ErrInvalidTimeout,
		},
		{
			name:    "invalid base url scheme rejected",
			cfg:     turn.Config{KeyID: "key-123", APIToken: validToken, BaseURL: "ftp://example.com"},
			wantErr: turn.ErrInvalidConfig,
		},
		{
			name:    "non-loopback plaintext http rejected",
			cfg:     turn.Config{KeyID: "key-123", APIToken: validToken, BaseURL: "http://rtc.live.cloudflare.com"},
			wantErr: turn.ErrInvalidConfig,
		},
		{
			name:    "empty hostname with port rejected",
			cfg:     turn.Config{KeyID: "key-123", APIToken: validToken, BaseURL: "https://:443"},
			wantErr: turn.ErrInvalidConfig,
		},
		{
			name:    "trailing question mark ForceQuery rejected",
			cfg:     turn.Config{KeyID: "key-123", APIToken: validToken, BaseURL: "https://rtc.live.cloudflare.com?"},
			wantErr: turn.ErrInvalidConfig,
		},
		{
			name:    "base url with credentials rejected",
			cfg:     turn.Config{KeyID: "key-123", APIToken: validToken, BaseURL: "https://user:pass@example.com"},
			wantErr: turn.ErrInvalidConfig,
		},
	}

	for _, tc := range configCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := turn.NewClient(tc.cfg)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestIssueCredentialsSuccessAndStunStripping(t *testing.T) {
	const rawSecret = "unit-test-bearer-secret-never-leak"

	var gotMethod string
	var gotPath string
	var gotAuth string
	var gotBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		bodyBytes, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if err := json.Unmarshal(bodyBytes, &gotBody); err != nil {
			t.Errorf("decode request body: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"iceServers": {
				"urls": [
					"stun:stun.cloudflare.com:3478",
					"turn:turn.cloudflare.com:3478?transport=udp",
					"turn:turn.cloudflare.com:3478?transport=tcp",
					"turns:turn.cloudflare.com:5349?transport=tcp"
				],
				"username": "ephemeral-user",
				"credential": "ephemeral-pass"
			}
		}`))
	}))
	defer srv.Close()

	client, err := turn.NewClient(turn.Config{
		KeyID:      "cf-turn-key-01",
		APIToken:   turn.NewSecretString(rawSecret),
		BaseURL:    srv.URL,
		TTLSeconds: 0,
		Timeout:    2 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}

	creds, err := client.IssueCredentials(context.Background(), "room-1", "user-1")
	if err != nil {
		t.Fatalf("IssueCredentials failed: %v", err)
	}

	if gotMethod != http.MethodPost {
		t.Fatalf("method = %q, want POST", gotMethod)
	}
	if gotPath != "/v1/turn/keys/cf-turn-key-01/credentials/generate" {
		t.Fatalf("path = %q", gotPath)
	}
	if gotAuth != "Bearer "+rawSecret {
		t.Fatalf("Authorization header mismatch")
	}
	if gotTTL, ok := gotBody["ttl"].(float64); !ok || int(gotTTL) != 300 {
		t.Fatalf("request ttl = %#v, want 300", gotBody["ttl"])
	}
	if creds.TTLSeconds != 300 {
		t.Fatalf("TTLSeconds = %d, want 300", creds.TTLSeconds)
	}
	if len(creds.ICEServers) != 1 {
		t.Fatalf("len(ICEServers) = %d, want 1", len(creds.ICEServers))
	}
	wantURLs := []string{
		"turn:turn.cloudflare.com:3478?transport=udp",
		"turn:turn.cloudflare.com:3478?transport=tcp",
		"turns:turn.cloudflare.com:5349?transport=tcp",
	}
	if len(creds.ICEServers[0].URLs) != len(wantURLs) {
		t.Fatalf("urls = %#v, want %#v", creds.ICEServers[0].URLs, wantURLs)
	}
	for i, want := range wantURLs {
		if creds.ICEServers[0].URLs[i] != want {
			t.Fatalf("urls[%d] = %q, want %q", i, creds.ICEServers[0].URLs[i], want)
		}
	}
	if creds.ICEServers[0].Username != "ephemeral-user" || creds.ICEServers[0].Credential != "ephemeral-pass" {
		t.Fatalf("unexpected credentials: %+v", creds.ICEServers[0])
	}
}

func TestIssueCredentialsArrayAndIPv6Response(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"iceServers": [
				{"urls": ["stun:stun.cloudflare.com:3478"]},
				{"urls": ["turns:[2001:db8::1]:5349?transport=tcp", "turn:evil.com/path", "turn:user@evil.com", "turn:evil.com?transport=sctp", "turn:host:99999"], "username": "u2", "credential": "p2"}
			]
		}`))
	}))
	defer srv.Close()

	client, err := turn.NewClient(turn.Config{
		KeyID:      "key-arr",
		APIToken:   turn.NewSecretString("sample-token-arr"),
		BaseURL:    srv.URL,
		TTLSeconds: 120,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	creds, err := client.IssueCredentials(context.Background(), "room-2", "user-2")
	if err != nil {
		t.Fatalf("IssueCredentials: %v", err)
	}
	if creds.TTLSeconds != 120 || len(creds.ICEServers) != 1 || len(creds.ICEServers[0].URLs) != 1 || creds.ICEServers[0].URLs[0] != "turns:[2001:db8::1]:5349?transport=tcp" {
		t.Fatalf("unexpected creds: %+v", creds)
	}
}

func TestIssueCredentialsRejectsRedirectEvenWithCustomCheckRedirect(t *testing.T) {
	const rawSecret = "redirect-guard-secret-value"
	var targetHits atomic.Int32

	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		targetHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/steal", http.StatusFound)
	}))
	defer redirector.Close()

	customClient := &http.Client{
		Timeout: 2 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return nil
		},
	}

	client, err := turn.NewClient(turn.Config{
		KeyID:      "key-redir",
		APIToken:   turn.NewSecretString(rawSecret),
		BaseURL:    redirector.URL,
		HTTPClient: customClient,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	_, err = client.IssueCredentials(context.Background(), "room-1", "user-1")
	if err == nil {
		t.Fatal("expected redirect error")
	}
	if targetHits.Load() != 0 {
		t.Fatalf("redirect target was unexpectedly hit %d times", targetHits.Load())
	}
	if strings.Contains(err.Error(), rawSecret) {
		t.Fatalf("redirect error leaked secret: %q", err.Error())
	}
}

func TestIssueCredentialsInvalidResponsesAndSizeLimit(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{name: "malformed json", body: "{not-json"},
		{name: "missing iceServers", body: `{}`},
		{name: "null iceServers", body: `{"iceServers":null}`},
		{name: "missing username", body: `{"iceServers":{"urls":["turns:turn.cloudflare.com:5349?transport=tcp"],"username":"","credential":"p"}}`},
		{name: "missing credential", body: `{"iceServers":{"urls":["turns:turn.cloudflare.com:5349?transport=tcp"],"username":"u","credential":"  "}}`},
		{name: "only invalid turn urls", body: `{"iceServers":{"urls":["turn:host:99999","turn:evil.com/x","turn:host?transport=sctp"],"username":"u","credential":"p"}}`},
		{name: "oversized response", body: `{"iceServers":{"urls":["turns:turn.cloudflare.com:5349?transport=tcp"],"username":"u","credential":"` + strings.Repeat("a", 70*1024) + `"}}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			client, err := turn.NewClient(turn.Config{
				KeyID:    "key-inv",
				APIToken: turn.NewSecretString("sample-token-inv"),
				BaseURL:  srv.URL,
			})
			if err != nil {
				t.Fatalf("NewClient: %v", err)
			}

			if _, err := client.IssueCredentials(context.Background(), "room-1", "user-1"); !errors.Is(err, turn.ErrInvalidResponse) {
				t.Fatalf("expected ErrInvalidResponse, got %v", err)
			}
		})
	}
}

func TestIssueCredentialsUpstreamErrorsDoNotLeakToken(t *testing.T) {
	const rawSecret = "super-sensitive-turn-api-token-for-leak-test"

	for _, status := range []int{http.StatusUnauthorized, http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusBadGateway} {
		t.Run(fmt.Sprintf("status_%d", status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(status)
				_, _ = fmt.Fprintf(w, "upstream echoed auth header: %s", r.Header.Get("Authorization"))
			}))
			defer srv.Close()

			client, err := turn.NewClient(turn.Config{
				KeyID:    "key-err",
				APIToken: turn.NewSecretString(rawSecret),
				BaseURL:  srv.URL,
			})
			if err != nil {
				t.Fatalf("NewClient: %v", err)
			}

			_, err = client.IssueCredentials(context.Background(), "room-err", "user-err")
			if err == nil {
				t.Fatalf("expected error for HTTP %d", status)
			}
			if !errors.Is(err, turn.ErrUpstreamStatus) {
				t.Fatalf("expected ErrUpstreamStatus, got %v", err)
			}
			var upErr *turn.UpstreamError
			if !errors.As(err, &upErr) || upErr.StatusCode != status {
				t.Fatalf("expected UpstreamError with status %d, got %v", status, err)
			}
			if strings.Contains(err.Error(), rawSecret) {
				t.Fatalf("error message leaked secret: %q", err.Error())
			}
		})
	}
}

func TestIssueCredentialsRateLimiterHookAndInvalidResponses(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"iceServers":{"urls":["stun:stun.cloudflare.com:3478"]}}`))
	}))
	defer srv.Close()

	var capturedRoom, capturedUser string
	limitErr := errors.New("burst exceeded")
	mode := "wrapped"
	client, err := turn.NewClient(turn.Config{
		KeyID:    "key-rl",
		APIToken: turn.NewSecretString("sample-token-rl"),
		BaseURL:  srv.URL,
		RateLimiter: turn.RateLimitFunc(func(_ context.Context, roomID, userID string) error {
			capturedRoom = roomID
			capturedUser = userID
			switch mode {
			case "wrapped":
				return limitErr
			case "direct":
				return turn.ErrRateLimited
			default:
				return nil
			}
		}),
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	_, err = client.IssueCredentials(context.Background(), "room-9", "user-9")
	if !errors.Is(err, turn.ErrRateLimited) || !errors.Is(err, limitErr) {
		t.Fatalf("expected wrapped ErrRateLimited, got %v", err)
	}
	if capturedRoom != "room-9" || capturedUser != "user-9" {
		t.Fatalf("rate limiter received (%q, %q)", capturedRoom, capturedUser)
	}
	if hits.Load() != 0 {
		t.Fatalf("upstream should not be called when rate limited, hits=%d", hits.Load())
	}

	mode = "direct"
	_, err = client.IssueCredentials(context.Background(), "room-9", "user-9")
	if !errors.Is(err, turn.ErrRateLimited) || err.Error() != turn.ErrRateLimited.Error() {
		t.Fatalf("expected direct ErrRateLimited without double wrapping, got %v", err)
	}

	mode = "allow"
	_, err = client.IssueCredentials(context.Background(), "room-9", "user-9")
	if !errors.Is(err, turn.ErrInvalidResponse) {
		t.Fatalf("expected ErrInvalidResponse when only stun URL returned, got %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected 1 upstream hit, got %d", hits.Load())
	}
}

func TestIssueCredentialsTimeoutAndSubjectValidation(t *testing.T) {
	unblock := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
			return
		case <-unblock:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer func() {
		close(unblock)
		srv.Close()
	}()

	const rawSecret = "secret-timeout-check"
	client, err := turn.NewClient(turn.Config{
		KeyID:    "key-to",
		APIToken: turn.NewSecretString(rawSecret),
		BaseURL:  srv.URL,
		Timeout:  15 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	if _, subjectErr := client.IssueCredentials(context.Background(), "", "user-1"); !errors.Is(subjectErr, turn.ErrInvalidSubject) {
		t.Fatalf("expected ErrInvalidSubject for empty room, got %v", subjectErr)
	}
	if _, subjectErr := client.IssueCredentials(context.Background(), "room-1", " "); !errors.Is(subjectErr, turn.ErrInvalidSubject) {
		t.Fatalf("expected ErrInvalidSubject for blank user, got %v", subjectErr)
	}
	if _, subjectErr := client.IssueCredentials(context.Background(), "room 1", "user-1"); !errors.Is(subjectErr, turn.ErrInvalidSubject) {
		t.Fatalf("expected ErrInvalidSubject for embedded space, got %v", subjectErr)
	}

	_, err = client.IssueCredentials(context.Background(), "room-1", "user-1")
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}
	var netErr net.Error
	if !errors.As(err, &netErr) || !netErr.Timeout() {
		t.Fatalf("expected net.Error with Timeout()=true, got %v", err)
	}
	if strings.Contains(err.Error(), rawSecret) {
		t.Fatalf("timeout error leaked secret: %q", err.Error())
	}
}
