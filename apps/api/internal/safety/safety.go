package safety

import (
	"errors"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const MaxReportReasonRunes = 300

var (
	ErrInvalidUserID       = errors.New("safety: invalid user id")
	ErrSelfBlock           = errors.New("safety: cannot block self")
	ErrSelfReport          = errors.New("safety: cannot report self")
	ErrEmptyReportReason   = errors.New("safety: empty report reason")
	ErrReportReasonTooLong = errors.New("safety: report reason too long")
)

type UserID string

type BlockRecord struct {
	BlockerID UserID
	BlockedID UserID
	CreatedAt time.Time
}

type BanRecord struct {
	UserID    UserID
	Reason    string
	ExpiresAt *time.Time
	CreatedAt time.Time
}

type ReportRecord struct {
	ReporterID UserID
	TargetID   UserID
	RoomID     string
	Reason     string
	CreatedAt  time.Time
}

func isValidID(raw string) bool {
	return raw != "" && strings.TrimSpace(raw) == raw
}

func NewBlock(blockerID, blockedID UserID, now time.Time) (BlockRecord, error) {
	if !isValidID(string(blockerID)) || !isValidID(string(blockedID)) {
		return BlockRecord{}, ErrInvalidUserID
	}
	if blockerID == blockedID {
		return BlockRecord{}, ErrSelfBlock
	}
	return BlockRecord{
		BlockerID: blockerID,
		BlockedID: blockedID,
		CreatedAt: now,
	}, nil
}

func NewReport(reporterID, targetID UserID, roomID, reason string, now time.Time) (ReportRecord, error) {
	if !isValidID(string(reporterID)) || !isValidID(string(targetID)) || !isValidID(roomID) {
		return ReportRecord{}, ErrInvalidUserID
	}
	if reporterID == targetID {
		return ReportRecord{}, ErrSelfReport
	}
	var b strings.Builder
	b.Grow(len(reason))
	for _, r := range reason {
		if unicode.IsControl(r) && r != '\n' {
			continue
		}
		b.WriteRune(r)
	}
	cleaned := strings.TrimSpace(b.String())
	if cleaned == "" {
		return ReportRecord{}, ErrEmptyReportReason
	}
	if utf8.RuneCountInString(cleaned) > MaxReportReasonRunes {
		return ReportRecord{}, ErrReportReasonTooLong
	}
	return ReportRecord{
		ReporterID: reporterID,
		TargetID:   targetID,
		RoomID:     roomID,
		Reason:     cleaned,
		CreatedAt:  now,
	}, nil
}

func IsBlockedBetween(blocks []BlockRecord, userA, userB UserID) bool {
	for _, b := range blocks {
		if (b.BlockerID == userA && b.BlockedID == userB) ||
			(b.BlockerID == userB && b.BlockedID == userA) {
			return true
		}
	}
	return false
}

func IsBanned(bans []BanRecord, userID UserID, now time.Time) bool {
	for _, b := range bans {
		if b.UserID != userID {
			continue
		}
		if b.ExpiresAt == nil || now.Before(*b.ExpiresAt) {
			return true
		}
	}
	return false
}

func CanInteract(blocks []BlockRecord, bans []BanRecord, userA, userB UserID, now time.Time) bool {
	if !isValidID(string(userA)) || !isValidID(string(userB)) {
		return false
	}
	if userA == userB {
		return false
	}
	if IsBanned(bans, userA, now) || IsBanned(bans, userB, now) {
		return false
	}
	return !IsBlockedBetween(blocks, userA, userB)
}
