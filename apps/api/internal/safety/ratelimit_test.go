package safety_test

import (
	"sync"
	"testing"
	"time"

	"github.com/Keita-0025/patto/apps/api/internal/safety"
)

func TestRateLimiterExactLimitAndOneNanosecondRecovery(t *testing.T) {
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	window := 10 * time.Minute
	limiter := safety.NewRateLimiter(3, window)

	for i := range 3 {
		allowed, retryAfter := limiter.Allow("user-1", base.Add(time.Duration(i)*time.Second))
		if !allowed || retryAfter != 0 {
			t.Fatalf("attempt %d: got allowed=%v retryAfter=%v, want true/0", i+1, allowed, retryAfter)
		}
	}

	atLimitTime := base.Add(2 * time.Second)
	allowed, retryAfter := limiter.Allow("user-1", atLimitTime)
	if allowed {
		t.Fatal("4th attempt within window must be rejected")
	}
	wantRetry := window - 2*time.Second
	if retryAfter != wantRetry {
		t.Fatalf("retryAfter = %v, want %v", retryAfter, wantRetry)
	}

	beforeRecovery := base.Add(window - time.Nanosecond)
	allowed, retryAfter = limiter.Allow("user-1", beforeRecovery)
	if allowed {
		t.Fatal("attempt 1ns before window expiry must still be rejected")
	}
	if retryAfter != time.Nanosecond {
		t.Fatalf("retryAfter 1ns before expiry = %v, want 1ns", retryAfter)
	}

	exactRecovery := base.Add(window)
	allowed, retryAfter = limiter.Allow("user-1", exactRecovery)
	if !allowed || retryAfter != 0 {
		t.Fatalf("attempt at exact window expiry: got allowed=%v retryAfter=%v, want true/0", allowed, retryAfter)
	}

	allowed, retryAfter = limiter.Allow("user-1", exactRecovery)
	if allowed || retryAfter != time.Second {
		t.Fatalf("next attempt after recovery: got allowed=%v retryAfter=%v, want false/1s", allowed, retryAfter)
	}
}

func TestRateLimiterKeyIsolationAndEmptyKeyRejection(t *testing.T) {
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	limiter := safety.NewRateLimiter(1, time.Minute)

	for _, badKey := range []string{"", "   ", "\t\n", " user-a", "user-a "} {
		if allowed, retryAfter := limiter.Allow(badKey, base); allowed || retryAfter != 0 {
			t.Fatalf("invalid key %q: got allowed=%v retryAfter=%v, want false/0", badKey, allowed, retryAfter)
		}
	}
	if limiter.Len() != 0 {
		t.Fatalf("invalid keys must not allocate entries, got len=%d", limiter.Len())
	}

	if allowed, _ := limiter.Allow("user-a", base); !allowed {
		t.Fatal("user-a first attempt should succeed")
	}
	if allowed, _ := limiter.Allow("user-a", base); allowed {
		t.Fatal("user-a second attempt should fail")
	}
	if allowed, _ := limiter.Allow("user-b", base); !allowed {
		t.Fatal("user-b must be independent from user-a")
	}
}

func TestRateLimiterInvalidConfigFailsClosed(t *testing.T) {
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		name    string
		limiter *safety.RateLimiter
	}{
		{"nil receiver", nil},
		{"zero value", &safety.RateLimiter{}},
		{"zero limit", safety.NewRateLimiter(0, time.Minute)},
		{"negative limit", safety.NewRateLimiter(-5, time.Minute)},
		{"zero window", safety.NewRateLimiter(5, 0)},
		{"negative window", safety.NewRateLimiter(5, -time.Second)},
		{"zero maxKeys", safety.NewRateLimiterWithMaxKeys(5, time.Minute, 0)},
		{"negative maxKeys", safety.NewRateLimiterWithMaxKeys(5, time.Minute, -1)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if allowed, retryAfter := tc.limiter.CanAllow("user-1", base); allowed || retryAfter != 0 {
				t.Fatalf("CanAllow: got allowed=%v retryAfter=%v, want false/0", allowed, retryAfter)
			}
			if allowed, retryAfter := tc.limiter.Allow("user-1", base); allowed || retryAfter != 0 {
				t.Fatalf("Allow: got allowed=%v retryAfter=%v, want false/0", allowed, retryAfter)
			}
			if removed := tc.limiter.Prune(base); removed != 0 {
				t.Fatalf("Prune: got %d, want 0", removed)
			}
			if size := tc.limiter.Len(); size != 0 {
				t.Fatalf("Len: got %d, want 0", size)
			}
		})
	}
}

func TestRateLimiterMaxKeysCleanupAndFailClosedSaturation(t *testing.T) {
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	window := 5 * time.Minute
	limiter := safety.NewRateLimiterWithMaxKeys(2, window, 2)

	if allowed, _ := limiter.Allow("k1", base); !allowed {
		t.Fatal("k1 should be allowed")
	}
	if allowed, _ := limiter.Allow("k1", base.Add(2*time.Minute)); !allowed {
		t.Fatal("k1 second timestamp should be allowed")
	}
	if allowed, _ := limiter.Allow("k2", base.Add(time.Minute)); !allowed {
		t.Fatal("k2 should be allowed")
	}
	if limiter.Len() != 2 {
		t.Fatalf("expected 2 tracked keys, got %d", limiter.Len())
	}

	allowed, retryAfter := limiter.Allow("k3", base.Add(2*time.Minute))
	if allowed {
		t.Fatal("k3 must be rejected when maxKeys active entries are saturated")
	}
	// k1's latest entry expires at base+7m (5m remaining), while k2's latest expires at base+6m (4m remaining).
	if retryAfter != 4*time.Minute {
		t.Fatalf("retryAfter when saturated = %v, want %v", retryAfter, 4*time.Minute)
	}
	if limiter.Len() != 2 {
		t.Fatalf("saturated rejection must preserve bounded map size 2, got %d", limiter.Len())
	}

	if allowed, _ := limiter.Allow("k3", base.Add(window+time.Minute)); !allowed {
		t.Fatal("k3 should succeed once k2 expires and frees a slot")
	}
	if limiter.Len() != 2 {
		t.Fatalf("expected k1 (active) + k3 (new) = 2 tracked keys, got %d", limiter.Len())
	}

	removed := limiter.Prune(base.Add(2 * window))
	if removed != 1 || limiter.Len() != 1 {
		t.Fatalf("expected Prune at base+10m to remove k1 leaving k3, got removed=%d len=%d", removed, limiter.Len())
	}
	removed = limiter.Prune(base.Add(2*window + time.Minute))
	if removed != 1 || limiter.Len() != 0 {
		t.Fatalf("expected Prune at base+11m to remove k3 leaving 0, got removed=%d len=%d", removed, limiter.Len())
	}
}

func TestRateLimiterAllowNBoundaries(t *testing.T) {
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	window := 10 * time.Minute
	limiter := safety.NewRateLimiter(3, window)

	if allowed, retryAfter := limiter.AllowN("room-1", 0, base); allowed || retryAfter != 0 {
		t.Fatalf("AllowN(0): got allowed=%v retryAfter=%v, want false/0", allowed, retryAfter)
	}
	if allowed, retryAfter := limiter.AllowN("room-1", -1, base); allowed || retryAfter != 0 {
		t.Fatalf("AllowN(-1): got allowed=%v retryAfter=%v, want false/0", allowed, retryAfter)
	}
	if allowed, retryAfter := limiter.AllowN("room-1", 4, base); allowed || retryAfter != 0 {
		t.Fatalf("AllowN(>limit): got allowed=%v retryAfter=%v, want false/0", allowed, retryAfter)
	}

	if allowed, _ := limiter.Allow("room-1", base); !allowed {
		t.Fatal("first allow should succeed")
	}
	if allowed, _ := limiter.Allow("room-1", base.Add(time.Minute)); !allowed {
		t.Fatal("second allow should succeed")
	}

	allowed, retryAfter := limiter.CanAllowN("room-1", 2, base.Add(2*time.Minute))
	if allowed || retryAfter != 8*time.Minute {
		t.Fatalf("CanAllowN(2) when 2/3 used: got allowed=%v retryAfter=%v, want false/8m", allowed, retryAfter)
	}
	if ok, _ := limiter.AllowN("room-1", 2, base.Add(window)); !ok {
		t.Fatal("AllowN(2) after first entry expires must succeed")
	}
}

func TestRateLimiterCanAllowDoesNotConsumeQuota(t *testing.T) {
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	limiter := safety.NewRateLimiter(1, time.Minute)

	for range 3 {
		if allowed, retryAfter := limiter.CanAllow("user-1", base); !allowed || retryAfter != 0 {
			t.Fatalf("CanAllow should stay allowed without consuming: allowed=%v retryAfter=%v", allowed, retryAfter)
		}
	}
	if limiter.Len() != 0 {
		t.Fatalf("CanAllow must not allocate entries, got len=%d", limiter.Len())
	}
	if allowed, _ := limiter.Allow("user-1", base); !allowed {
		t.Fatal("first Allow after CanAllow must succeed")
	}
	if allowed, retryAfter := limiter.CanAllow("user-1", base); allowed || retryAfter != time.Minute {
		t.Fatalf("CanAllow at limit: got allowed=%v retryAfter=%v, want false/1m", allowed, retryAfter)
	}
}

func TestRateLimiterOutOfOrderTimestampsAndConcurrency(t *testing.T) {
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	window := time.Minute
	limiter := safety.NewRateLimiter(2, window)

	if allowed, _ := limiter.Allow("k", base.Add(10*time.Second)); !allowed {
		t.Fatal("first allow should succeed")
	}
	if allowed, _ := limiter.Allow("k", base); !allowed {
		t.Fatal("out-of-order earlier timestamp should succeed within limit")
	}
	allowed, retryAfter := limiter.Allow("k", base.Add(20*time.Second))
	if allowed || retryAfter != 40*time.Second {
		t.Fatalf("earliest entry expires at base+1m: got allowed=%v retryAfter=%v, want false/40s", allowed, retryAfter)
	}

	concurrent := safety.NewRateLimiter(5, time.Minute)
	var wg sync.WaitGroup
	results := make(chan bool, 20)
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, _ := concurrent.Allow("shared", base)
			results <- ok
		}()
	}
	wg.Wait()
	close(results)

	allowedCount := 0
	for ok := range results {
		if ok {
			allowedCount++
		}
	}
	if allowedCount != 5 {
		t.Fatalf("expected exactly 5 concurrent allows, got %d", allowedCount)
	}
}
