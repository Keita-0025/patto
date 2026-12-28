package main

import (
	"context"
	"encoding"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"
)

const redactedSecret = "[REDACTED]"

var (
	ErrInvalidSecretType = errors.New("killswitch: ssm parameter must be SecureString")
	ErrEmptySecret       = errors.New("killswitch: ssm parameter value is empty or invalid")
)

var (
	_ fmt.Stringer           = SecretString{}
	_ fmt.GoStringer         = SecretString{}
	_ encoding.TextMarshaler = SecretString{}
	_ json.Marshaler         = SecretString{}
	_ slog.LogValuer         = SecretString{}
)

// SecretString keeps the raw secret behind a closure so reflection-based
// formatters (%+v/%#v on unexported fields) cannot print the plaintext value.
type SecretString struct {
	reveal func() string
}

func NewSecretString(raw string) SecretString {
	if raw == "" {
		return SecretString{}
	}
	val := raw
	return SecretString{
		reveal: func() string { return val },
	}
}

func (s SecretString) expose() string {
	if s.reveal == nil {
		return ""
	}
	return s.reveal()
}

func (s SecretString) IsEmpty() bool {
	return strings.TrimSpace(s.expose()) == ""
}

func (s SecretString) String() string {
	return redactedSecret
}

func (s SecretString) GoString() string {
	return redactedSecret
}

func (s SecretString) MarshalText() ([]byte, error) {
	return []byte(redactedSecret), nil
}

func (s SecretString) MarshalJSON() ([]byte, error) {
	return json.Marshal(redactedSecret)
}

func (s SecretString) LogValue() slog.Value {
	return slog.StringValue(redactedSecret)
}

type SSMAPI interface {
	GetParameter(ctx context.Context, params *ssm.GetParameterInput, optFns ...func(*ssm.Options)) (*ssm.GetParameterOutput, error)
}

var _ SSMAPI = (*ssm.Client)(nil)

func FetchSSMSecret(ctx context.Context, client SSMAPI, paramName string) (SecretString, error) {
	if ctx == nil {
		return SecretString{}, fmt.Errorf("%w: context is required", ErrInvalidConfig)
	}
	if client == nil {
		return SecretString{}, fmt.Errorf("%w: ssm client is required", ErrInvalidConfig)
	}
	trimmedName := strings.TrimSpace(paramName)
	if !isValidSSMParamName(trimmedName) {
		return SecretString{}, fmt.Errorf("%w: invalid ssm parameter name", ErrInvalidConfig)
	}

	out, err := client.GetParameter(ctx, &ssm.GetParameterInput{
		Name:           aws.String(trimmedName),
		WithDecryption: aws.Bool(true),
	})
	if err != nil {
		return SecretString{}, fmt.Errorf("killswitch: fetch ssm parameter %s: %w", trimmedName, err)
	}
	if out == nil || out.Parameter == nil {
		return SecretString{}, ErrEmptySecret
	}
	if out.Parameter.Type != ssmtypes.ParameterTypeSecureString {
		return SecretString{}, fmt.Errorf("%w: parameter %s", ErrInvalidSecretType, trimmedName)
	}
	if out.Parameter.Value == nil {
		return SecretString{}, ErrEmptySecret
	}

	raw := *out.Parameter.Value
	if raw == "" || !isPrintableASCIINoSpace(raw) {
		return SecretString{}, ErrEmptySecret
	}
	return NewSecretString(raw), nil
}
