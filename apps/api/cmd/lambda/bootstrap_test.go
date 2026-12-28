package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/apigatewaymanagementapi"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"

	"github.com/Keita-0025/patto/apps/api/internal/adapter/apigw"
	"github.com/Keita-0025/patto/apps/api/internal/adapter/turn"
)

type stubSSM struct {
	calls     atomic.Int32
	lastInput *ssm.GetParameterInput
	fn        func(ctx context.Context, in *ssm.GetParameterInput) (*ssm.GetParameterOutput, error)
}

func (s *stubSSM) GetParameter(ctx context.Context, params *ssm.GetParameterInput, _ ...func(*ssm.Options)) (*ssm.GetParameterOutput, error) {
	s.calls.Add(1)
	s.lastInput = params
	return s.fn(ctx, params)
}

type stubDDB struct{}

func (s *stubDDB) GetItem(_ context.Context, _ *dynamodb.GetItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	return &dynamodb.GetItemOutput{}, nil
}

func (s *stubDDB) PutItem(_ context.Context, _ *dynamodb.PutItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	return &dynamodb.PutItemOutput{}, nil
}

func (s *stubDDB) UpdateItem(_ context.Context, _ *dynamodb.UpdateItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error) {
	return &dynamodb.UpdateItemOutput{}, nil
}

func (s *stubDDB) DeleteItem(_ context.Context, _ *dynamodb.DeleteItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.DeleteItemOutput, error) {
	return &dynamodb.DeleteItemOutput{}, nil
}

func (s *stubDDB) Query(_ context.Context, _ *dynamodb.QueryInput, _ ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	return &dynamodb.QueryOutput{}, nil
}

func (s *stubDDB) TransactWriteItems(_ context.Context, _ *dynamodb.TransactWriteItemsInput, _ ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	return &dynamodb.TransactWriteItemsOutput{}, nil
}

type stubPoster struct {
	posted atomic.Int32
}

func (s *stubPoster) PostToConnection(_ context.Context, _ *apigatewaymanagementapi.PostToConnectionInput, _ ...func(*apigatewaymanagementapi.Options)) (*apigatewaymanagementapi.PostToConnectionOutput, error) {
	s.posted.Add(1)
	return &apigatewaymanagementapi.PostToConnectionOutput{}, nil
}

func mapEnv(values map[string]string) func(string) string {
	return func(k string) string {
		return values[k]
	}
}

func TestLoadConfigValidation(t *testing.T) {
	t.Run("nil getenv rejected", func(t *testing.T) {
		if _, err := LoadConfig(nil); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("expected ErrInvalidConfig, got %v", err)
		}
	})

	t.Run("loads PATTO_* primary env vars with defaults", func(t *testing.T) {
		cfg, err := LoadConfig(mapEnv(map[string]string{
			EnvTableName:     "patto-dev-main",
			EnvTurnKeyID:     "turn-key-1",
			EnvSSMTurnParam:  "/patto/dev/turn-api-token",
			EnvAPIGWEndpoint: "https://abc123.execute-api.ap-northeast-1.amazonaws.com/dev/",
		}))
		if err != nil {
			t.Fatalf("LoadConfig: %v", err)
		}
		if cfg.TableName != "patto-dev-main" || cfg.TurnKeyID != "turn-key-1" || cfg.SSMTurnParam != "/patto/dev/turn-api-token" {
			t.Fatalf("unexpected config: %+v", cfg)
		}
		if cfg.TurnTTLSeconds != turn.DefaultTTLSeconds {
			t.Fatalf("TurnTTLSeconds = %d, want %d", cfg.TurnTTLSeconds, turn.DefaultTTLSeconds)
		}
		if cfg.TurnHTTPTimeout != turn.DefaultHTTPTimeout {
			t.Fatalf("TurnHTTPTimeout = %s, want %s", cfg.TurnHTTPTimeout, turn.DefaultHTTPTimeout)
		}
	})

	t.Run("falls back to manual-setup env names", func(t *testing.T) {
		cfg, err := LoadConfig(mapEnv(map[string]string{
			"DYNAMODB_TABLE":           "patto-dev-main",
			"TURN_KEY_ID":              "turn-key-legacy",
			"TURN_API_TOKEN_SSM_PARAM": "/patto/dev/turn-api-token",
			EnvTurnTTLSeconds:          "180",
			EnvTurnHTTPTimeoutMS:       "2500",
		}))
		if err != nil {
			t.Fatalf("LoadConfig: %v", err)
		}
		if cfg.TableName != "patto-dev-main" || cfg.TurnKeyID != "turn-key-legacy" || cfg.TurnTTLSeconds != 180 || cfg.TurnHTTPTimeout != 2500*time.Millisecond {
			t.Fatalf("unexpected fallback config: %+v", cfg)
		}
	})

	invalidCases := []struct {
		name string
		env  map[string]string
	}{
		{
			name: "missing table name",
			env: map[string]string{
				EnvTurnKeyID:    "k1",
				EnvSSMTurnParam: "/patto/dev/turn-api-token",
			},
		},
		{
			name: "missing turn key id",
			env: map[string]string{
				EnvTableName:    "patto-dev-main",
				EnvSSMTurnParam: "/patto/dev/turn-api-token",
			},
		},
		{
			name: "missing ssm param",
			env: map[string]string{
				EnvTableName: "patto-dev-main",
				EnvTurnKeyID: "k1",
			},
		},
		{
			name: "non-integer ttl rejected",
			env: map[string]string{
				EnvTableName:      "patto-dev-main",
				EnvTurnKeyID:      "k1",
				EnvSSMTurnParam:   "/patto/dev/turn-api-token",
				EnvTurnTTLSeconds: "abc",
			},
		},
		{
			name: "ttl out of range",
			env: map[string]string{
				EnvTableName:      "patto-dev-main",
				EnvTurnKeyID:      "k1",
				EnvSSMTurnParam:   "/patto/dev/turn-api-token",
				EnvTurnTTLSeconds: "3600",
			},
		},
		{
			name: "non-https apigw endpoint rejected",
			env: map[string]string{
				EnvTableName:     "patto-dev-main",
				EnvTurnKeyID:     "k1",
				EnvSSMTurnParam:  "/patto/dev/turn-api-token",
				EnvAPIGWEndpoint: "http://insecure.example.com/dev",
			},
		},
		{
			name: "empty hostname apigw endpoint rejected",
			env: map[string]string{
				EnvTableName:     "patto-dev-main",
				EnvTurnKeyID:     "k1",
				EnvSSMTurnParam:  "/patto/dev/turn-api-token",
				EnvAPIGWEndpoint: "https://:443",
			},
		},
		{
			name: "ForceQuery apigw endpoint rejected",
			env: map[string]string{
				EnvTableName:     "patto-dev-main",
				EnvTurnKeyID:     "k1",
				EnvSSMTurnParam:  "/patto/dev/turn-api-token",
				EnvAPIGWEndpoint: "https://ws.example.com/dev?",
			},
		},
		{
			name: "plaintext turn base url rejected",
			env: map[string]string{
				EnvTableName:    "patto-dev-main",
				EnvTurnKeyID:    "k1",
				EnvSSMTurnParam: "/patto/dev/turn-api-token",
				EnvTurnBaseURL:  "http://rtc.live.cloudflare.com",
			},
		},
		{
			name: "non-integer timeout rejected",
			env: map[string]string{
				EnvTableName:         "patto-dev-main",
				EnvTurnKeyID:         "k1",
				EnvSSMTurnParam:      "/patto/dev/turn-api-token",
				EnvTurnHTTPTimeoutMS: "fast",
			},
		},
		{
			name: "zero timeout rejected",
			env: map[string]string{
				EnvTableName:         "patto-dev-main",
				EnvTurnKeyID:         "k1",
				EnvSSMTurnParam:      "/patto/dev/turn-api-token",
				EnvTurnHTTPTimeoutMS: "0",
			},
		},
		{
			name: "excessive timeout rejected",
			env: map[string]string{
				EnvTableName:         "patto-dev-main",
				EnvTurnKeyID:         "k1",
				EnvSSMTurnParam:      "/patto/dev/turn-api-token",
				EnvTurnHTTPTimeoutMS: "60000",
			},
		},
		{
			name: "negative timeout rejected",
			env: map[string]string{
				EnvTableName:         "patto-dev-main",
				EnvTurnKeyID:         "k1",
				EnvSSMTurnParam:      "/patto/dev/turn-api-token",
				EnvTurnHTTPTimeoutMS: "-1",
			},
		},
		{
			name: "positive duration overflow timeout rejected",
			env: map[string]string{
				EnvTableName:         "patto-dev-main",
				EnvTurnKeyID:         "k1",
				EnvSSMTurnParam:      "/patto/dev/turn-api-token",
				EnvTurnHTTPTimeoutMS: "288230376151716744",
			},
		},
		{
			name: "negative duration overflow timeout rejected",
			env: map[string]string{
				EnvTableName:         "patto-dev-main",
				EnvTurnKeyID:         "k1",
				EnvSSMTurnParam:      "/patto/dev/turn-api-token",
				EnvTurnHTTPTimeoutMS: "-288230376151706744",
			},
		},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := LoadConfig(mapEnv(tc.env)); !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("expected ErrInvalidConfig, got %v", err)
			}
		})
	}

	for _, tc := range []struct {
		raw  string
		want time.Duration
	}{
		{"1", time.Millisecond},
		{"30000", 30 * time.Second},
	} {
		t.Run("timeout boundary "+tc.raw+"ms accepted", func(t *testing.T) {
			cfg, err := LoadConfig(mapEnv(map[string]string{
				EnvTableName:         "patto-dev-main",
				EnvTurnKeyID:         "k1",
				EnvSSMTurnParam:      "/patto/dev/turn-api-token",
				EnvTurnHTTPTimeoutMS: tc.raw,
			}))
			if err != nil {
				t.Fatalf("LoadConfig(%s): %v", tc.raw, err)
			}
			if cfg.TurnHTTPTimeout != tc.want {
				t.Fatalf("TurnHTTPTimeout = %s, want %s", cfg.TurnHTTPTimeout, tc.want)
			}
		})
	}
}

func TestCachedSecretLoaderCachesRetriesAndRedacts(t *testing.T) {
	const rawSecret = "cached-turn-secret-for-test"
	var failFirst atomic.Bool
	failFirst.Store(true)

	ssmClient := &stubSSM{
		fn: func(_ context.Context, in *ssm.GetParameterInput) (*ssm.GetParameterOutput, error) {
			if !aws.ToBool(in.WithDecryption) {
				t.Error("expected WithDecryption=true")
			}
			if failFirst.Swap(false) {
				return nil, errors.New("transient ssm error")
			}
			return &ssm.GetParameterOutput{
				Parameter: &ssmtypes.Parameter{
					Name:  in.Name,
					Value: aws.String(rawSecret),
				},
			}, nil
		},
	}

	loader, err := NewCachedSecretLoader(ssmClient, "/patto/dev/turn-api-token")
	if err != nil {
		t.Fatalf("NewCachedSecretLoader: %v", err)
	}

	if _, loadErr := loader.Load(context.Background()); loadErr == nil {
		t.Fatal("expected initial transient failure")
	}

	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			secret, loadErr := loader.Load(context.Background())
			if loadErr != nil {
				errs <- loadErr
				return
			}
			if secret.String() != "[REDACTED]" || secret.IsEmpty() {
				errs <- errors.New("unexpected secret representation")
			}
		}()
	}
	wg.Wait()
	close(errs)
	for loadErr := range errs {
		t.Fatalf("concurrent Load failed: %v", loadErr)
	}

	if got := ssmClient.calls.Load(); got != 2 {
		t.Fatalf("SSM GetParameter called %d times, want 2 (1 failed + 1 cached success)", got)
	}
	if formatted := fmt.Sprintf("%s %+v %#v", loader, loader, loader); strings.Contains(formatted, rawSecret) {
		t.Fatalf("loader formatting leaked secret: %q", formatted)
	}
}

func TestCachedSecretLoaderRejectsEmptySecret(t *testing.T) {
	ssmClient := &stubSSM{
		fn: func(_ context.Context, in *ssm.GetParameterInput) (*ssm.GetParameterOutput, error) {
			return &ssm.GetParameterOutput{
				Parameter: &ssmtypes.Parameter{
					Name:  in.Name,
					Value: aws.String("   "),
				},
			}, nil
		},
	}

	loader, err := NewCachedSecretLoader(ssmClient, "/patto/dev/turn-api-token")
	if err != nil {
		t.Fatalf("NewCachedSecretLoader: %v", err)
	}
	if _, err := loader.Load(context.Background()); !errors.Is(err, ErrEmptySecret) {
		t.Fatalf("expected ErrEmptySecret, got %v", err)
	}
}

func TestInitAppWiresAllAdaptersAndCachesNotifier(t *testing.T) {
	const rawSecret = "wired-turn-secret-value-for-test"

	var gotAuth string
	turnSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"iceServers": {
				"urls": ["turns:turn.cloudflare.com:5349?transport=tcp"],
				"username": "u",
				"credential": "c"
			}
		}`))
	}))
	defer turnSrv.Close()

	ssmClient := &stubSSM{
		fn: func(_ context.Context, in *ssm.GetParameterInput) (*ssm.GetParameterOutput, error) {
			return &ssm.GetParameterOutput{
				Parameter: &ssmtypes.Parameter{
					Name:  in.Name,
					Value: aws.String(rawSecret),
				},
			}, nil
		},
	}

	var factoryCalls atomic.Int32
	var capturedEndpoint string
	poster := &stubPoster{}

	cfg, err := LoadConfig(mapEnv(map[string]string{
		EnvTableName:     "patto-dev-main",
		EnvTurnKeyID:     "key-bootstrap",
		EnvSSMTurnParam:  "/patto/dev/turn-api-token",
		EnvAPIGWEndpoint: "https://ws.example.com/dev/",
		EnvTurnBaseURL:   turnSrv.URL,
	}))
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}

	app, err := InitApp(context.Background(), cfg, Dependencies{
		DDB:            &stubDDB{},
		SSM:            ssmClient,
		TurnHTTPClient: turnSrv.Client(),
		APIGWFactory: func(endpoint string) (apigw.ConnectionPoster, error) {
			factoryCalls.Add(1)
			capturedEndpoint = endpoint
			return poster, nil
		},
	})
	if err != nil {
		t.Fatalf("InitApp: %v", err)
	}

	if app.Store == nil || app.Turn == nil || app.Notifier == nil || app.TokenLoader == nil {
		t.Fatalf("expected all adapters initialized: %+v", app)
	}
	if capturedEndpoint != "https://ws.example.com/dev" {
		t.Fatalf("factory received unnormalized endpoint %q", capturedEndpoint)
	}
	if app.Store.TableName() != "patto-dev-main" {
		t.Fatalf("TableName = %q", app.Store.TableName())
	}

	creds, err := app.Turn.IssueCredentials(context.Background(), "room-1", "user-1")
	if err != nil {
		t.Fatalf("IssueCredentials: %v", err)
	}
	if gotAuth != "Bearer "+rawSecret || len(creds.ICEServers) != 1 {
		t.Fatalf("unexpected TURN call result: authOK=%v creds=%+v", gotAuth == "Bearer "+rawSecret, creds)
	}

	n1, err := app.NotifierForEndpoint("https://ws.example.com/dev/")
	if err != nil {
		t.Fatalf("NotifierForEndpoint: %v", err)
	}
	if n1 != app.Notifier || factoryCalls.Load() != 1 {
		t.Fatalf("expected cached notifier reuse, factoryCalls=%d", factoryCalls.Load())
	}

	var wg sync.WaitGroup
	const secondEndpoint = "https://ws2.example.com/prod"
	notifiers := make([]*apigw.Notifier, 8)
	for i := range 8 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			n, nErr := app.NotifierForEndpoint(secondEndpoint)
			if nErr != nil {
				t.Errorf("concurrent NotifierForEndpoint: %v", nErr)
				return
			}
			notifiers[idx] = n
		}(i)
	}
	wg.Wait()
	if factoryCalls.Load() != 2 {
		t.Fatalf("expected 2 factory calls total across 2 endpoints, got %d", factoryCalls.Load())
	}
	for i := 1; i < len(notifiers); i++ {
		if notifiers[i] != notifiers[0] {
			t.Fatal("expected identical cached notifier instance across goroutines")
		}
	}

	if sendErr := n1.SendEvent(context.Background(), "conn-1", "session.ready", map[string]string{"userId": "u1"}); sendErr != nil {
		t.Fatalf("SendEvent: %v", sendErr)
	}
	if poster.posted.Load() != 1 {
		t.Fatalf("posted = %d, want 1", poster.posted.Load())
	}

	if _, endErr := app.NotifierForEndpoint("http://ws.example.com/dev"); !errors.Is(endErr, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for http endpoint, got %v", endErr)
	}

	if _, loadErr := app.TokenLoader.Load(context.Background()); loadErr != nil {
		t.Fatalf("cached Load: %v", loadErr)
	}
	if ssmClient.calls.Load() != 1 {
		t.Fatalf("expected SSM called once during cold start, got %d", ssmClient.calls.Load())
	}
	if strings.Contains(app.Config.SSMTurnParam, rawSecret) {
		t.Fatal("secret leaked into config")
	}
}

func TestInitAppErrorPathsAndNotifierRetry(t *testing.T) {
	baseCfg, err := LoadConfig(mapEnv(map[string]string{
		EnvTableName:    "patto-dev-main",
		EnvTurnKeyID:    "key-err",
		EnvSSMTurnParam: "/patto/dev/turn-api-token",
	}))
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}

	okSSM := &stubSSM{
		fn: func(_ context.Context, in *ssm.GetParameterInput) (*ssm.GetParameterOutput, error) {
			return &ssm.GetParameterOutput{
				Parameter: &ssmtypes.Parameter{
					Name:  in.Name,
					Value: aws.String("valid-ssm-token-value"),
				},
			}, nil
		},
	}

	if _, initErr := InitApp(context.Background(), baseCfg, Dependencies{SSM: okSSM}); !errors.Is(initErr, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for nil DDB, got %v", initErr)
	}
	if _, initErr := InitApp(context.Background(), baseCfg, Dependencies{DDB: &stubDDB{}}); !errors.Is(initErr, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for nil SSM, got %v", initErr)
	}

	ssmErr := errors.New("access denied")
	failSSM := &stubSSM{
		fn: func(_ context.Context, _ *ssm.GetParameterInput) (*ssm.GetParameterOutput, error) {
			return nil, ssmErr
		},
	}
	if _, initErr := InitApp(context.Background(), baseCfg, Dependencies{DDB: &stubDDB{}, SSM: failSSM}); !errors.Is(initErr, ssmErr) {
		t.Fatalf("expected wrapped SSM error, got %v", initErr)
	}

	withEndpoint := baseCfg
	withEndpoint.APIGWEndpoint = "https://ws.example.com/dev"
	if _, initErr := InitApp(context.Background(), withEndpoint, Dependencies{DDB: &stubDDB{}, SSM: okSSM}); !errors.Is(initErr, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig when APIGWEndpoint set without poster/factory, got %v", initErr)
	}

	directPoster := &stubPoster{}
	directApp, err := InitApp(context.Background(), withEndpoint, Dependencies{
		DDB:   &stubDDB{},
		SSM:   okSSM,
		APIGW: directPoster,
	})
	if err != nil {
		t.Fatalf("InitApp with direct APIGW: %v", err)
	}
	if directApp.Notifier == nil {
		t.Fatal("expected direct Notifier initialized")
	}
	if _, noFacErr := directApp.NotifierForEndpoint("https://other.example.com/dev"); !errors.Is(noFacErr, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig without factory, got %v", noFacErr)
	}

	var failOnce atomic.Bool
	failOnce.Store(true)
	retryApp, err := InitApp(context.Background(), baseCfg, Dependencies{
		DDB: &stubDDB{},
		SSM: okSSM,
		APIGWFactory: func(_ string) (apigw.ConnectionPoster, error) {
			if failOnce.Swap(false) {
				return nil, errors.New("temporary factory error")
			}
			return &stubPoster{}, nil
		},
	})
	if err != nil {
		t.Fatalf("InitApp: %v", err)
	}
	if _, firstErr := retryApp.NotifierForEndpoint("https://retry.example.com/dev"); firstErr == nil {
		t.Fatal("expected first NotifierForEndpoint to fail")
	}
	if n, secondErr := retryApp.NotifierForEndpoint("https://retry.example.com/dev"); secondErr != nil || n == nil {
		t.Fatalf("expected retry after failure to succeed, got n=%v err=%v", n, secondErr)
	}
}

func TestLoadConfigExtendedOptionsAndValidation(t *testing.T) {
	cfg, err := LoadConfig(mapEnv(map[string]string{
		EnvTableName:         "patto-dev-main",
		EnvTurnKeyID:         "k1",
		EnvSSMTurnParam:      "/patto/dev/turn-api-token",
		EnvAllowedOrigins:    " https://Patto.Example.com , http://localhost:5173 , https://patto.example.com ",
		EnvSSMTurnstileParam: "/patto/dev/turnstile-secret-key",
		EnvTurnstileHostname: "patto.example.com",
		EnvTurnstileAction:   "match_join",
		EnvTurnRateLimitUser: "7",
		EnvTurnRateLimitRoom: "14",
	}))
	if err != nil {
		t.Fatalf("LoadConfig extended: %v", err)
	}
	if len(cfg.AllowedOrigins) != 2 || cfg.AllowedOrigins[0] != "https://patto.example.com" || cfg.AllowedOrigins[1] != "http://localhost:5173" {
		t.Fatalf("unexpected AllowedOrigins: %+v", cfg.AllowedOrigins)
	}
	if cfg.SSMTurnstileParam != "/patto/dev/turnstile-secret-key" || cfg.TurnstileHostname != "patto.example.com" || cfg.TurnstileAction != "match_join" {
		t.Fatalf("unexpected Turnstile config: %+v", cfg)
	}
	if cfg.TurnRateLimitUser != 7 || cfg.TurnRateLimitRoom != 14 {
		t.Fatalf("unexpected rate limits: user=%d room=%d", cfg.TurnRateLimitUser, cfg.TurnRateLimitRoom)
	}

	legacyTurnstileCfg, err := LoadConfig(mapEnv(map[string]string{
		EnvTableName:                 "patto-dev-main",
		EnvTurnKeyID:                 "k1",
		EnvSSMTurnParam:              "/patto/dev/turn-api-token",
		"TURNSTILE_SECRET_SSM_PARAM": "/patto/dev/legacy-turnstile",
	}))
	if err != nil {
		t.Fatalf("LoadConfig legacy turnstile: %v", err)
	}
	if legacyTurnstileCfg.SSMTurnstileParam != "/patto/dev/legacy-turnstile" {
		t.Fatalf("SSMTurnstileParam = %q, want legacy fallback", legacyTurnstileCfg.SSMTurnstileParam)
	}
	if legacyTurnstileCfg.TurnRateLimitUser != DefaultTurnRateLimitUser || legacyTurnstileCfg.TurnRateLimitRoom != DefaultTurnRateLimitRoom {
		t.Fatalf("unexpected default rate limits: %+v", legacyTurnstileCfg)
	}

	invalidCases := []struct {
		name string
		env  map[string]string
	}{
		{
			name: "wildcard origin rejected",
			env: map[string]string{
				EnvTableName:      "patto-dev-main",
				EnvTurnKeyID:      "k1",
				EnvSSMTurnParam:   "/patto/dev/turn-api-token",
				EnvAllowedOrigins: "*",
			},
		},
		{
			name: "origin with path rejected",
			env: map[string]string{
				EnvTableName:      "patto-dev-main",
				EnvTurnKeyID:      "k1",
				EnvSSMTurnParam:   "/patto/dev/turn-api-token",
				EnvAllowedOrigins: "https://patto.example.com/chat",
			},
		},
		{
			name: "empty comma-only origins rejected",
			env: map[string]string{
				EnvTableName:      "patto-dev-main",
				EnvTurnKeyID:      "k1",
				EnvSSMTurnParam:   "/patto/dev/turn-api-token",
				EnvAllowedOrigins: " , , ",
			},
		},
		{
			name: "zero user rate limit rejected",
			env: map[string]string{
				EnvTableName:         "patto-dev-main",
				EnvTurnKeyID:         "k1",
				EnvSSMTurnParam:      "/patto/dev/turn-api-token",
				EnvTurnRateLimitUser: "0",
			},
		},
		{
			name: "room rate limit below 2 rejected",
			env: map[string]string{
				EnvTableName:         "patto-dev-main",
				EnvTurnKeyID:         "k1",
				EnvSSMTurnParam:      "/patto/dev/turn-api-token",
				EnvTurnRateLimitRoom: "1",
			},
		},
		{
			name: "excessive room rate limit rejected",
			env: map[string]string{
				EnvTableName:         "patto-dev-main",
				EnvTurnKeyID:         "k1",
				EnvSSMTurnParam:      "/patto/dev/turn-api-token",
				EnvTurnRateLimitRoom: "10001",
			},
		},
		{
			name: "non-numeric rate limit rejected",
			env: map[string]string{
				EnvTableName:         "patto-dev-main",
				EnvTurnKeyID:         "k1",
				EnvSSMTurnParam:      "/patto/dev/turn-api-token",
				EnvTurnRateLimitUser: "many",
			},
		},
		{
			name: "invalid turnstile hostname rejected",
			env: map[string]string{
				EnvTableName:         "patto-dev-main",
				EnvTurnKeyID:         "k1",
				EnvSSMTurnParam:      "/patto/dev/turn-api-token",
				EnvTurnstileHostname: "https://patto.example.com",
			},
		},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, loadErr := LoadConfig(mapEnv(tc.env)); !errors.Is(loadErr, ErrInvalidConfig) {
				t.Fatalf("expected ErrInvalidConfig, got %v", loadErr)
			}
		})
	}
}

func TestInitAppTurnstileSSMWiringAndNoopFallback(t *testing.T) {
	const turnSecret = "turn-secret-ssm-value"
	const turnstileSecret = "turnstile-secret-ssm-value"

	ssmClient := &stubSSM{
		fn: func(_ context.Context, in *ssm.GetParameterInput) (*ssm.GetParameterOutput, error) {
			if !aws.ToBool(in.WithDecryption) {
				t.Error("expected WithDecryption=true")
			}
			switch aws.ToString(in.Name) {
			case "/patto/dev/turn-api-token":
				return &ssm.GetParameterOutput{
					Parameter: &ssmtypes.Parameter{Name: in.Name, Value: aws.String(turnSecret)},
				}, nil
			case "/patto/dev/turnstile-secret-key":
				return &ssm.GetParameterOutput{
					Parameter: &ssmtypes.Parameter{Name: in.Name, Value: aws.String(turnstileSecret)},
				}, nil
			default:
				return nil, errors.New("unknown parameter")
			}
		},
	}

	noopCfg, err := LoadConfig(mapEnv(map[string]string{
		EnvTableName:    "patto-dev-main",
		EnvTurnKeyID:    "k1",
		EnvSSMTurnParam: "/patto/dev/turn-api-token",
	}))
	if err != nil {
		t.Fatalf("LoadConfig noop: %v", err)
	}
	noopApp, err := InitApp(context.Background(), noopCfg, Dependencies{
		DDB: &stubDDB{},
		SSM: ssmClient,
	})
	if err != nil {
		t.Fatalf("InitApp noop: %v", err)
	}
	if verifyErr := noopApp.Turnstile.Verify(context.Background(), "", ""); verifyErr != nil {
		t.Fatalf("expected noop verifier to pass when Turnstile SSM param is unset: %v", verifyErr)
	}
	if ssmClient.calls.Load() != 1 {
		t.Fatalf("expected only TURN SSM call when Turnstile param unset, got %d", ssmClient.calls.Load())
	}

	tsCfg, err := LoadConfig(mapEnv(map[string]string{
		EnvTableName:         "patto-dev-main",
		EnvTurnKeyID:         "k1",
		EnvSSMTurnParam:      "/patto/dev/turn-api-token",
		EnvSSMTurnstileParam: "/patto/dev/turnstile-secret-key",
		EnvTurnstileHostname: "patto.example.com",
		EnvTurnstileAction:   "match_join",
	}))
	if err != nil {
		t.Fatalf("LoadConfig turnstile: %v", err)
	}
	tsApp, err := InitApp(context.Background(), tsCfg, Dependencies{
		DDB: &stubDDB{},
		SSM: ssmClient,
	})
	if err != nil {
		t.Fatalf("InitApp turnstile: %v", err)
	}
	if verifyErr := tsApp.Turnstile.Verify(context.Background(), "", ""); verifyErr == nil {
		t.Fatal("expected HTTP Turnstile verifier to reject empty token")
	}
	if ssmClient.calls.Load() != 3 {
		t.Fatalf("expected 3 total SSM calls (1 turn + 1 turn + 1 turnstile), got %d", ssmClient.calls.Load())
	}
	if formatted := fmt.Sprintf("%+v", tsApp); strings.Contains(formatted, turnstileSecret) || strings.Contains(formatted, turnSecret) {
		t.Fatal("secret leaked into App formatting")
	}

	handler, err := NewHandlerFromApp(tsApp, nil)
	if err != nil || handler == nil {
		t.Fatalf("NewHandlerFromApp failed: handler=%v err=%v", handler, err)
	}
	if _, nilErr := NewHandlerFromApp(nil, nil); !errors.Is(nilErr, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for nil app, got %v", nilErr)
	}

	started := false
	code := runWith(mapEnv(map[string]string{}), func(_ any) {
		started = true
	})
	if code != 1 || started {
		t.Fatalf("runWith invalid env = (code=%d, started=%v), want (1, false)", code, started)
	}
}
