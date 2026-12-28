package apigw

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/apigatewaymanagementapi"
	apigwtypes "github.com/aws/aws-sdk-go-v2/service/apigatewaymanagementapi/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

// MaxPayloadBytes is the API Gateway WebSocket PostToConnection single-frame limit (128 KiB).
const MaxPayloadBytes = 128 * 1024

var (
	ErrInvalidConfig       = errors.New("apigw: invalid config")
	ErrInvalidConnectionID = errors.New("apigw: invalid connection id")
	ErrInvalidEventType    = errors.New("apigw: invalid event type")
	ErrEmptyPayload        = errors.New("apigw: empty payload")
	ErrPayloadTooLarge     = errors.New("apigw: payload exceeds 128 KiB limit")
	ErrConnectionGone      = errors.New("apigw: connection gone")
)

type ConnectionPoster interface {
	PostToConnection(ctx context.Context, params *apigatewaymanagementapi.PostToConnectionInput, optFns ...func(*apigatewaymanagementapi.Options)) (*apigatewaymanagementapi.PostToConnectionOutput, error)
}

var _ ConnectionPoster = (*apigatewaymanagementapi.Client)(nil)

type Event struct {
	Type    string `json:"type"`
	Payload any    `json:"payload,omitempty"`
}

type Notifier struct {
	client ConnectionPoster
}

func NewNotifier(client ConnectionPoster) (*Notifier, error) {
	if client == nil {
		return nil, fmt.Errorf("%w: client is required", ErrInvalidConfig)
	}
	return &Notifier{client: client}, nil
}

func (n *Notifier) SendEvent(ctx context.Context, connectionID string, eventType string, payload any) error {
	if n == nil || n.client == nil {
		return ErrInvalidConfig
	}
	if !isValidToken(connectionID) {
		return ErrInvalidConnectionID
	}
	if !isValidToken(eventType) {
		return ErrInvalidEventType
	}
	data, err := json.Marshal(Event{
		Type:    eventType,
		Payload: payload,
	})
	if err != nil {
		return fmt.Errorf("apigw: marshal event: %w", err)
	}
	return n.SendRaw(ctx, connectionID, data)
}

func (n *Notifier) SendRaw(ctx context.Context, connectionID string, data []byte) error {
	if n == nil || n.client == nil {
		return ErrInvalidConfig
	}
	if !isValidToken(connectionID) {
		return ErrInvalidConnectionID
	}
	if len(data) == 0 {
		return ErrEmptyPayload
	}
	if len(data) > MaxPayloadBytes {
		return ErrPayloadTooLarge
	}

	_, err := n.client.PostToConnection(ctx, &apigatewaymanagementapi.PostToConnectionInput{
		ConnectionId: aws.String(connectionID),
		Data:         data,
	})
	if err != nil {
		if isGoneError(err) {
			return fmt.Errorf("%w: %w", ErrConnectionGone, err)
		}
		return fmt.Errorf("apigw: post to connection: %w", err)
	}
	return nil
}

func IsConnectionGone(err error) bool {
	return errors.Is(err, ErrConnectionGone)
}

func isGoneError(err error) bool {
	var goneErr *apigwtypes.GoneException
	if errors.As(err, &goneErr) {
		return true
	}
	var respErr *smithyhttp.ResponseError
	if errors.As(err, &respErr) && respErr.HTTPStatusCode() == http.StatusGone {
		return true
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) && apiErr.ErrorCode() == "GoneException" {
		return true
	}
	return false
}

func isValidToken(raw string) bool {
	if raw == "" || strings.TrimSpace(raw) != raw {
		return false
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] <= 0x20 || raw[i] == 0x7f {
			return false
		}
	}
	return true
}
