package matching_test

import (
	"errors"
	"testing"
	"time"

	"github.com/Keita-0025/patto/apps/api/internal/matching"
)

func TestQueueEnqueueAndDequeuePair(t *testing.T) {
	q := matching.NewQueue()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	if err := q.Enqueue("user-1", base); err != nil {
		t.Fatalf("enqueue user-1: %v", err)
	}
	if _, matched, err := q.DequeuePair("room-1", base.Add(time.Second)); err != nil || matched {
		t.Fatalf("expected no match with single user, got matched=%v err=%v", matched, err)
	}

	if err := q.Enqueue("user-2", base.Add(time.Second)); err != nil {
		t.Fatalf("enqueue user-2: %v", err)
	}
	if err := q.Enqueue("user-3", base.Add(2*time.Second)); err != nil {
		t.Fatalf("enqueue user-3: %v", err)
	}

	matchedAt := base.Add(3 * time.Second)
	res, matched, err := q.DequeuePair("room-1", matchedAt)
	if err != nil {
		t.Fatalf("dequeue pair: %v", err)
	}
	if !matched {
		t.Fatal("expected pair match")
	}
	if res.RoomID != "room-1" || res.UserA != "user-1" || res.UserB != "user-2" || !res.MatchedAt.Equal(matchedAt) {
		t.Fatalf("unexpected match result: %+v", res)
	}
	if q.Len() != 1 {
		t.Fatalf("expected remaining len 1, got %d", q.Len())
	}
}

func TestQueueValidationAndDuplicate(t *testing.T) {
	q := matching.NewQueue()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	if err := q.Enqueue("  ", now); !errors.Is(err, matching.ErrEmptyUserID) {
		t.Fatalf("expected ErrEmptyUserID, got %v", err)
	}
	if err := q.Enqueue(" user-1 ", now); !errors.Is(err, matching.ErrEmptyUserID) {
		t.Fatalf("expected ErrEmptyUserID for padded user id, got %v", err)
	}
	if err := q.Enqueue("user-1", now); err != nil {
		t.Fatalf("enqueue user-1: %v", err)
	}
	if err := q.Enqueue("user-1", now.Add(time.Second)); !errors.Is(err, matching.ErrAlreadyQueued) {
		t.Fatalf("expected ErrAlreadyQueued, got %v", err)
	}
	if _, _, err := q.DequeuePair("", now); !errors.Is(err, matching.ErrEmptyRoomID) {
		t.Fatalf("expected ErrEmptyRoomID, got %v", err)
	}
	if _, _, err := q.DequeuePair(" room-1", now); !errors.Is(err, matching.ErrEmptyRoomID) {
		t.Fatalf("expected ErrEmptyRoomID for padded room id, got %v", err)
	}
	if !q.Remove("user-1") {
		t.Fatal("expected remove user-1 to succeed")
	}
	if q.Remove("user-1") {
		t.Fatal("expected second remove to return false")
	}
}
