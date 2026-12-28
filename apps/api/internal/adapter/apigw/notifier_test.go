package apigw_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/apigatewaymanagementapi"
	apigwtypes "github.com/aws/aws-sdk-go-v2/service/apigatewaymanagementapi/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"github.com/Keita-0025/patto/apps/api/internal/adapter/apigw"
)

type mockPoster struct {
	lastInput *apigatewaymanagementapi.PostToConnectionInput
	err       error
}

func (m *mockPoster) PostToConnection(_ context.Context, params *apigatewaymanagementapi.PostToConnectionInput, _ ...func(*apigatewaymanagementapi.Options)) (*apigatewaymanagementapi.PostToConnectionOutput, error) {
	m.lastInput = params
	if m.err != nil {
		return nil, m.err
	}
	return &apigatewaymanagementapi.PostToConnectionOutput{}, nil
}

func TestNewNotifierValidation(t *testing.T) {
	if _, err := apigw.NewNotifier(nil); !errors.Is(err, apigw.ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig, got %v", err)
	}
}

func TestSendEventSuccess(t *testing.T) {
	mock := &mockPoster{}
	notifier, err := apigw.NewNotifier(mock)
	if err != nil {
		t.Fatalf("NewNotifier: %v", err)
	}

	payload := map[string]any{"roomId": "room-1", "isCaller": true}
	if err := notifier.SendEvent(context.Background(), "conn-abc", "match.found", payload); err != nil {
		t.Fatalf("SendEvent: %v", err)
	}

	if mock.lastInput == nil {
		t.Fatal("expected PostToConnection call")
	}
	if aws.ToString(mock.lastInput.ConnectionId) != "conn-abc" {
		t.Fatalf("ConnectionId = %q, want conn-abc", aws.ToString(mock.lastInput.ConnectionId))
	}

	var decoded struct {
		Type    string         `json:"type"`
		Payload map[string]any `json:"payload"`
	}
	if err := json.Unmarshal(mock.lastInput.Data, &decoded); err != nil {
		t.Fatalf("unmarshal posted data: %v", err)
	}
	if decoded.Type != "match.found" {
		t.Fatalf("type = %q, want match.found", decoded.Type)
	}
	if decoded.Payload["roomId"] != "room-1" || decoded.Payload["isCaller"] != true {
		t.Fatalf("unexpected payload: %#v", decoded.Payload)
	}
}

func TestSendEventNormalizesGoneErrors(t *testing.T) {
	tests := []struct {
		name string
		err  error
	}{
		{
			name: "typed GoneException",
			err:  &apigwtypes.GoneException{Message: aws.String("gone")},
		},
		{
			name: "smithy generic GoneException",
			err: &smithy.GenericAPIError{
				Code:    "GoneException",
				Message: "connection closed",
			},
		},
		{
			name: "http 410 ResponseError",
			err: &smithyhttp.ResponseError{
				Response: &smithyhttp.Response{
					Response: &http.Response{StatusCode: http.StatusGone},
				},
				Err: errors.New("410 gone"),
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			notifier, err := apigw.NewNotifier(&mockPoster{err: tc.err})
			if err != nil {
				t.Fatalf("NewNotifier: %v", err)
			}
			sendErr := notifier.SendEvent(context.Background(), "conn-stale", "chat.message", map[string]string{"text": "hi"})
			if !errors.Is(sendErr, apigw.ErrConnectionGone) {
				t.Fatalf("expected ErrConnectionGone, got %v", sendErr)
			}
			if !apigw.IsConnectionGone(sendErr) {
				t.Fatal("IsConnectionGone returned false")
			}
		})
	}
}

func TestSendEventNonGoneErrorNotNormalizedAsGone(t *testing.T) {
	upstreamErr := &smithy.GenericAPIError{Code: "LimitExceededException", Message: "throttled"}
	notifier, err := apigw.NewNotifier(&mockPoster{err: upstreamErr})
	if err != nil {
		t.Fatalf("NewNotifier: %v", err)
	}

	sendErr := notifier.SendEvent(context.Background(), "conn-1", "chat.message", nil)
	if sendErr == nil {
		t.Fatal("expected error")
	}
	if errors.Is(sendErr, apigw.ErrConnectionGone) {
		t.Fatalf("non-410 error should not be ErrConnectionGone: %v", sendErr)
	}
	if !errors.Is(sendErr, upstreamErr) {
		t.Fatalf("expected wrapped upstream error, got %v", sendErr)
	}
}

func TestSendValidationAndPayloadLimit(t *testing.T) {
	mock := &mockPoster{}
	notifier, err := apigw.NewNotifier(mock)
	if err != nil {
		t.Fatalf("NewNotifier: %v", err)
	}

	if err := notifier.SendEvent(context.Background(), "", "ping", nil); !errors.Is(err, apigw.ErrInvalidConnectionID) {
		t.Fatalf("expected ErrInvalidConnectionID, got %v", err)
	}
	if err := notifier.SendEvent(context.Background(), "conn 1", "ping", nil); !errors.Is(err, apigw.ErrInvalidConnectionID) {
		t.Fatalf("expected ErrInvalidConnectionID for space, got %v", err)
	}
	if err := notifier.SendEvent(context.Background(), "conn-1", "", nil); !errors.Is(err, apigw.ErrInvalidEventType) {
		t.Fatalf("expected ErrInvalidEventType, got %v", err)
	}
	if err := notifier.SendRaw(context.Background(), "conn-1", nil); !errors.Is(err, apigw.ErrEmptyPayload) {
		t.Fatalf("expected ErrEmptyPayload, got %v", err)
	}

	oversized := bytes.Repeat([]byte("a"), apigw.MaxPayloadBytes+1)
	if err := notifier.SendRaw(context.Background(), "conn-1", oversized); !errors.Is(err, apigw.ErrPayloadTooLarge) {
		t.Fatalf("expected ErrPayloadTooLarge, got %v", err)
	}
	if mock.lastInput != nil {
		t.Fatal("PostToConnection should not be called on validation errors")
	}
}
