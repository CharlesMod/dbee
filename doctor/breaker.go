package doctor

import (
	"fmt"
	"sync"
	"time"
)

// Breaker enforces a deterministic autonomous cure budget per (target, faultKey)
// over a rolling window so the doctor cannot mask a recurring leak in an
// infinite restart loop.
type Breaker struct {
	MaxHeals int
	Window   time.Duration
	Now      func() time.Time

	mu      sync.Mutex
	history map[string][]time.Time
}

// NewBreaker creates a Breaker with sane defaults (3 autonomous heals per 30m).
func NewBreaker(maxHeals int, window time.Duration) *Breaker {
	if maxHeals <= 0 {
		maxHeals = 3
	}
	if window <= 0 {
		window = 30 * time.Minute
	}
	return &Breaker{
		MaxHeals: maxHeals,
		Window:   window,
		Now:      time.Now,
		history:  make(map[string][]time.Time),
	}
}

func breakerKey(target, faultKey string) string {
	return target + "\x00" + faultKey
}

func (b *Breaker) now() time.Time {
	if b.Now != nil {
		return b.Now()
	}
	return time.Now()
}

func (b *Breaker) maxHeals() int {
	if b.MaxHeals <= 0 {
		return 3
	}
	return b.MaxHeals
}

func (b *Breaker) window() time.Duration {
	if b.Window <= 0 {
		return 30 * time.Minute
	}
	return b.Window
}

// pruneLocked drops entries outside the rolling window. Caller holds b.mu.
func (b *Breaker) pruneLocked(key string, now time.Time) []time.Time {
	if b.history == nil {
		b.history = make(map[string][]time.Time)
	}
	cutoff := now.Add(-b.window())
	entries := b.history[key]
	kept := entries[:0]
	for _, ts := range entries {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	if len(kept) == 0 {
		delete(b.history, key)
		return nil
	}
	b.history[key] = kept
	return kept
}

// Allow reports whether another autonomous cure may run for (target, faultKey).
// When tripped, it returns an actionable Refusal explaining when the window
// clears or how an operator lifts the hold.
func (b *Breaker) Allow(target, faultKey string) (bool, *Refusal) {
	b.mu.Lock()
	defer b.mu.Unlock()

	now := b.now()
	key := breakerKey(target, faultKey)
	kept := b.pruneLocked(key, now)
	limit := b.maxHeals()
	if len(kept) < limit {
		return true, nil
	}
	oldest := kept[0]
	wait := oldest.Add(b.window()).Sub(now).Round(time.Second)
	if wait < 0 {
		wait = 0
	}
	return false, &Refusal{
		Rule: "circuit_breaker",
		Why: fmt.Sprintf(
			"autonomous cure budget exhausted for (%s, %s): %d/%d heals used in the last %s",
			target, faultKey, len(kept), limit, b.window(),
		),
		Lifts: fmt.Sprintf(
			"investigate the recurring root cause manually, reset the breaker, or wait %s for the oldest heal to age out",
			wait,
		),
	}
}

// Record logs one executed autonomous cure for (target, faultKey).
func (b *Breaker) Record(target, faultKey string) {
	b.mu.Lock()
	defer b.mu.Unlock()

	now := b.now()
	key := breakerKey(target, faultKey)
	kept := b.pruneLocked(key, now)
	b.history[key] = append(kept, now)
}

// Remaining returns how many autonomous heals remain for (target, faultKey) in
// the current rolling window.
func (b *Breaker) Remaining(target, faultKey string) int {
	b.mu.Lock()
	defer b.mu.Unlock()

	now := b.now()
	kept := b.pruneLocked(breakerKey(target, faultKey), now)
	rem := b.maxHeals() - len(kept)
	if rem < 0 {
		return 0
	}
	return rem
}

// Reset clears the breaker history for (target, faultKey).
func (b *Breaker) Reset(target, faultKey string) {
	b.mu.Lock()
	defer b.mu.Unlock()

	delete(b.history, breakerKey(target, faultKey))
}
