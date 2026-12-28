package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"
)

type stubSSM struct {
	lastInput *ssm.GetParameterInput
	calls     int
	fn        func(ctx context.Context, params *ssm.GetParameterInput) (*ssm.GetParameterOutput, error)
}

func (s *stubSSM) GetParameter(ctx context.Context, params *ssm.GetParameterInput, _ ...func(*ssm.Options)) (*ssm.GetParameterOutput, error) {
	s.calls++
	s.lastInput = params
	return s.fn(ctx, params)
}

func TestSecretStringRedaction(t *testing.T) {
	const raw = "cf-super-secret-analytics-token-987654321"
	secret := NewSecretString(raw)

	type holder struct {
		token SecretString
		Token SecretString `json:"token"`
	}
	h := holder{token: secret, Token: secret}

	formatted := []string{
		secret.String(),
		secret.GoString(),
		fmt.Sprintf("secret=%s", secret),
		fmt.Sprintf("%v", secret),
		fmt.Sprintf("%+v", secret),
		fmt.Sprintf("%#v", secret),
		fmt.Sprintf("%+v", h),
		fmt.Sprintf("%#v", h),
	}
	for i, got := range formatted {
		if strings.Contains(got, raw) {
			t.Fatalf("formatted[%d] leaked raw secret: %q", i, got)
		}
		if !strings.Contains(got, redactedSecret) && i < 6 {
			t.Fatalf("formatted[%d] = %q, want %q", i, got, redactedSecret)
		}
	}

	textBytes, err := secret.MarshalText()
	if err != nil {
		t.Fatalf("MarshalText: %v", err)
	}
	if string(textBytes) != redactedSecret || strings.Contains(string(textBytes), raw) {
		t.Fatalf("MarshalText = %q, want %q", string(textBytes), redactedSecret)
	}

	jsonBytes, err := json.Marshal(h)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	if strings.Contains(string(jsonBytes), raw) {
		t.Fatalf("json.Marshal leaked raw secret: %s", string(jsonBytes))
	}
	if string(jsonBytes) != `{"token":"[REDACTED]"}` {
		t.Fatalf("json.Marshal = %s, want {\"token\":\"[REDACTED]\"}", string(jsonBytes))
	}

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
	logger.Info("secret log check", "secret", secret, "holder", h)
	if strings.Contains(logBuf.String(), raw) {
		t.Fatalf("slog output leaked raw secret: %s", logBuf.String())
	}
	if !strings.Contains(logBuf.String(), redactedSecret) {
		t.Fatalf("slog output did not include redacted marker: %s", logBuf.String())
	}
}

func TestFetchSSMSecret(t *testing.T) {
	t.Run("accepts SecureString with decryption", func(t *testing.T) {
		stub := &stubSSM{
			fn: func(_ context.Context, _ *ssm.GetParameterInput) (*ssm.GetParameterOutput, error) {
				return &ssm.GetParameterOutput{
					Parameter: &ssmtypes.Parameter{
						Type:  ssmtypes.ParameterTypeSecureString,
						Value: aws.String("cf-analytics-secret-token"),
					},
				}, nil
			},
		}

		got, err := FetchSSMSecret(context.Background(), stub, "/patto/dev/cf-analytics-token")
		if err != nil {
			t.Fatalf("FetchSSMSecret: %v", err)
		}
		if stub.lastInput == nil || aws.ToString(stub.lastInput.Name) != "/patto/dev/cf-analytics-token" || !aws.ToBool(stub.lastInput.WithDecryption) {
			t.Fatalf("unexpected GetParameter input: %+v", stub.lastInput)
		}
		if got.IsEmpty() || got.String() != redactedSecret {
			t.Fatalf("unexpected SecretString state")
		}
	})

	nonSecureTypes := []ssmtypes.ParameterType{
		ssmtypes.ParameterTypeString,
		ssmtypes.ParameterTypeStringList,
		"",
	}
	for _, paramType := range nonSecureTypes {
		t.Run("rejects non-SecureString type "+string(paramType), func(t *testing.T) {
			const secretVal = "plaintext-must-not-leak"
			stub := &stubSSM{
				fn: func(_ context.Context, _ *ssm.GetParameterInput) (*ssm.GetParameterOutput, error) {
					return &ssm.GetParameterOutput{
						Parameter: &ssmtypes.Parameter{
							Type:  paramType,
							Value: aws.String(secretVal),
						},
					}, nil
				},
			}

			_, err := FetchSSMSecret(context.Background(), stub, "/patto/dev/cf-analytics-token")
			if !errors.Is(err, ErrInvalidSecretType) {
				t.Fatalf("expected ErrInvalidSecretType, got %v", err)
			}
			if strings.Contains(err.Error(), secretVal) {
				t.Fatalf("error leaked parameter value: %v", err)
			}
		})
	}

	t.Run("rejects empty, whitespace, control, or non-ASCII secret values", func(t *testing.T) {
		for _, badVal := range []string{"", "   ", " leading", "trailing ", "line1\nline2", "tok\r", "tok\tval", "全角トークン"} {
			stub := &stubSSM{
				fn: func(_ context.Context, _ *ssm.GetParameterInput) (*ssm.GetParameterOutput, error) {
					return &ssm.GetParameterOutput{
						Parameter: &ssmtypes.Parameter{
							Type:  ssmtypes.ParameterTypeSecureString,
							Value: aws.String(badVal),
						},
					}, nil
				},
			}
			if _, err := FetchSSMSecret(context.Background(), stub, "/patto/dev/cf-analytics-token"); !errors.Is(err, ErrEmptySecret) {
				t.Fatalf("expected ErrEmptySecret for %q, got %v", badVal, err)
			}
		}
	})

	t.Run("rejects invalid inputs and nil/error SSM responses", func(t *testing.T) {
		var nilCtx context.Context
		validStub := &stubSSM{
			fn: func(_ context.Context, _ *ssm.GetParameterInput) (*ssm.GetParameterOutput, error) {
				return nil, nil
			},
		}
		if _, err := FetchSSMSecret(nilCtx, validStub, "/patto/dev/cf-analytics-token"); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("expected ErrInvalidConfig for nil ctx, got %v", err)
		}
		if _, err := FetchSSMSecret(context.Background(), nil, "/patto/dev/cf-analytics-token"); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("expected ErrInvalidConfig for nil client, got %v", err)
		}
		if _, err := FetchSSMSecret(context.Background(), validStub, "/patto/bad param"); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("expected ErrInvalidConfig for invalid param name, got %v", err)
		}
		if _, err := FetchSSMSecret(context.Background(), validStub, "/patto/dev/cf-analytics-token"); !errors.Is(err, ErrEmptySecret) {
			t.Fatalf("expected ErrEmptySecret for nil output, got %v", err)
		}

		nilValueStub := &stubSSM{
			fn: func(_ context.Context, _ *ssm.GetParameterInput) (*ssm.GetParameterOutput, error) {
				return &ssm.GetParameterOutput{
					Parameter: &ssmtypes.Parameter{
						Type:  ssmtypes.ParameterTypeSecureString,
						Value: nil,
					},
				}, nil
			},
		}
		if _, err := FetchSSMSecret(context.Background(), nilValueStub, "/patto/dev/cf-analytics-token"); !errors.Is(err, ErrEmptySecret) {
			t.Fatalf("expected ErrEmptySecret for nil value, got %v", err)
		}

		boom := errors.New("ssm unavailable")
		errStub := &stubSSM{
			fn: func(_ context.Context, _ *ssm.GetParameterInput) (*ssm.GetParameterOutput, error) {
				return nil, boom
			},
		}
		if _, err := FetchSSMSecret(context.Background(), errStub, "/patto/dev/cf-analytics-token"); !errors.Is(err, boom) {
			t.Fatalf("expected wrapped SSM error, got %v", err)
		}
	})
}
