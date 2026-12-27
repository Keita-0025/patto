package matching

import (
	"errors"
	"slices"
	"strings"
	"time"
	"unicode"
)

const (
	DefaultNickname  = "名無しのパット"
	MaxNicknameRunes = 24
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
	Nickname   string
	EnqueuedAt time.Time
}

type MatchResult struct {
	RoomID        RoomID
	UserA         UserID
	UserB         UserID
	UserANickname string
	UserBNickname string
	MatchedAt     time.Time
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

func NormalizeNickname(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	for _, r := range raw {
		if unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
	}
	cleaned := strings.TrimSpace(b.String())
	if cleaned == "" {
		return DefaultNickname
	}
	runes := []rune(cleaned)
	if len(runes) > MaxNicknameRunes {
		return strings.TrimSpace(string(runes[:MaxNicknameRunes]))
	}
	return cleaned
}

func (q *Queue) Enqueue(userID UserID, now time.Time) error {
	return q.EnqueueWithNickname(userID, "", now)
}

func (q *Queue) EnqueueWithNickname(userID UserID, nickname string, now time.Time) error {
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
		Nickname:   NormalizeNickname(nickname),
		EnqueuedAt: now,
	})
	return nil
}

func (q *Queue) Contains(userID UserID) bool {
	for _, entry := range q.entries {
		if entry.UserID == userID {
			return true
		}
	}
	return false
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
	return q.DequeueEligiblePair(roomID, now, nil)
}

func (q *Queue) DequeueEligiblePair(roomID RoomID, now time.Time, canPair func(a, b UserID) bool) (MatchResult, bool, error) {
	if !isValidID(string(roomID)) {
		return MatchResult{}, false, ErrEmptyRoomID
	}
	if len(q.entries) < 2 {
		return MatchResult{}, false, nil
	}
	for i := 0; i < len(q.entries)-1; i++ {
		for j := i + 1; j < len(q.entries); j++ {
			first := q.entries[i]
			second := q.entries[j]
			if canPair != nil && !canPair(first.UserID, second.UserID) {
				continue
			}
			q.entries = slices.Delete(q.entries, j, j+1)
			q.entries = slices.Delete(q.entries, i, i+1)
			return MatchResult{
				RoomID:        roomID,
				UserA:         first.UserID,
				UserB:         second.UserID,
				UserANickname: first.Nickname,
				UserBNickname: second.Nickname,
				MatchedAt:     now,
			}, true, nil
		}
	}
	return MatchResult{}, false, nil
}

func (q *Queue) Len() int {
	return len(q.entries)
}
