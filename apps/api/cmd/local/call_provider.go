package main

import (
	"context"
	"errors"
	"os"
	"strings"

	"github.com/Keita-0025/patto/apps/api/internal/call"
)

const (
	defaultLocalTurnURL = "turn:127.0.0.1:3478?transport=udp"
	defaultLocalTurnTTL = 300
)

var errInvalidTurnURL = errors.New("local call provider: non-turn url rejected")

type LocalCallProvider struct {
	turnURL    string
	username   string
	credential string
	ttlSeconds int
}

func NewLocalCallProviderFromEnv() *LocalCallProvider {
	rawURL := strings.TrimSpace(os.Getenv("PATTO_LOCAL_TURN_URL"))
	if rawURL == "" {
		rawURL = defaultLocalTurnURL
	}
	return &LocalCallProvider{
		turnURL:    rawURL,
		username:   strings.TrimSpace(os.Getenv("PATTO_LOCAL_TURN_USERNAME")),
		credential: strings.TrimSpace(os.Getenv("PATTO_LOCAL_TURN_CREDENTIAL")),
		ttlSeconds: defaultLocalTurnTTL,
	}
}

func isTurnURL(raw string) bool {
	lower := strings.ToLower(strings.TrimSpace(raw))
	return strings.HasPrefix(lower, "turn:") || strings.HasPrefix(lower, "turns:")
}

func (p *LocalCallProvider) IssueCredentials(_ context.Context, _ string, userID string) (call.SessionCredentials, error) {
	if !isTurnURL(p.turnURL) {
		return call.SessionCredentials{}, errInvalidTurnURL
	}
	username := p.username
	credential := p.credential
	// Browsers reject turn:/turns: RTCIceServer entries without both username and credential.
	if username == "" {
		username = "local-" + userID
	}
	if credential == "" {
		credential = generateUUIDv4()
	}
	server := call.ICEServer{
		URLs:       []string{p.turnURL},
		Username:   username,
		Credential: credential,
	}
	return call.SessionCredentials{
		ICEServers: []call.ICEServer{server},
		TTLSeconds: p.ttlSeconds,
	}, nil
}
