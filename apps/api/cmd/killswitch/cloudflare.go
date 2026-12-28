package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	maxCFResponseBytes = 1 << 20

	turnMonthlyUsageQuery = `query TurnMonthlyUsage($accountTag: String!, $dateFrom: Time!, $dateTo: Time!) {
  viewer {
    accounts(filter: { accountTag: $accountTag }) {
      callsTurnUsageAdaptiveGroups(
        limit: 10000
        filter: { datetimeHour_geq: $dateFrom, datetimeHour_leq: $dateTo }
      ) {
        sum {
          egressBytes
        }
      }
    }
  }
}`
)

var (
	ErrRedirectNotAllowed        = errors.New("killswitch: http redirects are not allowed")
	ErrCloudflareRequestFailed   = errors.New("killswitch: cloudflare graphql request failed")
	ErrCloudflareStatus          = errors.New("killswitch: cloudflare graphql returned non-2xx status")
	ErrCloudflareResponseTooBig  = errors.New("killswitch: cloudflare graphql response exceeds limit")
	ErrCloudflareGraphQLErrors   = errors.New("killswitch: cloudflare graphql returned errors")
	ErrInvalidCloudflareResponse = errors.New("killswitch: invalid cloudflare graphql response")
	ErrNegativeEgressBytes       = errors.New("killswitch: negative egressBytes returned by cloudflare")
)

type TurnUsageClient interface {
	MonthlyTurnEgressBytes(ctx context.Context, accountID string, token SecretString, from time.Time, to time.Time) (int64, error)
}

var _ TurnUsageClient = (*CloudflareClient)(nil)

type CloudflareClient struct {
	endpoint   string
	httpClient *http.Client
}

func NewCloudflareClient(endpoint string, timeout time.Duration, customClient *http.Client) (*CloudflareClient, error) {
	rawEndpoint := endpoint
	if rawEndpoint == "" {
		rawEndpoint = DefaultCFGraphQLURL
	}
	normalizedEndpoint, err := normalizeHTTPSURL(rawEndpoint)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}

	if timeout == 0 {
		timeout = DefaultCFHTTPTimeout
	}
	if timeout < time.Duration(MinCFHTTPTimeoutMS)*time.Millisecond || timeout > MaxCFHTTPTimeout {
		return nil, fmt.Errorf("%w: cloudflare timeout out of range", ErrInvalidConfig)
	}

	var client http.Client
	if customClient != nil {
		client = *customClient
	}
	client.Timeout = timeout
	client.Jar = nil
	client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return ErrRedirectNotAllowed
	}

	return &CloudflareClient{
		endpoint:   normalizedEndpoint,
		httpClient: &client,
	}, nil
}

type graphQLRequest struct {
	Query     string               `json:"query"`
	Variables turnMonthlyVariables `json:"variables"`
}

type turnMonthlyVariables struct {
	AccountTag string `json:"accountTag"`
	DateFrom   string `json:"dateFrom"`
	DateTo     string `json:"dateTo"`
}

type graphQLResponse struct {
	Data   *graphQLData   `json:"data"`
	Errors []graphQLError `json:"errors"`
}

type graphQLError struct {
	Message string `json:"message"`
}

type graphQLData struct {
	Viewer *graphQLViewer `json:"viewer"`
}

type graphQLViewer struct {
	Accounts []graphQLAccount `json:"accounts"`
}

type graphQLAccount struct {
	CallsTurnUsageAdaptiveGroups []graphQLTurnGroup `json:"callsTurnUsageAdaptiveGroups"`
}

type graphQLTurnGroup struct {
	Sum *graphQLTurnSum `json:"sum"`
}

type graphQLTurnSum struct {
	EgressBytes int64 `json:"egressBytes"`
}

func (c *CloudflareClient) MonthlyTurnEgressBytes(ctx context.Context, accountID string, token SecretString, from time.Time, to time.Time) (int64, error) {
	if c == nil || c.httpClient == nil || c.endpoint == "" {
		return 0, ErrInvalidConfig
	}
	if ctx == nil {
		return 0, fmt.Errorf("%w: context is required", ErrInvalidConfig)
	}
	trimmedAccountID := strings.TrimSpace(accountID)
	if !isValidAccountID(trimmedAccountID) {
		return 0, fmt.Errorf("%w: invalid cloudflare account id", ErrInvalidConfig)
	}
	rawToken := token.expose()
	if rawToken == "" || !isPrintableASCIINoSpace(rawToken) {
		return 0, ErrEmptySecret
	}
	if to.Before(from) {
		return 0, fmt.Errorf("%w: dateTo must not precede dateFrom", ErrInvalidConfig)
	}

	reqBody, err := json.Marshal(graphQLRequest{
		Query: turnMonthlyUsageQuery,
		Variables: turnMonthlyVariables{
			AccountTag: trimmedAccountID,
			DateFrom:   from.UTC().Format(time.RFC3339),
			DateTo:     to.UTC().Format(time.RFC3339),
		},
	})
	if err != nil {
		return 0, fmt.Errorf("%w: marshal request", ErrCloudflareRequestFailed)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(reqBody))
	if err != nil {
		return 0, fmt.Errorf("%w: build request", ErrCloudflareRequestFailed)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+rawToken)

	resp, err := c.httpClient.Do(req)
	if resp != nil && resp.Body != nil {
		defer func() {
			_ = resp.Body.Close()
		}()
	}
	if err != nil {
		return 0, sanitizeTransportError(err, rawToken)
	}
	if resp == nil || resp.Body == nil {
		return 0, ErrInvalidCloudflareResponse
	}

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxCFResponseBytes))
		return 0, fmt.Errorf("%w: status %d", ErrCloudflareStatus, resp.StatusCode)
	}

	rawBody, err := io.ReadAll(io.LimitReader(resp.Body, maxCFResponseBytes+1))
	if err != nil {
		return 0, sanitizeTransportError(err, rawToken)
	}
	if len(rawBody) > maxCFResponseBytes {
		return 0, ErrCloudflareResponseTooBig
	}

	return parseTurnEgressBytes(rawBody)
}

func parseTurnEgressBytes(body []byte) (int64, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return 0, ErrInvalidCloudflareResponse
	}

	var parsed graphQLResponse
	if err := json.Unmarshal(trimmed, &parsed); err != nil {
		return 0, ErrInvalidCloudflareResponse
	}
	if len(parsed.Errors) > 0 {
		return 0, fmt.Errorf("%w: %d error(s)", ErrCloudflareGraphQLErrors, len(parsed.Errors))
	}
	if parsed.Data == nil || parsed.Data.Viewer == nil || len(parsed.Data.Viewer.Accounts) == 0 {
		return 0, ErrInvalidCloudflareResponse
	}

	var total int64
	for _, acc := range parsed.Data.Viewer.Accounts {
		if acc.CallsTurnUsageAdaptiveGroups == nil {
			return 0, ErrInvalidCloudflareResponse
		}
		for _, grp := range acc.CallsTurnUsageAdaptiveGroups {
			if grp.Sum == nil {
				continue
			}
			v := grp.Sum.EgressBytes
			if v < 0 {
				return 0, ErrNegativeEgressBytes
			}
			if total > math.MaxInt64-v {
				return 0, ErrInvalidCloudflareResponse
			}
			total += v
		}
	}
	return total, nil
}

func sanitizeTransportError(err error, secret string) error {
	if errors.Is(err, ErrRedirectNotAllowed) {
		return ErrRedirectNotAllowed
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Err != nil {
		inner := urlErr.Err
		if secret != "" && strings.Contains(inner.Error(), secret) {
			return ErrCloudflareRequestFailed
		}
		return fmt.Errorf("%w: %w", ErrCloudflareRequestFailed, inner)
	}
	if secret != "" && strings.Contains(err.Error(), secret) {
		return ErrCloudflareRequestFailed
	}
	return fmt.Errorf("%w: %w", ErrCloudflareRequestFailed, err)
}
