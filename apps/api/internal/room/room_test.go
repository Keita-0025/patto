package room_test

import (
	"errors"
	"testing"
	"time"

	"github.com/Keita-0025/patto/apps/api/internal/room"
)

func TestRoomLifecycle(t *testing.T) {
	createdAt := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	r, err := room.New("room-1", "user-a", "user-b", createdAt)
	if err != nil {
		t.Fatalf("new room: %v", err)
	}
	if r.State != room.StateActive {
		t.Fatalf("expected active state, got %s", r.State)
	}
	if !r.Contains("user-a") || !r.Contains("user-b") || r.Contains("user-c") || r.Contains("") {
		t.Fatal("unexpected Contains result")
	}

	peerA, ok := r.PeerOf("user-a")
	if !ok || peerA != "user-b" {
		t.Fatalf("expected peer user-b, got %q (%v)", peerA, ok)
	}
	peerB, ok := r.PeerOf("user-b")
	if !ok || peerB != "user-a" {
		t.Fatalf("expected peer user-a, got %q (%v)", peerB, ok)
	}
	if _, ok := r.PeerOf("user-c"); ok {
		t.Fatal("expected non-member peer lookup to fail")
	}

	closedAt := createdAt.Add(time.Minute)
	closed, err := r.Close(closedAt)
	if err != nil {
		t.Fatalf("close room: %v", err)
	}
	if closed.State != room.StateClosed || closed.ClosedAt == nil || !closed.ClosedAt.Equal(closedAt) {
		t.Fatalf("unexpected closed room: %+v", closed)
	}
	if _, err := closed.Close(closedAt.Add(time.Second)); !errors.Is(err, room.ErrAlreadyClosed) {
		t.Fatalf("expected ErrAlreadyClosed, got %v", err)
	}
}

func TestRoomValidationAndZeroValue(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	if _, err := room.New("", "user-a", "user-b", now); !errors.Is(err, room.ErrInvalidID) {
		t.Fatalf("expected ErrInvalidID for empty room id, got %v", err)
	}
	if _, err := room.New(" room-1 ", "user-a", "user-b", now); !errors.Is(err, room.ErrInvalidID) {
		t.Fatalf("expected ErrInvalidID for padded room id, got %v", err)
	}
	if _, err := room.New("room-1", "user-a", " user-b", now); !errors.Is(err, room.ErrInvalidID) {
		t.Fatalf("expected ErrInvalidID for padded user id, got %v", err)
	}
	if _, err := room.New("room-1", "user-a", "user-a", now); !errors.Is(err, room.ErrSameParticipant) {
		t.Fatalf("expected ErrSameParticipant, got %v", err)
	}

	var zero room.Room
	if zero.Contains("") {
		t.Fatal("zero Room must not contain empty user")
	}
	if _, ok := zero.PeerOf(""); ok {
		t.Fatal("zero Room must not return peer for empty user")
	}
	if _, err := zero.Close(now); !errors.Is(err, room.ErrAlreadyClosed) {
		t.Fatalf("expected ErrAlreadyClosed for zero Room, got %v", err)
	}
}
