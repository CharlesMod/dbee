# DBee Design

DBee is built as a clean, standalone Go 1.24 module (`github.com/CharlesMod/DBee`) with zero third-party dependencies. It serves two roles cleanly without coupling them:

1. **Standalone troubleshooter:** a single binary (`cmd/dbee`) dropped onto any troublesome Linux, macOS, or Windows machine alongside a local `easyEngine` instance.
2. **Embeddable Go library:** an abstract troubleshooting engine (`doctor/`) that a host system—such as HiveOS 0.3—can import directly, supplying its own event bus, remote execution layer, security gate, fleet mind, and casebook store.

---

## Proven lessons carried forward from field runs

Historical simulator and multi-OS findings are preserved in [`FINDINGS.md`](FINDINGS.md). The Go architecture bakes those field lessons directly into code rather than relying on prompt advice:

- **Evidence before cure, enforced structurally.** Cures are omitted from `Prompt.AvailableCures` and from the mind's tool schema until a `Diagnosis` passes `validateDiagnosis` (citing real `Observation.ID`s and a verbatim observed quote). After a failed grounding attempt, `diagnose` is locked until a new read-only `look` lands, breaking the repeated-refusal loops seen in earlier runs.
- **Immediate `ErrTooLong` compaction.** Long triages can overflow a small local model's context slot (`HTTP 413` or context-length `400`). `mind.EasyEngine` maps those directly to `doctor.ErrTooLong`, and `Doctor.Run` immediately compacts older observation excerpts in the outgoing prompt while keeping the full `Case` record intact on disk.
- **Narrow, argv-only tool surface.** Every look and cure is a narrow, explicitly declared `ActSpec` with allowlisted argument validation and `exec.CommandContext` (plus `--` terminators). No shell wrappers (`sh -c`, `cmd /c`) and no arbitrary command execution exist in the generic patients.
- **Progress-aware rollback.** Every autonomous cure records an undo summary and rollback hook before verification. If post-cure health stays red and the cure failed or made zero change to health output, DBee rolls it back automatically. If the cure succeeded and shifted a multi-fault failure forward, DBee preserves the progress instead of undoing a partial fix.
- **Event-driven wakes and lifecycle folding.** Watchers follow native streams (`journalctl -f`, `tail -F`) at zero token cost while quiet. `doctor.Fold` coalesces storming events for an active `(target, faultKey)` subject and allows reopening only on events arriving after the previous case ended.
- **Circuit breaker over restart loops.** `doctor.Breaker` bounds autonomous cures per `(target, faultKey)` across a rolling window, tripping straight to an honest `HandedOff` outcome with an actionable `Refusal` instead of hiding a leak behind endless restarts.
- **Per-turn atomic casebook checkpoints.** `Doctor.Run` checkpoints the `Case` to `Casebook` on each turn using atomic temp-file writes (`0600`), so interrupted cases are never lost and prior failed cures inform later runs.

---

## Security model and tier alignment

Every act goes through a code-built `doctor.Declaration` before execution:

| Tier | Meaning in DBee | Standalone `patient.PolicyGate` behavior | HiveOS 0.3 security-declaration mapping |
|---|---|---|---|
| `TierFree` (`free`) | Read-only looks and health checks | Allowed autonomously | `free` |
| `TierReversible` (`reversible`) | Bounded cure with an undo hook and clean argument sources | Allowed autonomously when `AllowReversible` is true; refused in `--dry-run` | `warden` (autonomous when rules + warden allow) |
| `TierConfirm` (`confirm`) | High-touch act, untrusted argument source (`SourceOutside` / `SourceUnknown`), or missing undo | Calls `Confirm` callback if wired; fails closed otherwise | `word` or `fingerprint` (depending on high-touch / suspicious signs) |
| `TierNever` (`never`) | Explicitly forbidden act or policy deny | Unconditionally refused | `never` |

Two invariants hold unconditionally in `doctor/loop.go`:

1. **Monotonic tiers:** `dec.Tier = doctor.MaxTier(dec.Tier, decl.RequestedTier)`. Neither untrusted content nor a permissive gate implementation can lower a tier.
2. **Actionable refusals:** every denial returns a `doctor.Refusal{Rule, Why, Lifts}` explaining which rule fired, why the act was blocked, and what lifts the hold.

---

## Standalone troubleshooting alongside `easyEngine`

On a generic host, DBee talks to `easyEngine` over loopback HTTP (`mind.EasyEngine`):

1. `easyEngine` exposes an OpenAI-compatible `POST /v1/chat/completions` endpoint (default `http://127.0.0.1:47480`).
2. DBee sends `X-Easy-Engine: 1` and, when `EASY_ENGINE_TOKEN` is present in the environment, `Authorization: Bearer <token>`. Tokens are never read from CLI flags and never written to logs or case files.
3. On each turn, DBee serializes a compact `doctor.Prompt` and offers only the tools legal in the current phase (`look`, `diagnose`, `close`, `handoff`; `cure` appears only after diagnosis is grounded).
4. HTTP `413` or a context-window error body returns `doctor.ErrTooLong`, triggering immediate prompt compaction and retry.
5. `dbee watch` sleeps on `journalctl -f` or `tail -F` using zero tokens until a matching failure event arrives, then wakes `Doctor.Run`.

---

## Plugging DBee into HiveOS 0.3 as a Go module

DBee never imports Hive packages. Instead, HiveOS 0.3 imports `github.com/CharlesMod/DBee/doctor` (and optionally `github.com/CharlesMod/DBee/mind`) and supplies five thin adapters:

### 1. Plug-in interfaces in `doctor/interfaces.go`

```go
type Patient interface {
	ID() string
	Platform() string
	Looks() []ActSpec
	Cures() []ActSpec
	CheckHealth(ctx context.Context, sig Signal) (Health, error)
	RunLook(ctx context.Context, call ActCall) (ActResult, error)
	RunCure(ctx context.Context, call ActCall) (ActResult, error)
}

type Probe interface {
	Name() string
	Check(ctx context.Context) ([]Signal, error)
}

type Watcher interface {
	Name() string
	Watch(ctx context.Context, out chan<- Signal) error
}

type Mind interface {
	Name() string
	Ask(ctx context.Context, p Prompt) (Step, error)
}

type Gate interface {
	Check(ctx context.Context, decl Declaration) Decision
}

type Casebook interface {
	Save(c Case) error
	Prior(target, faultKey string, limit int) ([]PriorAttempt, error)
	Recent(limit int) ([]Case, error)
}
```

### 2. Concrete HiveOS 0.3 wiring sketch (lives in `hive/`, never in `DBee`)

```go
package hiveDoctor

import (
	"context"
	"time"

	"github.com/CharlesMod/DBee/doctor"
)

// 1. HumWatcher adapts Hive hum health.* readings into doctor.Signal events.
// Subscribe to hum prefix "health." and emit a Signal whenever a reading
// transitions to unhealthy, preserving the frame name as Target and the
// reading key as FaultKey.
type HumWatcher struct {
	// Subscribe func(ctx context.Context, prefix string, onReading func(frame, key string, says map[string]any)) error
}

func (w *HumWatcher) Name() string { return "hive-hum-health" }

func (w *HumWatcher) Watch(ctx context.Context, out chan<- doctor.Signal) error {
	// For each unhealthy reading on "health.*":
	// out <- doctor.Signal{
	//     Target:   frame,
	//     FaultKey: "health." + key,
	//     Kind:     "hum_health",
	//     Summary:  summaryFromReading(says),
	//     Evidence: excerptFromReading(says),
	//     At:       time.Now().UTC(),
	// }
	<-ctx.Done()
	return ctx.Err()
}

// 2. FramePatient adapts a Hive frame reached over door/leash into doctor.Patient.
// Looks() expose read-only frame probes; Cures() expose narrow, reversible frame
// actions (for example restarting a piece or clearing a stale frame lock).
type FramePatient struct {
	FrameName string
	// Door client / runner handle
}

// 3. SecurityDeclGate adapts Hive's security declaration gate and warden
// (free / warden / word / fingerprint / never) into doctor.Gate.
type SecurityDeclGate struct {
	// Hive gate / warden handle
}

func (g *SecurityDeclGate) Check(ctx context.Context, decl doctor.Declaration) doctor.Decision {
	// Map doctor.Declaration -> Hive security declaration:
	// - decl.Act, decl.Call.Args, decl.Call.ArgSources, decl.Touches,
	//   decl.Reversible, decl.HighTouch, decl.OutsideArgs.
	// Map Hive verdict back to doctor.Decision:
	// - Hive "free"        -> Allowed: true,  Tier: doctor.TierFree
	// - Hive "warden" ok   -> Allowed: true,  Tier: doctor.TierReversible
	// - Hive "word"        -> Allowed: false (until owner word), Tier: doctor.TierConfirm
	// - Hive "fingerprint" -> Allowed: false (until phone proof), Tier: doctor.TierConfirm
	// - Hive "never"       -> Allowed: false, Tier: doctor.TierNever
	// Always populate Decision.Refusal{Rule, Why, Lifts} when held or denied.
	return doctor.Decision{
		Allowed: false,
		Tier:    doctor.MaxTier(decl.RequestedTier, doctor.TierConfirm),
		Refusal: &doctor.Refusal{
			Rule:  "hive.gate.hold",
			Why:   "declaration held pending Hive gate verdict",
			Lifts: "approve via owner word or hardware fingerprint over the declaration digest",
		},
	}
}

// 4. MushroomCasebook adapts Hive's mushroomBody store into doctor.Casebook
// so fleet-wide incidents and failed remedies are shared across frames.
//
// 5. Wire everything into doctor.Doctor:
func NewHiveDoctor(p doctor.Patient, m doctor.Mind, g doctor.Gate, cb doctor.Casebook) *doctor.Doctor {
	return &doctor.Doctor{
		Patient:  p,
		Mind:     m, // Hive fleet mind adapter or mind.EasyEngine
		Gate:     g,
		Breaker:  doctor.NewBreaker(3, 30*time.Minute),
		Casebook: cb,
		Config: doctor.Config{
			MaxTurns:     12,
			MaxCures:     2,
			CaseTimeout:  15 * time.Minute,
			VerifySettle: 2 * time.Second,
		},
	}
}
```

With this seam, HiveOS 0.3 gets DBee's grounded triage loop, prompt compaction, rollback, folding, and circuit breaker natively—while DBee remains a tiny, zero-dependency binary that runs on any standalone machine without knowing Hive exists.
