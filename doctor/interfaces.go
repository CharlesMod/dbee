package doctor

import (
	"context"
	"sync"
	"time"
)

// Patient represents any target system the doctor can inspect and treat:
// a local host, an SSH remote machine, a container, or an external host adapter.
type Patient interface {
	ID() string
	Platform() string
	Looks() []ActSpec
	Cures() []ActSpec
	CheckHealth(ctx context.Context, sig Signal) (Health, error)
	RunLook(ctx context.Context, call ActCall) (ActResult, error)
	RunCure(ctx context.Context, call ActCall) (ActResult, error)
}

// Probe performs an explicit one-shot check and returns zero or more fault Signals.
type Probe interface {
	Name() string
	Check(ctx context.Context) ([]Signal, error)
}

// Watcher streams edge-triggered fault Signals into out until ctx is cancelled
// or an unrecoverable stream error occurs.
type Watcher interface {
	Name() string
	Watch(ctx context.Context, out chan<- Signal) error
}

// Mind is an abstract reasoning backend. Implementations map context-overflow
// errors directly to ErrTooLong so the loop can compact and retry immediately.
type Mind interface {
	Name() string
	Ask(ctx context.Context, p Prompt) (Step, error)
}

// Gate evaluates a code-built Declaration before an act runs.
// A Gate may raise the effective tier or refuse the act, never lower the tier.
type Gate interface {
	Check(ctx context.Context, decl Declaration) Decision
}

// Casebook stores troubleshooting cases and recalls prior remedies tried on a
// given (target, faultKey) pair.
type Casebook interface {
	Save(c Case) error
	Prior(target, faultKey string, limit int) ([]PriorAttempt, error)
	Recent(limit int) ([]Case, error)
}

// Fold coalesces storming signals for the same (target, faultKey) while a case
// is active. Signals raised before the previous case on that subject ended are
// dropped; signals raised after it ended reopen treatment cleanly.
type Fold struct {
	mu     sync.Mutex
	active map[string]bool
	ended  map[string]time.Time
}

// NewFold creates a signal folder keyed on case lifecycle events.
func NewFold() *Fold {
	return &Fold{
		active: make(map[string]bool),
		ended:  make(map[string]time.Time),
	}
}

func foldKey(sig Signal) string {
	return sig.Target + "\x00" + sig.FaultKey
}

// Admit reports whether sig should open a new case and marks its subject active.
func (f *Fold) Admit(sig Signal) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.active == nil {
		f.active = make(map[string]bool)
		f.ended = make(map[string]time.Time)
	}
	k := foldKey(sig)
	if f.active[k] {
		return false
	}
	if lastEnd, ok := f.ended[k]; ok && !sig.At.IsZero() && !sig.At.After(lastEnd) {
		return false
	}
	f.active[k] = true
	return true
}

// Done marks treatment on sig's subject finished at endedAt so future recurrences
// after endedAt can open a fresh case.
func (f *Fold) Done(sig Signal, endedAt time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.active == nil {
		return
	}
	k := foldKey(sig)
	delete(f.active, k)
	if endedAt.IsZero() {
		endedAt = time.Now().UTC()
	}
	f.ended[k] = endedAt
}
