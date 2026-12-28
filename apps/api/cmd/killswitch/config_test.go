package main

import (
	"errors"
	"math"
	"strconv"
	"testing"
	"time"
)

func mapEnv(values map[string]string) func(string) string {
	return func(k string) string {
		return values[k]
	}
}

func TestLoadConfigDefaultsAndOverrides(t *testing.T) {
	t.Run("minimal valid config uses safe defaults", func(t *testing.T) {
		cfg, err := LoadConfig(mapEnv(map[string]string{
			EnvTargetFunctionName: "patto-dev-api",
		}))
		if err != nil {
			t.Fatalf("LoadConfig returned unexpected error: %v", err)
		}
		if cfg.TargetFunctionName != "patto-dev-api" {
			t.Fatalf("TargetFunctionName = %q, want patto-dev-api", cfg.TargetFunctionName)
		}
		if cfg.TurnLimitGB != DefaultTurnLimitGB {
			t.Fatalf("TurnLimitGB = %d, want %d", cfg.TurnLimitGB, DefaultTurnLimitGB)
		}
		if cfg.TurnLimitBytes() != 800_000_000_000 {
			t.Fatalf("TurnLimitBytes = %d, want 800000000000", cfg.TurnLimitBytes())
		}
		if cfg.CFGraphQLURL != DefaultCFGraphQLURL {
			t.Fatalf("CFGraphQLURL = %q, want %q", cfg.CFGraphQLURL, DefaultCFGraphQLURL)
		}
		if cfg.CFHTTPTimeout != DefaultCFHTTPTimeout {
			t.Fatalf("CFHTTPTimeout = %s, want %s", cfg.CFHTTPTimeout, DefaultCFHTTPTimeout)
		}
		if cfg.DryRun {
			t.Fatalf("DryRun = true, want false")
		}
		if cfg.CFCheckEnabled() {
			t.Fatalf("CFCheckEnabled = true, want false")
		}
	})

	t.Run("all optional fields at upper bounds and Lambda ARN target", func(t *testing.T) {
		const targetARN = "arn:aws:lambda:ap-northeast-1:123456789012:function:patto-dev-api"
		cfg, err := LoadConfig(mapEnv(map[string]string{
			EnvTargetFunctionName:    targetARN,
			EnvKillswitchSNSTopicARN: "arn:aws:sns:ap-northeast-1:123456789012:patto-dev-killswitch",
			EnvCFAccountID:           "cf-account-0123456789abcdef",
			EnvSSMCFAnalyticsParam:   "/patto/dev/cf-analytics-token",
			EnvTurnLimitGB:           "1000",
			EnvCFGraphQLURL:          "https://example.cloudflare.test/client/v4/graphql",
			EnvCFHTTPTimeoutMS:       "30000",
			EnvDryRun:                "true",
			EnvAWSRegion:             "ap-northeast-1",
			EnvSelfFunctionName:      "patto-dev-killswitch",
		}))
		if err != nil {
			t.Fatalf("LoadConfig returned unexpected error: %v", err)
		}
		if cfg.TargetFunctionName != targetARN {
			t.Fatalf("TargetFunctionName = %q, want %q", cfg.TargetFunctionName, targetARN)
		}
		if !cfg.CFCheckEnabled() {
			t.Fatalf("CFCheckEnabled = false, want true")
		}
		if cfg.TurnLimitGB != 1000 || cfg.TurnLimitBytes() != 1_000_000_000_000 {
			t.Fatalf("unexpected TurnLimit: %d (%d bytes)", cfg.TurnLimitGB, cfg.TurnLimitBytes())
		}
		if cfg.CFHTTPTimeout != 30*time.Second {
			t.Fatalf("CFHTTPTimeout = %s, want 30s", cfg.CFHTTPTimeout)
		}
		if !cfg.DryRun {
			t.Fatalf("DryRun = false, want true")
		}
	})

	t.Run("lower bounds and explicit dry run false", func(t *testing.T) {
		cfg, err := LoadConfig(mapEnv(map[string]string{
			EnvTargetFunctionName: "patto-dev-api",
			EnvTurnLimitGB:        "1",
			EnvCFHTTPTimeoutMS:    "1",
			EnvDryRun:             "false",
		}))
		if err != nil {
			t.Fatalf("LoadConfig returned unexpected error: %v", err)
		}
		if cfg.TurnLimitGB != 1 || cfg.TurnLimitBytes() != 1_000_000_000 {
			t.Fatalf("unexpected TurnLimit: %d", cfg.TurnLimitGB)
		}
		if cfg.CFHTTPTimeout != time.Millisecond {
			t.Fatalf("CFHTTPTimeout = %s, want 1ms", cfg.CFHTTPTimeout)
		}
		if cfg.DryRun {
			t.Fatalf("DryRun = true, want false")
		}
	})
}

func TestLoadConfigValidationErrors(t *testing.T) {
	if _, err := LoadConfig(nil); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for nil getenv, got %v", err)
	}

	overflowBeforeMultiply := strconv.FormatInt(math.MaxInt64, 10)
	nearOverflowInt64 := strconv.FormatInt(math.MaxInt64/int64(time.Millisecond)+1, 10)

	cases := []struct {
		name string
		env  map[string]string
	}{
		{
			name: "missing target function name",
			env:  map[string]string{},
		},
		{
			name: "whitespace target function name",
			env: map[string]string{
				EnvTargetFunctionName: "patto dev api",
			},
		},
		{
			name: "target function matches self function name",
			env: map[string]string{
				EnvTargetFunctionName: "patto-dev-killswitch",
				EnvSelfFunctionName:   "patto-dev-killswitch",
			},
		},
		{
			name: "target function ARN matches self function name",
			env: map[string]string{
				EnvTargetFunctionName: "arn:aws:lambda:ap-northeast-1:123456789012:function:patto-dev-killswitch",
				EnvSelfFunctionName:   "patto-dev-killswitch",
			},
		},
		{
			name: "target qualified ARN matches self function name",
			env: map[string]string{
				EnvTargetFunctionName: "arn:aws:lambda:ap-northeast-1:123456789012:function:patto-dev-killswitch:live",
				EnvSelfFunctionName:   "patto-dev-killswitch",
			},
		},
		{
			name: "turn limit below min",
			env: map[string]string{
				EnvTargetFunctionName: "patto-dev-api",
				EnvTurnLimitGB:        "0",
			},
		},
		{
			name: "turn limit above max",
			env: map[string]string{
				EnvTargetFunctionName: "patto-dev-api",
				EnvTurnLimitGB:        "1001",
			},
		},
		{
			name: "turn limit non integer",
			env: map[string]string{
				EnvTargetFunctionName: "patto-dev-api",
				EnvTurnLimitGB:        "800GB",
			},
		},
		{
			name: "http url rejected for graphql endpoint",
			env: map[string]string{
				EnvTargetFunctionName: "patto-dev-api",
				EnvCFGraphQLURL:       "http://api.cloudflare.com/client/v4/graphql",
			},
		},
		{
			name: "graphql endpoint with query rejected",
			env: map[string]string{
				EnvTargetFunctionName: "patto-dev-api",
				EnvCFGraphQLURL:       "https://api.cloudflare.com/client/v4/graphql?a=1",
			},
		},
		{
			name: "graphql endpoint with userinfo rejected",
			env: map[string]string{
				EnvTargetFunctionName: "patto-dev-api",
				EnvCFGraphQLURL:       "https://user:pass@api.cloudflare.com/client/v4/graphql",
			},
		},
		{
			name: "timeout zero rejected",
			env: map[string]string{
				EnvTargetFunctionName: "patto-dev-api",
				EnvCFHTTPTimeoutMS:    "0",
			},
		},
		{
			name: "timeout negative rejected",
			env: map[string]string{
				EnvTargetFunctionName: "patto-dev-api",
				EnvCFHTTPTimeoutMS:    "-5",
			},
		},
		{
			name: "timeout above 30000ms rejected",
			env: map[string]string{
				EnvTargetFunctionName: "patto-dev-api",
				EnvCFHTTPTimeoutMS:    "30001",
			},
		},
		{
			name: "timeout max int64 rejected before duration multiply overflow",
			env: map[string]string{
				EnvTargetFunctionName: "patto-dev-api",
				EnvCFHTTPTimeoutMS:    overflowBeforeMultiply,
			},
		},
		{
			name: "timeout near duration multiply overflow rejected",
			env: map[string]string{
				EnvTargetFunctionName: "patto-dev-api",
				EnvCFHTTPTimeoutMS:    nearOverflowInt64,
			},
		},
		{
			name: "timeout exceeding int64 range rejected",
			env: map[string]string{
				EnvTargetFunctionName: "patto-dev-api",
				EnvCFHTTPTimeoutMS:    "99999999999999999999999",
			},
		},
		{
			name: "invalid dry run value rejected",
			env: map[string]string{
				EnvTargetFunctionName: "patto-dev-api",
				EnvDryRun:             "yes",
			},
		},
		{
			name: "invalid sns topic arn rejected",
			env: map[string]string{
				EnvTargetFunctionName:    "patto-dev-api",
				EnvKillswitchSNSTopicARN: "arn:aws:sqs:ap-northeast-1:123456789012:wrong-service",
			},
		},
		{
			name: "invalid cf account id rejected",
			env: map[string]string{
				EnvTargetFunctionName: "patto-dev-api",
				EnvCFAccountID:        "bad/account",
			},
		},
		{
			name: "invalid ssm param name rejected",
			env: map[string]string{
				EnvTargetFunctionName:  "patto-dev-api",
				EnvSSMCFAnalyticsParam: "/patto/dev/bad param",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := LoadConfig(mapEnv(tc.env)); !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("expected ErrInvalidConfig, got %v", err)
			}
		})
	}
}
