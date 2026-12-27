package safety

import (
	"errors"
	"strings"
	"time"
)

var (
	ErrInvalidUserID = errors.New("safety: invalid user id")
	ErrSelfBlock     = errors.New("safety: cannot block self")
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
