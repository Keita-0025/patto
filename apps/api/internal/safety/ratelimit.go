package safety

import (
	"sync"
	"time"
)

const DefaultMaxTrackedKeys = 4096

type RateLimiter struct {
	mu      sync.Mutex
	limit   int
	window  time.Duration
	maxKeys int
	entries map[string][]time.Time
}

func NewRateLimiter(limit int, window time.Duration) *RateLimiter {
	return NewRateLimiterWithMaxKeys(limit, window, DefaultMaxTrackedKeys)
}

func NewRateLimiterWithMaxKeys(limit int, window time.Duration, maxKeys int) *RateLimiter {
	if limit <= 0 || window <= 0 || maxKeys <= 0 {
		return &RateLimiter{}
	}
	return &RateLimiter{
		limit:   limit,
		window:  window,
		maxKeys: maxKeys,
		entries: make(map[string][]time.Time),
	}
}

func (r *RateLimiter) isConfiguredLocked() bool {
	return r != nil && r.limit > 0 && r.window > 0 && r.maxKeys > 0 && r.entries != nil
}

func (r *RateLimiter) pruneKeyLocked(key string, now time.Time) []time.Time {
	timestamps, exists := r.entries[key]
	if !exists {
		return nil
	}
	active := filterActiveTimestamps(timestamps, r.window, now)
	if len(active) == 0 {
		delete(r.entries, key)
		return nil
	}
	r.entries[key] = active
	return active
}

func filterActiveTimestamps(timestamps []time.Time, window time.Duration, now time.Time) []time.Time {
	keepFrom := 0
	for keepFrom < len(timestamps) {
		if now.Before(timestamps[keepFrom].Add(window)) {
			break
		}
		keepFrom++
	}
	if keepFrom == 0 {
		return timestamps
	}
	if keepFrom >= len(timestamps) {
		return nil
	}
	remaining := len(timestamps) - keepFrom
	compacted := make([]time.Time, remaining)
	copy(compacted, timestamps[keepFrom:])
	return compacted
}

func insertSortedTimestamp(timestamps []time.Time, now time.Time) []time.Time {
	if len(timestamps) == 0 || !now.Before(timestamps[len(timestamps)-1]) {
		return append(timestamps, now)
	}
	idx := len(timestamps)
	for idx > 0 && now.Before(timestamps[idx-1]) {
		idx--
	}
	timestamps = append(timestamps, time.Time{})
	copy(timestamps[idx+1:], timestamps[idx:])
	timestamps[idx] = now
	return timestamps
}

func (r *RateLimiter) pruneExpiredLocked(now time.Time) int {
	removed := 0
	for k := range r.entries {
		if len(r.pruneKeyLocked(k, now)) == 0 {
			removed++
		}
	}
	return removed
}

func (r *RateLimiter) earliestKeyExpiryLocked(now time.Time) time.Duration {
	var minWait time.Duration
	found := false
	for _, timestamps := range r.entries {
		if len(timestamps) == 0 {
			continue
		}
		latest := timestamps[len(timestamps)-1]
		wait := latest.Add(r.window).Sub(now)
		if wait <= 0 {
			continue
		}
		if !found || wait < minWait {
			minWait = wait
			found = true
		}
	}
	if !found {
		return r.window
	}
	return minWait
}

func (r *RateLimiter) checkLocked(key string, n int, now time.Time) (bool, time.Duration, []time.Time) {
	if !r.isConfiguredLocked() || !isValidID(key) || n <= 0 {
		return false, 0, nil
	}
	if n > r.limit {
		return false, 0, nil
	}

	active := r.pruneKeyLocked(key, now)
	if len(active) == 0 && len(r.entries) >= r.maxKeys {
		r.pruneExpiredLocked(now)
		if len(r.entries) >= r.maxKeys {
			return false, r.earliestKeyExpiryLocked(now), nil
		}
	}

	if len(active)+n > r.limit {
		needToExpire := len(active) + n - r.limit
		retryAfter := active[needToExpire-1].Add(r.window).Sub(now)
		if retryAfter < 0 {
			retryAfter = 0
		}
		return false, retryAfter, active
	}
	return true, 0, active
}

func (r *RateLimiter) CanAllow(key string, now time.Time) (bool, time.Duration) {
	return r.CanAllowN(key, 1, now)
}

func (r *RateLimiter) CanAllowN(key string, n int, now time.Time) (bool, time.Duration) {
	if r == nil {
		return false, 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	allowed, retryAfter, _ := r.checkLocked(key, n, now)
	return allowed, retryAfter
}

func (r *RateLimiter) Allow(key string, now time.Time) (bool, time.Duration) {
	return r.AllowN(key, 1, now)
}

func (r *RateLimiter) AllowN(key string, n int, now time.Time) (bool, time.Duration) {
	if r == nil {
		return false, 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	allowed, retryAfter, active := r.checkLocked(key, n, now)
	if !allowed {
		return false, retryAfter
	}
	updated := active
	for range n {
		updated = insertSortedTimestamp(updated, now)
	}
	r.entries[key] = updated
	return true, 0
}

func (r *RateLimiter) Prune(now time.Time) int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.isConfiguredLocked() {
		return 0
	}
	return r.pruneExpiredLocked(now)
}

func (r *RateLimiter) Len() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.entries)
}
