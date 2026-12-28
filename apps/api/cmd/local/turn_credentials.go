package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Keita-0025/patto/apps/api/internal/call"
)

const (
	maxTurnCredentialsBodyBytes = 4 * 1024
	maxTurnstileTokenBytes      = 4096
	defaultTurnUserRateLimit    = 5
	defaultTurnRoomRateLimit    = 10
	defaultTurnRateWindow       = 10 * time.Minute
	turnstileVerifyTimeout      = 5 * time.Second
)

type TurnstileVerifier interface {
	Verify(ctx context.Context, token string, remoteIP string) error
}

type noopTurnstileVerifier struct{}

func (noopTurnstileVerifier) Verify(_ context.Context, _ string, _ string) error {
	return nil
}

func NewNoopTurnstileVerifier() TurnstileVerifier {
	return noopTurnstileVerifier{}
}

func isValidTurnstileTokenFormat(token string) bool {
	if token == "" || len(token) > maxTurnstileTokenBytes {
		return false
	}
	for i := 0; i < len(token); i++ {
		if token[i] < 0x21 || token[i] > 0x7e {
			return false
		}
	}
	return true
}

type turnCredentialsRequest struct {
	RoomID string `json:"roomId"`
	UserID string `json:"userId"`
}

type httpErrorResponse struct {
	Error string `json:"error"`
}

func extractClientIP(remoteAddr string) string {
	trimmed := strings.TrimSpace(remoteAddr)
	if trimmed == "" {
		return ""
	}
	host, _, err := net.SplitHostPort(trimmed)
	if err == nil {
		return host
	}
	return strings.Trim(trimmed, "[]")
}

func retryAfterSeconds(d time.Duration) int {
	if d <= 0 {
		return 1
	}
	secs := d / time.Second
	if d%time.Second != 0 {
		secs++
	}
	if secs < 1 {
		return 1
	}
	return int(secs)
}

func writeNoStoreJSON(w http.ResponseWriter, status int, payload any) {
	body, err := json.Marshal(payload)
	if err != nil {
		status = http.StatusInternalServerError
		body = []byte(`{"error":"internal_error"}`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func isValidRequestID(raw string) bool {
	return raw != "" && strings.TrimSpace(raw) == raw
}

func isAllowedJSONContentType(values []string) bool {
	if len(values) == 0 {
		return true
	}
	if len(values) > 1 {
		return false
	}
	trimmed := strings.TrimSpace(values[0])
	if trimmed == "" {
		return true
	}
	mediaType, _, err := mime.ParseMediaType(trimmed)
	return err == nil && strings.EqualFold(mediaType, "application/json")
}

func parseTurnCredentialsRequest(w http.ResponseWriter, r *http.Request) (turnCredentialsRequest, error) {
	if !isAllowedJSONContentType(r.Header.Values("Content-Type")) {
		return turnCredentialsRequest{}, errors.New("unsupported content type")
	}
	if r.Body == nil {
		return turnCredentialsRequest{}, errors.New("empty request body")
	}
	limited := http.MaxBytesReader(w, r.Body, maxTurnCredentialsBodyBytes)
	defer func() {
		_ = limited.Close()
	}()

	dec := json.NewDecoder(limited)
	dec.DisallowUnknownFields()

	var req turnCredentialsRequest
	if err := dec.Decode(&req); err != nil {
		return turnCredentialsRequest{}, err
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return turnCredentialsRequest{}, errors.New("unexpected trailing json")
	}
	if !isValidRequestID(req.RoomID) || !isValidRequestID(req.UserID) {
		return turnCredentialsRequest{}, errors.New("missing roomId or userId")
	}
	return req, nil
}

func (h *Hub) allowTurnCredentialsRate(userID string, roomID string, now time.Time) (bool, time.Duration) {
	h.turnRateMu.Lock()
	defer h.turnRateMu.Unlock()

	userAllowed, userRetry := h.turnUserLimiter.CanAllow(userID, now)
	roomAllowed, roomRetry := h.turnRoomLimiter.CanAllow(roomID, now)
	if !userAllowed || !roomAllowed {
		return false, max(userRetry, roomRetry)
	}
	if okUser, retryUser := h.turnUserLimiter.Allow(userID, now); !okUser {
		return false, retryUser
	}
	if okRoom, retryRoom := h.turnRoomLimiter.Allow(roomID, now); !okRoom {
		return false, retryRoom
	}
	return true, 0
}

func (h *Hub) allowTurnCredentialsPairRate(callerID string, calleeID string, roomID string, now time.Time) (bool, time.Duration) {
	h.turnRateMu.Lock()
	defer h.turnRateMu.Unlock()

	callerAllowed, callerRetry := h.turnUserLimiter.CanAllow(callerID, now)
	calleeAllowed, calleeRetry := h.turnUserLimiter.CanAllow(calleeID, now)
	roomAllowed, roomRetry := h.turnRoomLimiter.CanAllowN(roomID, 2, now)
	if !callerAllowed || !calleeAllowed || !roomAllowed {
		return false, max(callerRetry, max(calleeRetry, roomRetry))
	}
	if okCaller, retryCaller := h.turnUserLimiter.Allow(callerID, now); !okCaller {
		return false, retryCaller
	}
	if okCallee, retryCallee := h.turnUserLimiter.Allow(calleeID, now); !okCallee {
		return false, retryCallee
	}
	if okRoom, retryRoom := h.turnRoomLimiter.AllowN(roomID, 2, now); !okRoom {
		return false, retryRoom
	}
	return true, 0
}

func (h *Hub) ServeTurnCredentials(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")

	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeNoStoreJSON(w, http.StatusMethodNotAllowed, httpErrorResponse{Error: "method_not_allowed"})
		return
	}
	if !isAllowedOrigin(r) {
		writeNoStoreJSON(w, http.StatusForbidden, httpErrorResponse{Error: "origin_not_allowed"})
		return
	}

	req, err := parseTurnCredentialsRequest(w, r)
	if err != nil {
		writeNoStoreJSON(w, http.StatusBadRequest, httpErrorResponse{Error: "invalid_request"})
		return
	}

	if authErr := h.store.AuthorizeTurnCredentials(req.UserID, req.RoomID); authErr != nil {
		writeNoStoreJSON(w, http.StatusForbidden, httpErrorResponse{Error: "forbidden"})
		return
	}

	provider := h.getCallProvider()
	if provider == nil {
		writeNoStoreJSON(w, http.StatusBadGateway, httpErrorResponse{Error: "turn_credentials_unavailable"})
		return
	}

	if allowed, retryAfter := h.allowTurnCredentialsRate(req.UserID, req.RoomID, h.store.Now()); !allowed {
		w.Header().Set("Retry-After", strconv.Itoa(retryAfterSeconds(retryAfter)))
		writeNoStoreJSON(w, http.StatusTooManyRequests, httpErrorResponse{Error: "rate_limit_exceeded"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), callIssueTimeout)
	defer cancel()

	creds, err := provider.IssueCredentials(ctx, req.RoomID, req.UserID)
	if err != nil {
		writeNoStoreJSON(w, http.StatusBadGateway, httpErrorResponse{Error: "turn_credentials_unavailable"})
		return
	}
	if validateErr := call.ValidateSessionCredentials(creds); validateErr != nil {
		writeNoStoreJSON(w, http.StatusBadGateway, httpErrorResponse{Error: "invalid_turn_credentials"})
		return
	}
	if reAuthErr := h.store.AuthorizeTurnCredentials(req.UserID, req.RoomID); reAuthErr != nil {
		writeNoStoreJSON(w, http.StatusForbidden, httpErrorResponse{Error: "forbidden"})
		return
	}

	writeNoStoreJSON(w, http.StatusOK, creds)
}
