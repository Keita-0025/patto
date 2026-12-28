package turnstile

import (
	"encoding"
	"encoding/json"
	"fmt"
	"log/slog"
)

const redactedSecret = "[REDACTED]"

var (
	_ fmt.Stringer           = SecretString{}
	_ fmt.GoStringer         = SecretString{}
	_ encoding.TextMarshaler = SecretString{}
	_ json.Marshaler         = SecretString{}
	_ slog.LogValuer         = SecretString{}
)

// SecretString holds a secret behind a closure so reflection-based formatters
// (including %+v/%#v on unexported struct fields) cannot reveal the raw value.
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

func (s SecretString) IsEmpty() bool {
	return s.expose() == ""
}

func (s SecretString) expose() string {
	if s.reveal == nil {
		return ""
	}
	return s.reveal()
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
