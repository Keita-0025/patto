package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestNewCloudflareClientValidation(t *testing.T) {
	if _, err := NewCloudflareClient("http://api.cloudflare.com/client/v4/graphql", 5*time.Second, nil); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for http URL, got %v", err)
	}
	if _, err := NewCloudflareClient("", MaxCFHTTPTimeout+time.Millisecond, nil); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for excessive timeout, got %v", err)
	}
	if _, err := NewCloudflareClient("", -time.Second, nil); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for negative timeout, got %v", err)
	}
}

func TestCloudflareClientMonthlyTurnEgressBytes(t *testing.T) {
	from := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 12, 28, 12, 34, 56, 0, time.UTC)
	const rawToken = "cf-secret-token-abcdef012345"
	token := NewSecretString(rawToken)

	t.Run("sums egressBytes across accounts and adaptive groups", func(t *testing.T) {
		var gotAuth string
		var gotReq graphQLRequest

		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				t.Errorf("method = %s, want POST", r.Method)
			}
			gotAuth = r.Header.Get("Authorization")
			if err := json.NewDecoder(r.Body).Decode(&gotReq); err != nil {
				t.Errorf("decode request: %v", err)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"data": {
					"viewer": {
						"accounts": [
							{
								"callsTurnUsageAdaptiveGroups": [
									{"sum": {"egressBytes": 120000000000}},
									{"sum": null},
									{"sum": {"egressBytes": 350000000000}}
								]
							},
							{
								"callsTurnUsageAdaptiveGroups": [
									{"sum": {"egressBytes": 30000000000}}
								]
							}
						]
					}
				},
				"errors": null
			}`))
		}))
		defer srv.Close()

		client, err := NewCloudflareClient(srv.URL, 5*time.Second, srv.Client())
		if err != nil {
			t.Fatalf("NewCloudflareClient: %v", err)
		}

		total, err := client.MonthlyTurnEgressBytes(context.Background(), "acc-12345", token, from, to)
		if err != nil {
			t.Fatalf("MonthlyTurnEgressBytes: %v", err)
		}
		if total != 500_000_000_000 {
			t.Fatalf("total = %d, want 500000000000", total)
		}
		if gotAuth != "Bearer "+rawToken {
			t.Fatalf("unexpected Authorization header")
		}
		if gotReq.Variables.AccountTag != "acc-12345" ||
			gotReq.Variables.DateFrom != "2026-12-01T00:00:00Z" ||
			gotReq.Variables.DateTo != "2026-12-28T12:34:56Z" {
			t.Fatalf("unexpected GraphQL variables: %+v", gotReq.Variables)
		}
		if !strings.Contains(gotReq.Query, "callsTurnUsageAdaptiveGroups") || !strings.Contains(gotReq.Query, "egressBytes") {
			t.Fatalf("unexpected GraphQL query: %s", gotReq.Query)
		}
	})

	t.Run("zero groups returns zero bytes", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":{"viewer":{"accounts":[{"callsTurnUsageAdaptiveGroups":[]}]}}}`))
		}))
		defer srv.Close()

		client, err := NewCloudflareClient(srv.URL, 5*time.Second, srv.Client())
		if err != nil {
			t.Fatalf("NewCloudflareClient: %v", err)
		}
		total, err := client.MonthlyTurnEgressBytes(context.Background(), "acc-12345", token, from, to)
		if err != nil {
			t.Fatalf("MonthlyTurnEgressBytes: %v", err)
		}
		if total != 0 {
			t.Fatalf("total = %d, want 0", total)
		}
	})

	t.Run("rejects negative egressBytes", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":{"viewer":{"accounts":[{"callsTurnUsageAdaptiveGroups":[{"sum":{"egressBytes":-1}}]}]}}}`))
		}))
		defer srv.Close()

		client, err := NewCloudflareClient(srv.URL, 5*time.Second, srv.Client())
		if err != nil {
			t.Fatalf("NewCloudflareClient: %v", err)
		}
		_, err = client.MonthlyTurnEgressBytes(context.Background(), "acc-12345", token, from, to)
		if !errors.Is(err, ErrNegativeEgressBytes) {
			t.Fatalf("expected ErrNegativeEgressBytes, got %v", err)
		}
	})

	t.Run("fails closed on malformed or incomplete response shapes", func(t *testing.T) {
		badBodies := []struct {
			name string
			body string
		}{
			{name: "empty accounts array", body: `{"data":{"viewer":{"accounts":[]}}}`},
			{name: "null adaptive groups", body: `{"data":{"viewer":{"accounts":[{"callsTurnUsageAdaptiveGroups":null}]}}}`},
			{name: "missing adaptive groups key", body: `{"data":{"viewer":{"accounts":[{}]}}}`},
			{name: "null data", body: `{"data":null}`},
			{name: "null viewer", body: `{"data":{"viewer":null}}`},
			{name: "broken json", body: `{"data":`},
			{name: "int64 sum overflow", body: `{"data":{"viewer":{"accounts":[{"callsTurnUsageAdaptiveGroups":[{"sum":{"egressBytes":9223372036854775807}},{"sum":{"egressBytes":1}}]}]}}}`},
		}

		for _, tc := range badBodies {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(tc.body))
				}))
				defer srv.Close()

				client, err := NewCloudflareClient(srv.URL, 5*time.Second, srv.Client())
				if err != nil {
					t.Fatalf("NewCloudflareClient: %v", err)
				}
				if _, err := client.MonthlyTurnEgressBytes(context.Background(), "acc-12345", token, from, to); !errors.Is(err, ErrInvalidCloudflareResponse) {
					t.Fatalf("expected ErrInvalidCloudflareResponse for %s, got %v", tc.name, err)
				}
			})
		}
	})

	t.Run("rejects graphql errors array", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":null,"errors":[{"message":"unauthorized token ` + rawToken + `"}]}`))
		}))
		defer srv.Close()

		client, err := NewCloudflareClient(srv.URL, 5*time.Second, srv.Client())
		if err != nil {
			t.Fatalf("NewCloudflareClient: %v", err)
		}
		_, err = client.MonthlyTurnEgressBytes(context.Background(), "acc-12345", token, from, to)
		if !errors.Is(err, ErrCloudflareGraphQLErrors) {
			t.Fatalf("expected ErrCloudflareGraphQLErrors, got %v", err)
		}
		if strings.Contains(err.Error(), rawToken) {
			t.Fatalf("error leaked token: %v", err)
		}
	})

	t.Run("rejects non-2xx status without leaking body or token", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte("denied for " + rawToken))
		}))
		defer srv.Close()

		client, err := NewCloudflareClient(srv.URL, 5*time.Second, srv.Client())
		if err != nil {
			t.Fatalf("NewCloudflareClient: %v", err)
		}
		_, err = client.MonthlyTurnEgressBytes(context.Background(), "acc-12345", token, from, to)
		if !errors.Is(err, ErrCloudflareStatus) {
			t.Fatalf("expected ErrCloudflareStatus, got %v", err)
		}
		if strings.Contains(err.Error(), rawToken) || strings.Contains(err.Error(), "denied") {
			t.Fatalf("error leaked body or token: %v", err)
		}
	})

	t.Run("rejects redirects", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "https://example.invalid/redirected", http.StatusFound)
		}))
		defer srv.Close()

		client, err := NewCloudflareClient(srv.URL, 5*time.Second, srv.Client())
		if err != nil {
			t.Fatalf("NewCloudflareClient: %v", err)
		}
		_, err = client.MonthlyTurnEgressBytes(context.Background(), "acc-12345", token, from, to)
		if !errors.Is(err, ErrRedirectNotAllowed) {
			t.Fatalf("expected ErrRedirectNotAllowed, got %v", err)
		}
		if strings.Contains(err.Error(), rawToken) {
			t.Fatalf("error leaked token: %v", err)
		}
	})

	t.Run("rejects oversized response over 1 MiB", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"pad":"` + strings.Repeat("a", maxCFResponseBytes+64) + `"}`))
		}))
		defer srv.Close()

		client, err := NewCloudflareClient(srv.URL, 5*time.Second, srv.Client())
		if err != nil {
			t.Fatalf("NewCloudflareClient: %v", err)
		}
		_, err = client.MonthlyTurnEgressBytes(context.Background(), "acc-12345", token, from, to)
		if !errors.Is(err, ErrCloudflareResponseTooBig) {
			t.Fatalf("expected ErrCloudflareResponseTooBig, got %v", err)
		}
	})

	t.Run("rejects expired context immediately without leaking token", func(t *testing.T) {
		rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			<-req.Context().Done()
			return nil, req.Context().Err()
		})
		client, err := NewCloudflareClient(DefaultCFGraphQLURL, 5*time.Second, &http.Client{Transport: rt})
		if err != nil {
			t.Fatalf("NewCloudflareClient: %v", err)
		}

		expiredCtx, cancel := context.WithDeadline(context.Background(), time.Unix(0, 0))
		defer cancel()

		_, err = client.MonthlyTurnEgressBytes(expiredCtx, "acc-12345", token, from, to)
		if !errors.Is(err, ErrCloudflareRequestFailed) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected ErrCloudflareRequestFailed wrapping DeadlineExceeded, got %v", err)
		}
		if strings.Contains(err.Error(), rawToken) {
			t.Fatalf("timeout error leaked token: %v", err)
		}
	})

	t.Run("applies client Timeout deadline deterministically via Transport", func(t *testing.T) {
		rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			<-req.Context().Done()
			return nil, req.Context().Err()
		})
		client, err := NewCloudflareClient(DefaultCFGraphQLURL, time.Millisecond, &http.Client{Transport: rt})
		if err != nil {
			t.Fatalf("NewCloudflareClient: %v", err)
		}

		_, err = client.MonthlyTurnEgressBytes(context.Background(), "acc-12345", token, from, to)
		if !errors.Is(err, ErrCloudflareRequestFailed) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected ErrCloudflareRequestFailed wrapping DeadlineExceeded, got %v", err)
		}
		if strings.Contains(err.Error(), rawToken) {
			t.Fatalf("timeout error leaked token: %v", err)
		}
	})

	t.Run("sanitizes transport error containing secret", func(t *testing.T) {
		rt := roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			return nil, errors.New("dial failed with Authorization: Bearer " + rawToken)
		})
		client, err := NewCloudflareClient(DefaultCFGraphQLURL, 5*time.Second, &http.Client{Transport: rt})
		if err != nil {
			t.Fatalf("NewCloudflareClient: %v", err)
		}
		_, err = client.MonthlyTurnEgressBytes(context.Background(), "acc-12345", token, from, to)
		if !errors.Is(err, ErrCloudflareRequestFailed) {
			t.Fatalf("expected ErrCloudflareRequestFailed, got %v", err)
		}
		if strings.Contains(err.Error(), rawToken) {
			t.Fatalf("sanitized transport error leaked token: %v", err)
		}
	})

	t.Run("validates request arguments before calling HTTP", func(t *testing.T) {
		called := false
		rt := roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			called = true
			return nil, errors.New("should not be called")
		})
		client, err := NewCloudflareClient(DefaultCFGraphQLURL, 5*time.Second, &http.Client{Transport: rt})
		if err != nil {
			t.Fatalf("NewCloudflareClient: %v", err)
		}

		if _, err := client.MonthlyTurnEgressBytes(context.Background(), "acc-12345", token, to, from); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("expected ErrInvalidConfig when to < from, got %v", err)
		}
		if _, err := client.MonthlyTurnEgressBytes(context.Background(), "bad/account", token, from, to); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("expected ErrInvalidConfig for invalid accountID, got %v", err)
		}
		if _, err := client.MonthlyTurnEgressBytes(context.Background(), "acc-12345", NewSecretString("bad token"), from, to); !errors.Is(err, ErrEmptySecret) {
			t.Fatalf("expected ErrEmptySecret for token with space, got %v", err)
		}
		if called {
			t.Fatalf("transport must not be called when inputs are invalid")
		}
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}
