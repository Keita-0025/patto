package turnstile_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Keita-0025/patto/apps/api/internal/adapter/turnstile"
)

const (
	testRawSecret = "0x4AAAAAAA_super_secret_turnstile_key"
	testRawToken  = "0.turnstile_sample_token_payload_abcdef"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type errReadCloser struct {
	err error
}

func (e errReadCloser) Read(_ []byte) (int, error) {
	return 0, e.err
}

func (e errReadCloser) Close() error {
	return nil
}

func newTestVerifier(t *testing.T, srv *httptest.Server, modify func(*turnstile.Config)) *turnstile.HTTPVerifier {
	t.Helper()
	cfg := turnstile.Config{
		Secret:     turnstile.NewSecretString(testRawSecret),
		Endpoint:   srv.URL,
		HTTPClient: srv.Client(),
	}
	if modify != nil {
		modify(&cfg)
	}
	v, err := turnstile.NewHTTPVerifier(cfg)
	if err != nil {
		t.Fatalf("NewHTTPVerifier failed: %v", err)
	}
	return v
}

func assertNoLeak(t *testing.T, label string, output string, forbidden ...string) {
	t.Helper()
	for _, secret := range forbidden {
		if secret != "" && strings.Contains(output, secret) {
			t.Fatalf("%s leaked sensitive value", label)
		}
	}
}

func TestHTTPVerifierVerifySuccess(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name             string
		token            string
		remoteIP         string
		wantRemoteIP     string
		expectedHostname string
		expectedAction   string
		respBody         string
	}{
		{
			name:         "with remoteIP",
			token:        testRawToken,
			remoteIP:     "203.0.113.10",
			wantRemoteIP: "203.0.113.10",
			respBody:     `{"success":true,"hostname":"patto.example.com","action":"start"}`,
		},
		{
			name:         "without remoteIP",
			token:        testRawToken,
			remoteIP:     "   ",
			wantRemoteIP: "",
			respBody:     `{"success":true}`,
		},
		{
			name:             "matching hostname case-insensitively and exact action",
			token:            testRawToken,
			remoteIP:         "198.51.100.7",
			wantRemoteIP:     "198.51.100.7",
			expectedHostname: "Patto.Example.COM",
			expectedAction:   "join_queue",
			respBody:         `{"success":true,"hostname":"patto.example.com","action":"join_queue","challenge_ts":"2026-01-01T00:00:00Z"}`,
		},
		{
			name:         "token at max length boundary",
			token:        strings.Repeat("t", turnstile.MaxTokenBytes),
			remoteIP:     "",
			wantRemoteIP: "",
			respBody:     `{"success":true}`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var gotMethod, gotContentType, gotSecret, gotResponse, gotRemoteIP string
			var hasRemoteIP bool

			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotMethod = r.Method
				gotContentType = r.Header.Get("Content-Type")
				if err := r.ParseForm(); err != nil {
					http.Error(w, "bad form", http.StatusBadRequest)
					return
				}
				gotSecret = r.PostForm.Get("secret")
				gotResponse = r.PostForm.Get("response")
				_, hasRemoteIP = r.PostForm["remoteip"]
				gotRemoteIP = r.PostForm.Get("remoteip")
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.respBody))
			}))
			defer srv.Close()

			v := newTestVerifier(t, srv, func(cfg *turnstile.Config) {
				cfg.ExpectedHostname = tc.expectedHostname
				cfg.ExpectedAction = tc.expectedAction
			})

			if err := v.Verify(context.Background(), tc.token, tc.remoteIP); err != nil {
				t.Fatalf("Verify returned unexpected error: %v", err)
			}
			if gotMethod != http.MethodPost {
				t.Fatalf("method = %q, want POST", gotMethod)
			}
			if !strings.HasPrefix(gotContentType, "application/x-www-form-urlencoded") {
				t.Fatalf("Content-Type = %q, want application/x-www-form-urlencoded", gotContentType)
			}
			if gotSecret != testRawSecret {
				t.Fatalf("secret field mismatch")
			}
			if gotResponse != tc.token {
				t.Fatalf("response field mismatch")
			}
			if tc.wantRemoteIP == "" {
				if hasRemoteIP {
					t.Fatalf("expected remoteip to be omitted, got %q", gotRemoteIP)
				}
			} else if gotRemoteIP != tc.wantRemoteIP {
				t.Fatalf("remoteip = %q, want %q", gotRemoteIP, tc.wantRemoteIP)
			}
		})
	}
}

func TestHTTPVerifierVerifyRejected(t *testing.T) {
	t.Parallel()

	oversizePrefix := `{"success":true,"cdata":"`
	oversizeSuffix := `"}`
	oversizePad := turnstile.MaxResponseBytes + 1 - len(oversizePrefix) - len(oversizeSuffix)
	exactOversizeBody := oversizePrefix + strings.Repeat("x", oversizePad) + oversizeSuffix
	if len(exactOversizeBody) != turnstile.MaxResponseBytes+1 {
		t.Fatalf("oversize body len = %d, want %d", len(exactOversizeBody), turnstile.MaxResponseBytes+1)
	}

	tests := []struct {
		name             string
		expectedHostname string
		expectedAction   string
		statusCode       int
		respBody         string
		wantErr          error
		wantExactMsg     string
		wantSubstr       string
		forbidSubstrs    []string
	}{
		{
			name:       "success false with error codes",
			statusCode: http.StatusOK,
			respBody:   `{"success":false,"error-codes":["timeout-or-duplicate","invalid-input-response"]}`,
			wantErr:    turnstile.ErrVerificationRejected,
			wantSubstr: "timeout-or-duplicate,invalid-input-response",
		},
		{
			name:         "success false without error codes",
			statusCode:   http.StatusOK,
			respBody:     `{"success":false}`,
			wantErr:      turnstile.ErrVerificationRejected,
			wantExactMsg: turnstile.ErrVerificationRejected.Error(),
		},
		{
			name:          "success false sanitizes unsafe error codes",
			statusCode:    http.StatusOK,
			respBody:      fmt.Sprintf(`{"success":false,"error-codes":[%q,"bad-request","LINE\nBREAK",%q]}`, testRawSecret, strings.Repeat("a", 65)),
			wantErr:       turnstile.ErrVerificationRejected,
			wantSubstr:    "bad-request",
			forbidSubstrs: []string{"LINE", "\n", strings.Repeat("a", 65)},
		},
		{
			name:         "success false with only unsafe error codes returns bare sentinel",
			statusCode:   http.StatusOK,
			respBody:     fmt.Sprintf(`{"success":false,"error-codes":["UPPER_CASE","has space",%q]}`, strings.Repeat("b", 65)),
			wantErr:      turnstile.ErrVerificationRejected,
			wantExactMsg: turnstile.ErrVerificationRejected.Error(),
		},
		{
			name:          "success false caps reported error codes at 8",
			statusCode:    http.StatusOK,
			respBody:      `{"success":false,"error-codes":["c1","c2","c3","c4","c5","c6","c7","c8","c9","c10"]}`,
			wantErr:       turnstile.ErrVerificationRejected,
			wantSubstr:    "c1,c2,c3,c4,c5,c6,c7,c8",
			forbidSubstrs: []string{"c9", "c10"},
		},
		{
			name:             "hostname mismatch",
			expectedHostname: "patto.example.com",
			statusCode:       http.StatusOK,
			respBody:         `{"success":true,"hostname":"evil.example.com"}`,
			wantErr:          turnstile.ErrHostnameMismatch,
		},
		{
			name:             "missing hostname when expected",
			expectedHostname: "patto.example.com",
			statusCode:       http.StatusOK,
			respBody:         `{"success":true}`,
			wantErr:          turnstile.ErrHostnameMismatch,
		},
		{
			name:           "action mismatch",
			expectedAction: "join_queue",
			statusCode:     http.StatusOK,
			respBody:       `{"success":true,"action":"other_action"}`,
			wantErr:        turnstile.ErrActionMismatch,
		},
		{
			name:           "action case mismatch",
			expectedAction: "join_queue",
			statusCode:     http.StatusOK,
			respBody:       `{"success":true,"action":"JOIN_QUEUE"}`,
			wantErr:        turnstile.ErrActionMismatch,
		},
		{
			name:           "missing action when expected",
			expectedAction: "join_queue",
			statusCode:     http.StatusOK,
			respBody:       `{"success":true}`,
			wantErr:        turnstile.ErrActionMismatch,
		},
		{
			name:       "http 500",
			statusCode: http.StatusInternalServerError,
			respBody:   `{"success":true}`,
			wantErr:    turnstile.ErrUnexpectedStatus,
		},
		{
			name:       "http 400",
			statusCode: http.StatusBadRequest,
			respBody:   `{"success":false}`,
			wantErr:    turnstile.ErrUnexpectedStatus,
		},
		{
			name:       "invalid json",
			statusCode: http.StatusOK,
			respBody:   `{"success":true`,
			wantErr:    turnstile.ErrInvalidResponse,
		},
		{
			name:       "empty body",
			statusCode: http.StatusOK,
			respBody:   ``,
			wantErr:    turnstile.ErrInvalidResponse,
		},
		{
			name:       "json null",
			statusCode: http.StatusOK,
			respBody:   `null`,
			wantErr:    turnstile.ErrInvalidResponse,
		},
		{
			name:       "json array",
			statusCode: http.StatusOK,
			respBody:   `[]`,
			wantErr:    turnstile.ErrInvalidResponse,
		},
		{
			name:       "wrong success type",
			statusCode: http.StatusOK,
			respBody:   `{"success":"true"}`,
			wantErr:    turnstile.ErrInvalidResponse,
		},
		{
			name:       "trailing tokens after json",
			statusCode: http.StatusOK,
			respBody:   `{"success":true} extra`,
			wantErr:    turnstile.ErrInvalidResponse,
		},
		{
			name:       "response exceeds 64 KiB limit by 1 byte",
			statusCode: http.StatusOK,
			respBody:   exactOversizeBody,
			wantErr:    turnstile.ErrResponseTooLarge,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.statusCode)
				_, _ = w.Write([]byte(tc.respBody))
			}))
			defer srv.Close()

			v := newTestVerifier(t, srv, func(cfg *turnstile.Config) {
				cfg.ExpectedHostname = tc.expectedHostname
				cfg.ExpectedAction = tc.expectedAction
			})

			err := v.Verify(context.Background(), testRawToken, "203.0.113.20")
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Verify error = %v, want errors.Is(_, %v)", err, tc.wantErr)
			}
			if tc.wantExactMsg != "" && err.Error() != tc.wantExactMsg {
				t.Fatalf("Verify error = %q, want exact %q", err.Error(), tc.wantExactMsg)
			}
			if tc.wantSubstr != "" && !strings.Contains(err.Error(), tc.wantSubstr) {
				t.Fatalf("Verify error = %q, want substring %q", err.Error(), tc.wantSubstr)
			}
			for _, bad := range tc.forbidSubstrs {
				if strings.Contains(err.Error(), bad) {
					t.Fatalf("Verify error = %q must not contain %q", err.Error(), bad)
				}
			}
			assertNoLeak(t, tc.name, err.Error(), testRawSecret, testRawToken)
		})
	}
}

func TestHTTPVerifierAcceptsExactMaxResponseSize(t *testing.T) {
	t.Parallel()

	prefix := `{"success":true,"cdata":"`
	suffix := `"}`
	paddingLen := turnstile.MaxResponseBytes - len(prefix) - len(suffix)
	body := prefix + strings.Repeat("a", paddingLen) + suffix
	if len(body) != turnstile.MaxResponseBytes {
		t.Fatalf("body len = %d, want %d", len(body), turnstile.MaxResponseBytes)
	}

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	v := newTestVerifier(t, srv, nil)
	if err := v.Verify(context.Background(), testRawToken, ""); err != nil {
		t.Fatalf("Verify at exact max response size failed: %v", err)
	}
}

func TestHTTPVerifierRejectsInvalidTokenWithoutNetworkCall(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"success":true}`))
	}))
	defer srv.Close()

	v := newTestVerifier(t, srv, nil)

	invalidTokens := []struct {
		name  string
		token string
	}{
		{name: "empty", token: ""},
		{name: "whitespace only", token: " \t\n "},
		{name: "exceeds 2048 bytes", token: strings.Repeat("x", turnstile.MaxTokenBytes+1)},
	}

	for _, tc := range invalidTokens {
		t.Run(tc.name, func(t *testing.T) {
			err := v.Verify(context.Background(), tc.token, "203.0.113.1")
			if !errors.Is(err, turnstile.ErrInvalidToken) {
				t.Fatalf("Verify error = %v, want ErrInvalidToken", err)
			}
			assertNoLeak(t, tc.name, err.Error(), testRawSecret, tc.token)
		})
	}

	var nilCtx context.Context
	if err := v.Verify(nilCtx, testRawToken, ""); !errors.Is(err, turnstile.ErrNilContext) {
		t.Fatalf("Verify(nilCtx) error = %v, want ErrNilContext", err)
	}

	if got := calls.Load(); got != 0 {
		t.Fatalf("expected 0 HTTP calls for invalid inputs, got %d", got)
	}
}

func TestHTTPVerifierRejectsRedirect(t *testing.T) {
	t.Parallel()

	statuses := []struct {
		name string
		code int
	}{
		{name: "301 Moved Permanently", code: http.StatusMovedPermanently},
		{name: "302 Found", code: http.StatusFound},
		{name: "303 See Other", code: http.StatusSeeOther},
		{name: "307 Temporary Redirect", code: http.StatusTemporaryRedirect},
		{name: "308 Permanent Redirect", code: http.StatusPermanentRedirect},
	}

	for _, tc := range statuses {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var redirectTargetCalled atomic.Int32
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/redirected" {
					redirectTargetCalled.Add(1)
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(`{"success":true}`))
					return
				}
				http.Redirect(w, r, "/redirected", tc.code)
			}))
			defer srv.Close()

			baseClient := srv.Client()
			customCheckCalled := false
			baseClient.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
				customCheckCalled = true
				return nil
			}

			v, err := turnstile.NewHTTPVerifier(turnstile.Config{
				Secret:     turnstile.NewSecretString(testRawSecret),
				Endpoint:   srv.URL,
				HTTPClient: baseClient,
			})
			if err != nil {
				t.Fatalf("NewHTTPVerifier failed: %v", err)
			}

			err = v.Verify(context.Background(), testRawToken, "203.0.113.30")
			if !errors.Is(err, turnstile.ErrRedirectNotAllowed) {
				t.Fatalf("Verify error = %v, want ErrRedirectNotAllowed", err)
			}
			assertNoLeak(t, tc.name, err.Error(), testRawSecret, testRawToken)
			if got := redirectTargetCalled.Load(); got != 0 {
				t.Fatalf("redirect target should never be called, got %d calls", got)
			}
			if customCheckCalled {
				t.Fatalf("verifier should enforce its own redirect rejection")
			}
			if baseClient.CheckRedirect == nil || baseClient.CheckRedirect(nil, nil) != nil {
				t.Fatalf("caller HTTPClient must not be mutated")
			}
		})
	}
}

func TestHTTPVerifierContextCancelAndTimeout(t *testing.T) {
	t.Parallel()

	t.Run("canceled context before request", func(t *testing.T) {
		t.Parallel()

		var calls atomic.Int32
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			_, _ = w.Write([]byte(`{"success":true}`))
		}))
		defer srv.Close()

		v := newTestVerifier(t, srv, nil)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		err := v.Verify(ctx, testRawToken, "")
		if !errors.Is(err, context.Canceled) || !errors.Is(err, turnstile.ErrRequestFailed) {
			t.Fatalf("Verify error = %v, want ErrRequestFailed wrapping context.Canceled", err)
		}
		assertNoLeak(t, "canceled error", err.Error(), testRawSecret, testRawToken)
		if got := calls.Load(); got != 0 {
			t.Fatalf("expected 0 server calls for already-canceled context, got %d", got)
		}
	})

	t.Run("in-flight context cancel", func(t *testing.T) {
		t.Parallel()

		reached := make(chan struct{})
		unblock := make(chan struct{})
		done := make(chan struct{})
		srv := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			close(reached)
			select {
			case <-r.Context().Done():
			case <-unblock:
			}
		}))
		defer func() {
			close(done)
			close(unblock)
			srv.Close()
		}()

		v := newTestVerifier(t, srv, nil)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		go func() {
			select {
			case <-reached:
				cancel()
			case <-done:
			}
		}()

		err := v.Verify(ctx, testRawToken, "")
		if !errors.Is(err, context.Canceled) || !errors.Is(err, turnstile.ErrRequestFailed) {
			t.Fatalf("Verify error = %v, want ErrRequestFailed wrapping context.Canceled", err)
		}
		assertNoLeak(t, "in-flight cancel error", err.Error(), testRawSecret, testRawToken)
	})

	t.Run("expired context deadline", func(t *testing.T) {
		t.Parallel()

		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"success":true}`))
		}))
		defer srv.Close()

		v := newTestVerifier(t, srv, nil)
		ctx, cancel := context.WithDeadline(context.Background(), time.Unix(1, 0))
		defer cancel()

		err := v.Verify(ctx, testRawToken, "")
		if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, turnstile.ErrRequestFailed) {
			t.Fatalf("Verify error = %v, want ErrRequestFailed wrapping context.DeadlineExceeded", err)
		}
		assertNoLeak(t, "expired deadline error", err.Error(), testRawSecret, testRawToken)
	})

	t.Run("client timeout", func(t *testing.T) {
		t.Parallel()

		v, err := turnstile.NewHTTPVerifier(turnstile.Config{
			Secret:  turnstile.NewSecretString(testRawSecret),
			Timeout: time.Millisecond,
			HTTPClient: &http.Client{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					<-r.Context().Done()
					return nil, r.Context().Err()
				}),
			},
		})
		if err != nil {
			t.Fatalf("NewHTTPVerifier failed: %v", err)
		}

		err = v.Verify(context.Background(), testRawToken, "")
		if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, turnstile.ErrRequestFailed) {
			t.Fatalf("Verify error = %v, want ErrRequestFailed wrapping context.DeadlineExceeded", err)
		}
		assertNoLeak(t, "timeout error", err.Error(), testRawSecret, testRawToken)
	})

	t.Run("body read cancel classified as ErrRequestFailed", func(t *testing.T) {
		t.Parallel()

		v, err := turnstile.NewHTTPVerifier(turnstile.Config{
			Secret: turnstile.NewSecretString(testRawSecret),
			HTTPClient: &http.Client{
				Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     make(http.Header),
						Body:       errReadCloser{err: context.Canceled},
					}, nil
				}),
			},
		})
		if err != nil {
			t.Fatalf("NewHTTPVerifier failed: %v", err)
		}

		err = v.Verify(context.Background(), testRawToken, "")
		if !errors.Is(err, turnstile.ErrRequestFailed) || !errors.Is(err, context.Canceled) {
			t.Fatalf("Verify error = %v, want ErrRequestFailed wrapping context.Canceled", err)
		}
		assertNoLeak(t, "body read error", err.Error(), testRawSecret, testRawToken)
	})

	t.Run("nil response body from custom transport fails closed", func(t *testing.T) {
		t.Parallel()

		v, err := turnstile.NewHTTPVerifier(turnstile.Config{
			Secret: turnstile.NewSecretString(testRawSecret),
			HTTPClient: &http.Client{
				Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: http.StatusOK, Body: nil}, nil
				}),
			},
		})
		if err != nil {
			t.Fatalf("NewHTTPVerifier failed: %v", err)
		}

		if err = v.Verify(context.Background(), testRawToken, ""); !errors.Is(err, turnstile.ErrInvalidResponse) {
			t.Fatalf("Verify error = %v, want ErrInvalidResponse", err)
		}
	})
}

func TestNewHTTPVerifierValidation(t *testing.T) {
	t.Parallel()

	validSecret := turnstile.NewSecretString(testRawSecret)

	tests := []struct {
		name    string
		cfg     turnstile.Config
		wantErr error
	}{
		{
			name:    "empty secret",
			cfg:     turnstile.Config{},
			wantErr: turnstile.ErrEmptySecret,
		},
		{
			name:    "whitespace secret",
			cfg:     turnstile.Config{Secret: turnstile.NewSecretString("   ")},
			wantErr: turnstile.ErrEmptySecret,
		},
		{
			name:    "plaintext http endpoint",
			cfg:     turnstile.Config{Secret: validSecret, Endpoint: "http://challenges.cloudflare.com/turnstile/v0/siteverify"},
			wantErr: turnstile.ErrInvalidEndpoint,
		},
		{
			name:    "plaintext loopback http endpoint",
			cfg:     turnstile.Config{Secret: validSecret, Endpoint: "http://127.0.0.1:8080/siteverify"},
			wantErr: turnstile.ErrInvalidEndpoint,
		},
		{
			name:    "missing host endpoint",
			cfg:     turnstile.Config{Secret: validSecret, Endpoint: "https:///siteverify"},
			wantErr: turnstile.ErrInvalidEndpoint,
		},
		{
			name:    "userinfo in endpoint",
			cfg:     turnstile.Config{Secret: validSecret, Endpoint: "https://user:pass@example.com/siteverify"},
			wantErr: turnstile.ErrInvalidEndpoint,
		},
		{
			name:    "query string in endpoint",
			cfg:     turnstile.Config{Secret: validSecret, Endpoint: "https://example.com/siteverify?foo=bar"},
			wantErr: turnstile.ErrInvalidEndpoint,
		},
		{
			name:    "trailing question mark in endpoint",
			cfg:     turnstile.Config{Secret: validSecret, Endpoint: "https://example.com/siteverify?"},
			wantErr: turnstile.ErrInvalidEndpoint,
		},
		{
			name:    "fragment in endpoint",
			cfg:     turnstile.Config{Secret: validSecret, Endpoint: "https://example.com/siteverify#frag"},
			wantErr: turnstile.ErrInvalidEndpoint,
		},
		{
			name:    "empty fragment in endpoint",
			cfg:     turnstile.Config{Secret: validSecret, Endpoint: "https://example.com/siteverify#"},
			wantErr: turnstile.ErrInvalidEndpoint,
		},
		{
			name:    "control char newline in endpoint",
			cfg:     turnstile.Config{Secret: validSecret, Endpoint: "https://example.com/siteverify\n"},
			wantErr: turnstile.ErrInvalidEndpoint,
		},
		{
			name:    "control char nul in endpoint",
			cfg:     turnstile.Config{Secret: validSecret, Endpoint: "https://example.com/siteverify\x00"},
			wantErr: turnstile.ErrInvalidEndpoint,
		},
		{
			name:    "whitespace endpoint",
			cfg:     turnstile.Config{Secret: validSecret, Endpoint: "   "},
			wantErr: turnstile.ErrInvalidEndpoint,
		},
		{
			name:    "negative timeout",
			cfg:     turnstile.Config{Secret: validSecret, Timeout: -1 * time.Second},
			wantErr: turnstile.ErrInvalidConfig,
		},
		{
			name:    "whitespace expected hostname",
			cfg:     turnstile.Config{Secret: validSecret, ExpectedHostname: "   "},
			wantErr: turnstile.ErrInvalidConfig,
		},
		{
			name:    "whitespace expected action",
			cfg:     turnstile.Config{Secret: validSecret, ExpectedAction: "   "},
			wantErr: turnstile.ErrInvalidConfig,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			v, err := turnstile.NewHTTPVerifier(tc.cfg)
			if v != nil {
				t.Fatalf("expected nil verifier on error, got %v", v)
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("NewHTTPVerifier error = %v, want %v", err, tc.wantErr)
			}
			assertNoLeak(t, tc.name, err.Error(), testRawSecret)
		})
	}

	t.Run("default endpoint succeeds", func(t *testing.T) {
		t.Parallel()

		v, err := turnstile.NewHTTPVerifier(turnstile.Config{Secret: validSecret})
		if err != nil {
			t.Fatalf("NewHTTPVerifier with default endpoint failed: %v", err)
		}
		if v == nil {
			t.Fatalf("expected non-nil verifier")
		}
	})

	t.Run("zero-value HTTPVerifier fails closed", func(t *testing.T) {
		t.Parallel()

		var zero turnstile.HTTPVerifier
		if err := zero.Verify(context.Background(), testRawToken, ""); !errors.Is(err, turnstile.ErrInvalidConfig) {
			t.Fatalf("zero HTTPVerifier.Verify error = %v, want ErrInvalidConfig", err)
		}
	})

	t.Run("nil HTTPVerifier fails closed", func(t *testing.T) {
		t.Parallel()

		var nilVerifier *turnstile.HTTPVerifier
		if err := nilVerifier.Verify(context.Background(), testRawToken, ""); !errors.Is(err, turnstile.ErrInvalidConfig) {
			t.Fatalf("nil HTTPVerifier.Verify error = %v, want ErrInvalidConfig", err)
		}
	})
}

func TestSecretStringRedaction(t *testing.T) {
	t.Parallel()

	secret := turnstile.NewSecretString(testRawSecret)
	if secret.IsEmpty() {
		t.Fatalf("expected non-empty SecretString")
	}
	if !(turnstile.SecretString{}).IsEmpty() {
		t.Fatalf("expected zero SecretString to be empty")
	}
	if !turnstile.NewSecretString("").IsEmpty() {
		t.Fatalf("expected NewSecretString(\"\") to be empty")
	}

	const wantRedacted = "[REDACTED]"
	formatChecks := []struct {
		name string
		got  string
		want string
	}{
		{name: "String()", got: secret.String(), want: wantRedacted},
		{name: "%s", got: fmt.Sprintf("secret=%s", secret), want: "secret=" + wantRedacted},
		{name: "%v", got: fmt.Sprintf("%v", secret), want: wantRedacted},
		{name: "%+v", got: fmt.Sprintf("%+v", secret), want: wantRedacted},
		{name: "%#v", got: fmt.Sprintf("%#v", secret), want: wantRedacted},
		{name: "ptr %v", got: fmt.Sprintf("%v", &secret), want: wantRedacted},
		{name: "ptr %#v", got: fmt.Sprintf("%#v", &secret), want: wantRedacted},
		{name: "zero String()", got: (turnstile.SecretString{}).String(), want: wantRedacted},
		{name: "zero %s", got: fmt.Sprintf("zero=%s", turnstile.SecretString{}), want: "zero=" + wantRedacted},
		{name: "zero %#v", got: fmt.Sprintf("%#v", turnstile.SecretString{}), want: wantRedacted},
	}
	for _, tc := range formatChecks {
		if tc.got != tc.want {
			t.Fatalf("format %s = %q, want %q", tc.name, tc.got, tc.want)
		}
		assertNoLeak(t, tc.name, tc.got, testRawSecret)
	}

	textBytes, err := secret.MarshalText()
	if err != nil {
		t.Fatalf("MarshalText failed: %v", err)
	}
	if string(textBytes) != wantRedacted {
		t.Fatalf("MarshalText = %q, want %q", string(textBytes), wantRedacted)
	}

	jsonBytes, err := json.Marshal(secret)
	if err != nil {
		t.Fatalf("json.Marshal(secret) failed: %v", err)
	}
	if string(jsonBytes) != `"[REDACTED]"` {
		t.Fatalf("json.Marshal(secret) = %s, want %q", string(jsonBytes), wantRedacted)
	}

	wrappedJSON, err := json.Marshal(struct {
		Secret turnstile.SecretString `json:"secret"`
	}{Secret: secret})
	if err != nil {
		t.Fatalf("json.Marshal(struct) failed: %v", err)
	}
	if string(wrappedJSON) != `{"secret":"[REDACTED]"}` {
		t.Fatalf("wrapped json = %s, want redacted", string(wrappedJSON))
	}

	var jsonLogBuf bytes.Buffer
	slog.New(slog.NewJSONHandler(&jsonLogBuf, nil)).Info("turnstile config", "secret", secret)
	if !strings.Contains(jsonLogBuf.String(), wantRedacted) {
		t.Fatalf("slog JSON output missing redaction marker: %s", jsonLogBuf.String())
	}
	assertNoLeak(t, "slog JSON", jsonLogBuf.String(), testRawSecret)

	var textLogBuf bytes.Buffer
	slog.New(slog.NewTextHandler(&textLogBuf, nil)).Info("turnstile config", "secret", secret)
	if !strings.Contains(textLogBuf.String(), wantRedacted) {
		t.Fatalf("slog text output missing redaction marker: %s", textLogBuf.String())
	}
	assertNoLeak(t, "slog text", textLogBuf.String(), testRawSecret)

	type unexportedHolder struct {
		secret turnstile.SecretString
	}
	holder := unexportedHolder{secret: secret}
	cfg := turnstile.Config{Secret: secret, ExpectedHostname: "patto.example.com"}
	for _, verb := range []string{"%v", "%+v", "%#v"} {
		assertNoLeak(t, "unexported holder "+verb, fmt.Sprintf(verb, holder), testRawSecret)
		assertNoLeak(t, "Config "+verb, fmt.Sprintf(verb, cfg), testRawSecret)
	}

	verifier, err := turnstile.NewHTTPVerifier(cfg)
	if err != nil {
		t.Fatalf("NewHTTPVerifier failed: %v", err)
	}
	for _, verb := range []string{"%v", "%+v", "%#v"} {
		assertNoLeak(t, "HTTPVerifier "+verb, fmt.Sprintf(verb, verifier), testRawSecret)
		assertNoLeak(t, "*HTTPVerifier "+verb, fmt.Sprintf(verb, *verifier), testRawSecret)
	}
}

func TestNoopVerifier(t *testing.T) {
	t.Parallel()

	var v turnstile.Verifier = turnstile.NewNoopVerifier()
	if err := v.Verify(context.Background(), "", ""); err != nil {
		t.Fatalf("NoopVerifier.Verify empty input error = %v, want nil", err)
	}
	if err := v.Verify(context.Background(), testRawToken, "203.0.113.1"); err != nil {
		t.Fatalf("NoopVerifier.Verify token input error = %v, want nil", err)
	}
}
