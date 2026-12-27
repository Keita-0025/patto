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

func TestNormalizeNicknameAndEligiblePair(t *testing.T) {
	if got := matching.NormalizeNickname("  \t\n "); got != matching.DefaultNickname {
		t.Fatalf("expected default nickname, got %q", got)
	}
	if got := matching.NormalizeNickname("  パット\x00太郎  "); got != "パット太郎" {
		t.Fatalf("unexpected cleaned nickname: %q", got)
	}
	longName := "あいうえおかきくけこさしすせそたちつてとなにぬねのはひふへほ"
	if got := matching.NormalizeNickname(longName); len([]rune(got)) != matching.MaxNicknameRunes {
		t.Fatalf("expected truncated rune count %d, got %d (%q)", matching.MaxNicknameRunes, len([]rune(got)), got)
	}

	q := matching.NewQueue()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := q.EnqueueWithNickname("user-a", "アリス", base); err != nil {
		t.Fatalf("enqueue a: %v", err)
	}
	if err := q.EnqueueWithNickname("user-b", "ボブ", base.Add(time.Second)); err != nil {
		t.Fatalf("enqueue b: %v", err)
	}
	if err := q.EnqueueWithNickname("user-c", "", base.Add(2*time.Second)); err != nil {
		t.Fatalf("enqueue c: %v", err)
	}

	canPair := func(a, b matching.UserID) bool {
		return (a != "user-a" || b != "user-b") && (a != "user-b" || b != "user-a")
	}
	res, matched, err := q.DequeueEligiblePair("room-1", base.Add(3*time.Second), canPair)
	if err != nil {
		t.Fatalf("dequeue eligible pair: %v", err)
	}
	if !matched {
		t.Fatal("expected user-a and user-c to match")
	}
	if res.UserA != "user-a" || res.UserB != "user-c" {
		t.Fatalf("unexpected pair: %+v", res)
	}
	if res.UserANickname != "アリス" || res.UserBNickname != matching.DefaultNickname {
		t.Fatalf("unexpected nicknames: %+v", res)
	}
	if !q.Contains("user-b") || q.Len() != 1 {
		t.Fatalf("expected user-b to remain queued alone, len=%d", q.Len())
	}
}
