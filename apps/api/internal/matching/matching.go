package matching

import (
	"errors"
	"slices"
	"strings"
	"time"
)

var (
	ErrEmptyUserID   = errors.New("matching: invalid user id")
	ErrEmptyRoomID   = errors.New("matching: invalid room id")
	ErrAlreadyQueued = errors.New("matching: user already queued")
)

type UserID string

type RoomID string

type QueueEntry struct {
	UserID     UserID
	EnqueuedAt time.Time
}

type MatchResult struct {
	RoomID    RoomID
	UserA     UserID
	UserB     UserID
	MatchedAt time.Time
}

type Queue struct {
	entries []QueueEntry
}

func NewQueue() *Queue {
	return &Queue{}
}

func isValidID(raw string) bool {
	return raw != "" && strings.TrimSpace(raw) == raw
}

func (q *Queue) Enqueue(userID UserID, now time.Time) error {
	if !isValidID(string(userID)) {
		return ErrEmptyUserID
	}
	for _, entry := range q.entries {
		if entry.UserID == userID {
			return ErrAlreadyQueued
		}
	}
	q.entries = append(q.entries, QueueEntry{
		UserID:     userID,
		EnqueuedAt: now,
	})
	return nil
}

func (q *Queue) Remove(userID UserID) bool {
	for i, entry := range q.entries {
		if entry.UserID == userID {
			q.entries = slices.Delete(q.entries, i, i+1)
			return true
		}
	}
	return false
}

func (q *Queue) DequeuePair(roomID RoomID, now time.Time) (MatchResult, bool, error) {
	if !isValidID(string(roomID)) {
		return MatchResult{}, false, ErrEmptyRoomID
	}
	if len(q.entries) < 2 {
		return MatchResult{}, false, nil
	}
	first := q.entries[0]
	second := q.entries[1]
	q.entries = slices.Delete(q.entries, 0, 2)

	return MatchResult{
		RoomID:    roomID,
		UserA:     first.UserID,
		UserB:     second.UserID,
		MatchedAt: now,
	}, true, nil
}

func (q *Queue) Len() int {
	return len(q.entries)
}
