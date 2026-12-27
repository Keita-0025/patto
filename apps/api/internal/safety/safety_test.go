package safety_test

import (
	"errors"
	"testing"
	"time"

	"github.com/Keita-0025/patto/apps/api/internal/safety"
)

func TestBlockValidationAndDirection(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	if _, err := safety.NewBlock("", "user-b", now); !errors.Is(err, safety.ErrInvalidUserID) {
		t.Fatalf("expected ErrInvalidUserID, got %v", err)
	}
	if _, err := safety.NewBlock(" user-a ", "user-b", now); !errors.Is(err, safety.ErrInvalidUserID) {
		t.Fatalf("expected ErrInvalidUserID for padded id, got %v", err)
	}
	if _, err := safety.NewBlock("user-a", "user-a", now); !errors.Is(err, safety.ErrSelfBlock) {
		t.Fatalf("expected ErrSelfBlock, got %v", err)
	}

	rec, err := safety.NewBlock("user-a", "user-b", now)
	if err != nil {
		t.Fatalf("new block: %v", err)
	}
	blocks := []safety.BlockRecord{rec}

	if !safety.IsBlockedBetween(blocks, "user-a", "user-b") {
		t.Fatal("expected A->B to be blocked")
	}
	if !safety.IsBlockedBetween(blocks, "user-b", "user-a") {
		t.Fatal("expected B->A to be blocked symmetrically")
	}
	if safety.IsBlockedBetween(blocks, "user-a", "user-c") {
		t.Fatal("expected unrelated users not to be blocked")
	}
}

func TestBanExpiryAndCanInteract(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	expires := base.Add(time.Hour)

	bans := []safety.BanRecord{
		{UserID: "perm-user", Reason: "abuse", ExpiresAt: nil, CreatedAt: base},
		{UserID: "temp-user", Reason: "spam", ExpiresAt: &expires, CreatedAt: base},
	}

	if !safety.IsBanned(bans, "perm-user", base.Add(24*time.Hour)) {
		t.Fatal("expected permanent ban to remain active")
	}
	if !safety.IsBanned(bans, "temp-user", expires.Add(-time.Second)) {
		t.Fatal("expected temporary ban to be active before expiry")
	}
	if safety.IsBanned(bans, "temp-user", expires) {
		t.Fatal("expected temporary ban to expire at exact ExpiresAt boundary")
	}

	block, err := safety.NewBlock("user-a", "user-b", base)
	if err != nil {
		t.Fatalf("new block: %v", err)
	}
	blocks := []safety.BlockRecord{block}

	if safety.CanInteract(blocks, bans, "user-a", "user-b", base) {
		t.Fatal("blocked pair must not interact")
	}
	if safety.CanInteract(blocks, bans, "temp-user", "user-c", base) {
		t.Fatal("banned userA must not interact")
	}
	if safety.CanInteract(blocks, bans, "user-c", "temp-user", base) {
		t.Fatal("banned userB must not interact")
	}
	if safety.CanInteract(blocks, bans, " user-c", "user-d", base) {
		t.Fatal("padded user id must not interact")
	}
	if !safety.CanInteract(blocks, bans, "temp-user", "user-c", expires) {
		t.Fatal("unbanned user should interact after expiry")
	}
	if safety.CanInteract(blocks, bans, "user-c", "user-c", base) {
		t.Fatal("same user must not interact with self")
	}
}

func TestNewReport(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	if _, err := safety.NewReport("user-a", "user-a", "room-1", "spam", now); !errors.Is(err, safety.ErrSelfReport) {
		t.Fatalf("expected ErrSelfReport, got %v", err)
	}
	if _, err := safety.NewReport("user-a", "user-b", "room-1", "   ", now); !errors.Is(err, safety.ErrEmptyReportReason) {
		t.Fatalf("expected ErrEmptyReportReason, got %v", err)
	}
	tooLong := ""
	for range safety.MaxReportReasonRunes + 1 {
		tooLong += "あ"
	}
	if _, err := safety.NewReport("user-a", "user-b", "room-1", tooLong, now); !errors.Is(err, safety.ErrReportReasonTooLong) {
		t.Fatalf("expected ErrReportReasonTooLong, got %v", err)
	}

	rec, err := safety.NewReport("user-a", "user-b", "room-1", " 迷惑行為\x00 ", now)
	if err != nil {
		t.Fatalf("new report: %v", err)
	}
	if rec.Reason != "迷惑行為" || rec.RoomID != "room-1" {
		t.Fatalf("unexpected report record: %+v", rec)
	}
}
