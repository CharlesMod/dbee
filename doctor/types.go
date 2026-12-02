package doctor

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Sentinel errors returned by Mind or Doctor components.
var (
	// ErrTooLong indicates the prompt exceeded the mind's context window.
	// The loop compacts older observation excerpts and retries immediately
	// instead of waiting out a timeout.
	ErrTooLong = errors.New("doctor: prompt exceeds mind context window")

	// ErrMindUnavailable indicates the reasoning backend could not be reached.
	ErrMindUnavailable = errors.New("doctor: mind unavailable")
)

// Tier classifies what authority an act requires before it may run.
// Content or model output may raise a tier, never lower one.
type Tier string

const (
	// TierFree covers strictly read-only inspection and health checks.
	TierFree Tier = "free"

	// TierReversible covers bounded, reversible cures that carry an undo hook.
	TierReversible Tier = "reversible"

	// TierConfirm covers acts that require explicit operator approval or proof.
	TierConfirm Tier = "confirm"

	// TierNever covers acts unconditionally forbidden by code.
	TierNever Tier = "never"
)

// Rank returns the monotonic severity of a tier (higher is stricter).
// Unknown tiers fail closed at TierConfirm.
func (t Tier) Rank() int {
	switch t {
	case TierFree:
		return 0
	case TierReversible:
		return 1
	case TierConfirm:
		return 2
	case TierNever:
		return 3
	default:
		return 2
	}
}

// MaxTier returns the stricter of a and b.
func MaxTier(a, b Tier) Tier {
	if a.Rank() >= b.Rank() {
		return a
	}
	return b
}

// Source records where an act argument came from so code can detect untrusted
// text steering a state-changing call.
type Source string

const (
	SourceSystem  Source = "system"  // supplied by trusted host code or operator flags
	SourceMind    Source = "mind"    // chosen by the reasoning mind
	SourceOutside Source = "outside" // copied from untrusted logs, network, or patient output
	SourceUnknown Source = "unknown" // unspecified; treated as outside (fail closed)
)

// IsUntrusted reports whether a source must be treated as untrusted outside data.
func (s Source) IsUntrusted() bool {
	return s != SourceSystem && s != SourceMind
}

// Refusal explains an actionable refusal: which rule fired, why, and what lifts it.
type Refusal struct {
	Rule  string `json:"rule"`
	Why   string `json:"why"`
	Lifts string `json:"lifts"`
}

func (r Refusal) Error() string {
	if r.Lifts == "" {
		return fmt.Sprintf("refused (%s): %s", r.Rule, r.Why)
	}
	return fmt.Sprintf("refused (%s): %s (lifts: %s)", r.Rule, r.Why, r.Lifts)
}

// Outcome is the honest terminal state of a troubleshooting case.
type Outcome string

const (
	OutcomeHealthy    Outcome = "healthy"
	OutcomeFixed      Outcome = "fixed"
	OutcomeHandedOff  Outcome = "handed_off"
	OutcomeUnresolved Outcome = "unresolved"
)

// Signal is an edge-triggered health event or symptom that wakes the doctor.
type Signal struct {
	ID       string    `json:"id,omitempty"`
	Target   string    `json:"target"`
	FaultKey string    `json:"fault_key"`
	Kind     string    `json:"kind"`
	Summary  string    `json:"summary"`
	Evidence string    `json:"evidence,omitempty"`
	At       time.Time `json:"at"`
}

// Health is an objective health reading from the patient. Exit codes and real
// checks decide whether a fault is closed, never the mind's claim alone.
type Health struct {
	Healthy   bool      `json:"healthy"`
	Summary   string    `json:"summary"`
	Details   string    `json:"details,omitempty"`
	ExitCode  int       `json:"exit_code"`
	CheckedAt time.Time `json:"checked_at"`
}

// ParamSpec describes one narrow argument accepted by an ActSpec.
type ParamSpec struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Required    bool   `json:"required,omitempty"`
}

// ActSpec declares a single narrow look or cure offered by a Patient.
type ActSpec struct {
	ID         string      `json:"id"`
	Summary    string      `json:"summary"`
	Tier       Tier        `json:"tier"`
	Reversible bool        `json:"reversible,omitempty"`
	HighTouch  bool        `json:"high_touch,omitempty"`
	Params     []ParamSpec `json:"params,omitempty"`
}

// ActCall is a concrete invocation of a declared look or cure.
type ActCall struct {
	ActID      string            `json:"act_id"`
	Args       map[string]string `json:"args,omitempty"`
	ArgSources map[string]Source `json:"arg_sources,omitempty"`
	Reason     string            `json:"reason,omitempty"`
}

// Declaration is assembled by code before every act so a Gate can decide from
// established facts rather than untrusted text.
type Declaration struct {
	CaseID        string    `json:"case_id"`
	Target        string    `json:"target"`
	FaultKey      string    `json:"fault_key"`
	Act           ActSpec   `json:"act"`
	Call          ActCall   `json:"call"`
	Touches       []string  `json:"touches,omitempty"`
	Reversible    bool      `json:"reversible"`
	HighTouch     bool      `json:"high_touch"`
	OutsideArgs   []string  `json:"outside_args,omitempty"`
	RequestedTier Tier      `json:"requested_tier"`
	At            time.Time `json:"at"`
}

// Decision is the Gate's verdict on a Declaration.
type Decision struct {
	Allowed bool     `json:"allowed"`
	Tier    Tier     `json:"tier"`
	Refusal *Refusal `json:"refusal,omitempty"`
	Notes   string   `json:"notes,omitempty"`
}

// ActResult is returned by Patient.RunLook or Patient.RunCure.
type ActResult struct {
	ExitCode    int                          `json:"exit_code"`
	Output      string                       `json:"output"`
	Truncated   bool                         `json:"truncated,omitempty"`
	Touches     []string                     `json:"touches,omitempty"`
	UndoSummary string                       `json:"undo_summary,omitempty"`
	Undo        func(ctx context.Context) error `json:"-"`
}

// Observation is one grounded read-only look captured during triage or treatment.
type Observation struct {
	ID        string            `json:"id"`
	ActID     string            `json:"act_id"`
	Args      map[string]string `json:"args,omitempty"`
	ExitCode  int               `json:"exit_code"`
	Excerpt   string            `json:"excerpt"`
	Truncated bool              `json:"truncated,omitempty"`
	At        time.Time         `json:"at"`
}

// Diagnosis is an evidence-backed hypothesis that must be recorded before any
// cure is unlocked.
type Diagnosis struct {
	Summary       string    `json:"summary"`
	EvidenceIDs   []string  `json:"evidence_ids"`
	EvidenceQuote string    `json:"evidence_quote"`
	Confidence    string    `json:"confidence,omitempty"`
	At            time.Time `json:"at"`
}

// Receipt records every attempted cure (allowed or refused), its undo status,
// and the objective health check run immediately afterward.
type Receipt struct {
	ID            string            `json:"id"`
	ActID         string            `json:"act_id"`
	Args          map[string]string `json:"args,omitempty"`
	Declaration   Declaration       `json:"declaration"`
	Decision      Decision          `json:"decision"`
	Executed      bool              `json:"executed"`
	ExitCode      int               `json:"exit_code,omitempty"`
	Output        string            `json:"output,omitempty"`
	UndoSummary   string            `json:"undo_summary,omitempty"`
	RolledBack    bool              `json:"rolled_back,omitempty"`
	RollbackErr   string            `json:"rollback_err,omitempty"`
	VerifiedAfter *Health           `json:"verified_after,omitempty"`
	At            time.Time         `json:"at"`
}

// PriorAttempt summarizes an earlier remedy tried for the same target and fault
// signature so the doctor avoids repeating failed cures.
type PriorAttempt struct {
	CaseID       string            `json:"case_id"`
	ActID        string            `json:"act_id"`
	Args         map[string]string `json:"args,omitempty"`
	Outcome      Outcome           `json:"outcome"`
	CauseRemoved bool              `json:"cause_removed"`
	Summary      string            `json:"summary,omitempty"`
	At           time.Time         `json:"at"`
}

// Handoff explains why the doctor stopped and gives a human operator the
// diagnosis and safe next steps.
type Handoff struct {
	Reason    string   `json:"reason"`
	Diagnosis string   `json:"diagnosis,omitempty"`
	NextSteps []string `json:"next_steps,omitempty"`
	BlockedBy *Refusal `json:"blocked_by,omitempty"`
}

// Case is the complete auditable record of one troubleshooting run.
type Case struct {
	ID            string        `json:"id"`
	Signal        Signal        `json:"signal"`
	InitialHealth Health        `json:"initial_health"`
	FinalHealth   Health        `json:"final_health"`
	Observations  []Observation `json:"observations,omitempty"`
	Diagnosis     *Diagnosis    `json:"diagnosis,omitempty"`
	Receipts      []Receipt     `json:"receipts,omitempty"`
	Refusals      []Refusal     `json:"refusals,omitempty"`
	Outcome       Outcome       `json:"outcome"`
	CauseRemoved  bool          `json:"cause_removed"`
	Handoff       *Handoff      `json:"handoff,omitempty"`
	StartedAt     time.Time     `json:"started_at"`
	EndedAt       time.Time     `json:"ended_at"`
	Turns         int           `json:"turns"`
	Compactions   int           `json:"compactions,omitempty"`
}

// ActionKind enumerates the bounded set of actions a Mind may propose on a turn.
type ActionKind string

const (
	ActionLook     ActionKind = "look"
	ActionDiagnose ActionKind = "diagnose"
	ActionCure     ActionKind = "cure"
	ActionClose    ActionKind = "close"
	ActionHandoff  ActionKind = "handoff"
)

// Prompt is the bounded, structured state handed to Mind.Ask on each turn.
// AvailableCures is empty until a grounded Diagnosis is recorded.
type Prompt struct {
	CaseID         string         `json:"case_id"`
	Target         string         `json:"target"`
	Platform       string         `json:"platform"`
	Phase          string         `json:"phase"`
	Signal         Signal         `json:"signal"`
	Health         Health         `json:"health"`
	Observations   []Observation  `json:"observations,omitempty"`
	Diagnosis      *Diagnosis     `json:"diagnosis,omitempty"`
	Receipts       []Receipt      `json:"receipts,omitempty"`
	PriorAttempts  []PriorAttempt `json:"prior_attempts,omitempty"`
	AvailableLooks []ActSpec      `json:"available_looks,omitempty"`
	AvailableCures []ActSpec      `json:"available_cures,omitempty"`
	LastFeedback   string         `json:"last_feedback,omitempty"`
	CuresRemaining int            `json:"cures_remaining"`
	TurnsRemaining int            `json:"turns_remaining"`
}

// Step is the structured decision returned by Mind.Ask for one turn.
type Step struct {
	Kind         ActionKind `json:"kind"`
	Look         *ActCall   `json:"look,omitempty"`
	Diagnosis    *Diagnosis `json:"diagnosis,omitempty"`
	Cure         *ActCall   `json:"cure,omitempty"`
	CauseRemoved bool       `json:"cause_removed,omitempty"`
	Summary      string     `json:"summary,omitempty"`
	Handoff      *Handoff   `json:"handoff,omitempty"`
	TokensIn     int        `json:"tokens_in,omitempty"`
	TokensOut    int        `json:"tokens_out,omitempty"`
}
