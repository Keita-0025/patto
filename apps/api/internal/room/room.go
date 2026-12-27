package room

import (
	"errors"
	"strings"
	"time"
)

var (
	ErrInvalidID       = errors.New("room: invalid id")
	ErrSameParticipant = errors.New("room: participants must be distinct")
	ErrAlreadyClosed   = errors.New("room: already closed")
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
