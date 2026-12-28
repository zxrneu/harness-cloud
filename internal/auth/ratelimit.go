package auth

import (
	"sync"
	"time"
)

// RateLimiter is a lightweight, zero-dependency in-memory sliding-window rate limiter
// with bounded key cardinality to prevent memory exhaustion under spoofed/distributed traffic.
type RateLimiter struct {
	mu      sync.Mutex
	limit   int
	window  time.Duration
	maxKeys int
	entries map[string][]time.Time
}

// NewRateLimiter creates a sliding-window limiter allowing at most limit events per window per key.
func NewRateLimiter(limit int, window time.Duration, maxKeys int) *RateLimiter {
	if limit <= 0 {
		limit = 10
	}
	if window <= 0 {
		window = time.Minute
	}
	if maxKeys <= 0 {
		maxKeys = 4096
	}
	return &RateLimiter{
		limit:   limit,
		window:  window,
		maxKeys: maxKeys,
		entries: make(map[string][]time.Time),
	}
}

// Allow records an attempt for key if under the limit, returning (true, 0).
// Otherwise returns (false, retryAfter) where retryAfter is the duration until the oldest
// recorded hit in the current window expires.
func (l *RateLimiter) Allow(key string) (bool, time.Duration) {
	if l == nil || key == "" {
		return true, 0
	}
	now := time.Now()
	cutoff := now.Add(-l.window)

	l.mu.Lock()
	defer l.mu.Unlock()

	hits := l.entries[key]
	kept := hits[:0]
	for _, ts := range hits {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	if len(kept) >= l.limit {
		l.entries[key] = kept
		retryAfter := l.window - now.Sub(kept[0])
		if retryAfter < time.Second {
			retryAfter = time.Second
		}
		return false, retryAfter
	}

	if _, exists := l.entries[key]; !exists && len(l.entries) >= l.maxKeys {
		// Sweep expired keys first; if still full, drop oldest key to bound memory.
		var oldestKey string
		var oldestTime time.Time
		for k, v := range l.entries {
			alive := v[:0]
			for _, ts := range v {
				if ts.After(cutoff) {
					alive = append(alive, ts)
				}
			}
			if len(alive) == 0 {
				delete(l.entries, k)
				continue
			}
			l.entries[k] = alive
			last := alive[len(alive)-1]
			if oldestKey == "" || last.Before(oldestTime) {
				oldestKey = k
				oldestTime = last
			}
		}
		if len(l.entries) >= l.maxKeys && oldestKey != "" {
			delete(l.entries, oldestKey)
		}
	}

	l.entries[key] = append(kept, now)
	return true, 0
}
