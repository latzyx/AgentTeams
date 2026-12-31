package im

import (
	"sync"
	"time"
)

// deduper is a bounded replay cache: key -> expiry. Entries are evicted on
// insertion when capacity is reached, and expired entries are treated as
// absent. All methods are safe for concurrent use.
type deduper struct {
	mu       sync.Mutex
	capacity int
	ttl      time.Duration
	entries  map[string]time.Time
	order    []string
}

func newDeduper(capacity int, ttl time.Duration) *deduper {
	if capacity <= 0 {
		capacity = 8192
	}
	if ttl <= 0 {
		ttl = time.Hour
	}
	return &deduper{capacity: capacity, ttl: ttl, entries: map[string]time.Time{}}
}

func (d *deduper) seen(key string, now time.Time) bool {
	if key == "" {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	exp, ok := d.entries[key]
	if !ok {
		return false
	}
	if !now.Before(exp) {
		delete(d.entries, key)
		return false
	}
	return true
}

func (d *deduper) add(key string, now time.Time) {
	if key == "" {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, exists := d.entries[key]; exists {
		d.entries[key] = now.Add(d.ttl)
		return
	}
	for len(d.entries) >= d.capacity && len(d.order) > 0 {
		oldest := d.order[0]
		d.order = d.order[1:]
		delete(d.entries, oldest)
	}
	d.entries[key] = now.Add(d.ttl)
	d.order = append(d.order, key)
}

// forget removes a key (used when delivery fails so a platform retry is
// processed again).
func (d *deduper) forget(key string) {
	if key == "" {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.entries, key)
}

// rateLimiter is a fixed-window per-key limiter. A limit <= 0 disables
// limiting for that key.
type rateLimiter struct {
	mu      sync.Mutex
	window  time.Duration
	buckets map[string]*rateBucket
}

type rateBucket struct {
	start time.Time
	count int
}

func newRateLimiter(window time.Duration) *rateLimiter {
	if window <= 0 {
		window = time.Minute
	}
	return &rateLimiter{window: window, buckets: map[string]*rateBucket{}}
}

func (l *rateLimiter) allow(key string, limit int, now time.Time) bool {
	if limit <= 0 {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	b := l.buckets[key]
	if b == nil || now.Sub(b.start) >= l.window {
		l.buckets[key] = &rateBucket{start: now, count: 1}
		return true
	}
	if b.count >= limit {
		return false
	}
	b.count++
	return true
}
