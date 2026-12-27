package room

import (
	"errors"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const MaxMessageRunes = 500

var (
	ErrInvalidID       = errors.New("room: invalid id")
	ErrSameParticipant = errors.New("room: participants must be distinct")
	ErrAlreadyClosed   = errors.New("room: already closed")
	ErrEmptyMessage    = errors.New("room: empty message")
	ErrMessageTooLong  = errors.New("room: message too long")
)

type ID string

type UserID string

type State string

const (
	StateActive State = "active"
	StateClosed State = "closed"
)

type Room struct {
	ID           ID
	Participants [2]UserID
	State        State
	CreatedAt    time.Time
	ClosedAt     *time.Time
}

func isValidID(raw string) bool {
	return raw != "" && strings.TrimSpace(raw) == raw
}

func New(id ID, userA, userB UserID, now time.Time) (Room, error) {
	if !isValidID(string(id)) || !isValidID(string(userA)) || !isValidID(string(userB)) {
		return Room{}, ErrInvalidID
	}
	if userA == userB {
		return Room{}, ErrSameParticipant
	}
	return Room{
		ID:           id,
		Participants: [2]UserID{userA, userB},
		State:        StateActive,
		CreatedAt:    now,
	}, nil
}

func (r Room) Contains(userID UserID) bool {
	if !isValidID(string(userID)) {
		return false
	}
	return r.Participants[0] == userID || r.Participants[1] == userID
}

func (r Room) PeerOf(userID UserID) (UserID, bool) {
	if !isValidID(string(userID)) {
		return "", false
	}
	switch userID {
	case r.Participants[0]:
		return r.Participants[1], true
	case r.Participants[1]:
		return r.Participants[0], true
	default:
		return "", false
	}
}

func (r Room) Close(now time.Time) (Room, error) {
	if r.State != StateActive {
		return Room{}, ErrAlreadyClosed
	}
	closedAt := now
	r.State = StateClosed
	r.ClosedAt = &closedAt
	return r, nil
}

func ValidateChatMessage(raw string) (string, error) {
	normalized := strings.ReplaceAll(raw, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	var b strings.Builder
	b.Grow(len(normalized))
	for _, r := range normalized {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			continue
		}
		b.WriteRune(r)
	}
	cleaned := strings.TrimSpace(b.String())
	if cleaned == "" {
		return "", ErrEmptyMessage
	}
	if utf8.RuneCountInString(cleaned) > MaxMessageRunes {
		return "", ErrMessageTooLong
	}
	return cleaned, nil
}
