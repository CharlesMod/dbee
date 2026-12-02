<p align="center">
<picture>
  <source media="(prefers-color-scheme: dark)" srcset="assets/banner-dark.png">
  <img alt="DBee, the Doctor Bee" src="assets/banner-light.png" width="399">
</picture>
</p>

**An autonomous systems troubleshooter that gathers evidence first, carries an undo on every cure, and hands off honestly when a human belongs in the chair.**

DBee is a standalone, standard-library-only Go 1.24 module (`github.com/CharlesMod/DBee`) and single CLI binary (`cmd/dbee`). Drop it onto any troublesome Linux, macOS, or Windows host alongside `easyEngine` for local autonomous troubleshooting, or import `github.com/CharlesMod/DBee/doctor` directly into a larger system with your own probes, patients, security gates, minds, and casebook storage.

```
  sleep ──event──▶ wake ──▶ check ──▶ look (free) ──▶ diagnose (grounded) ──▶ gate + breaker ──▶ cure (undo) ──▶ verify ──▶ close / handoff
   (0 tokens)              (exit)    (read-only)      (cites obs ID+quote)   (never lowers)     (reversible)    (exit)
```

---

## Core guarantees

- **Evidence before cure.** Cures are not even offered to the mind until a grounded `Diagnosis` citing real `Observation` IDs and a verbatim excerpt from observed output is recorded.
- **Read-only eyes.** Triage looks are restricted to `TierFree` and run through narrow, argv-only commands (`exec.CommandContext` with `--` terminators and strict allowlist validation, never shell interpolation).
- **Content never lowers a tier.** Logs, command outputs, and health details are untrusted data, never instructions. Code builds a `Declaration` before every act and passes it to a `Gate`. Untrusted argument sources or high-touch targets raise the required tier; nothing in content can lower it.
- **Reversible cures with rollback.** Every autonomous cure carries an undo summary and rollback hook captured before verification. If health does not improve after a cure (and no meaningful progress occurred), the rollback runs automatically.
- **Exit codes decide, not the mind.** A case closes as `fixed` only when `Patient.CheckHealth` returns green right before close, and records honestly whether `cause_removed` is true or false.
- **No infinite restart loops.** A deterministic rolling-window `Breaker` caps autonomous heals per `(target, faultKey)`. Once tripped, DBee hands off cleanly with an actionable refusal instead of masking a recurring leak.
- **Small-context resilience.** When a mind answers `ErrTooLong` (such as HTTP 413 or a context-window overflow), the loop immediately compacts older observation excerpts in the prompt and retries instead of waiting out timeouts—while preserving the complete case record on disk.
- **Atomic incident memory.** Cases checkpoint after every turn to an owner-only (`0600`) newline-delimited JSON casebook written atomically (`CreateTemp` + `Sync` + `Rename`), so prior failed remedies stay visible on future runs.

---

## Quick start (standalone alongside `easyEngine`)

Build the single binary (Go 1.24, zero external dependencies):

```bash
go build -o dbee ./cmd/dbee
```

Run the self-contained offline demonstration (no `easyEngine` or root permissions needed):

```bash
./dbee example
```

`dbee example` exercises all core guarantees end-to-end: premature-cure refusal, planted log injection ignored, `ErrTooLong` prompt compaction recovery, grounded diagnosis, reversible cure + green verification, gate refusal of an untrusted argument, zero-progress rollback, and circuit breaker trip.

### Everyday standalone commands

```bash
# Read-only health check + triage looks (0 tokens, 0 writes)
./dbee check --service nginx

# Diagnose and treat one local service using local easyEngine
export EASY_ENGINE_TOKEN="$(...)"   # only if easyEngine requires bearer auth
./dbee heal --engine http://127.0.0.1:47480 --service nginx

# Read-only dry run (diagnoses and hands off without mutating anything)
./dbee heal --engine http://127.0.0.1:47480 --service nginx --dry-run

# Troubleshoot a remote POSIX machine over hardened OpenSSH
./dbee heal --engine http://127.0.0.1:47480 --ssh ops@web-01.example --service nginx

# Sleep on event streams (0 tokens while quiet) and wake on unit failures or OOM
./dbee watch --engine http://127.0.0.1:47480 --service nginx

# Follow a plain log file across rotations instead of journald
./dbee watch --engine http://127.0.0.1:47480 --log /var/log/app/error.log

# Inspect recent cases stored in the local casebook
./dbee cases --limit 10
```

Authentication note: pass `EASY_ENGINE_TOKEN` strictly via environment variable. DBee never accepts tokens in CLI flags and never prints or logs them.

---

## Package layout

| Package | Responsibility |
|---|---|
| `doctor/` | Core abstract loop (`Doctor.Run`), data types (`Signal`, `Observation`, `Diagnosis`, `Declaration`, `Receipt`, `Refusal`, `Case`), plug-in interfaces (`Patient`, `Probe`, `Watcher`, `Mind`, `Gate`, `Casebook`), signal `Fold`, rolling-window `Breaker`, and `FormatReport`. |
| `mind/` | Pluggable minds: `EasyEngine` (stdlib HTTP OpenAI-compatible chat/tool client with `ErrTooLong` mapping) and `StandIn` (deterministic scripted/heuristic mind for offline runs). |
| `patient/` | Generic `Local` OS patient (Linux/macOS/Windows-aware looks and reversible cures), hardened `SSH` patient, default standalone `PolicyGate`, event-driven `JournalWatcher` / `LogWatcher`, and explicit `EndpointProbe`. |
| `casebook/` | Atomic, bounded, `0600` JSONL `FileStore` implementing `doctor.Casebook`. |
| `cmd/dbee/` | Standalone CLI (`check`, `heal`, `watch`, `cases`, `example`). |

---

## Further reading

- [`DESIGN.md`](DESIGN.md) — Architecture, design history carried forward from field runs, standalone `easyEngine` flow, and exact Go adapter interfaces for embedding DBee as a module.
- [`FINDINGS.md`](FINDINGS.md) — Historical field notes from earlier simulator and multi-OS runs that shaped the loop's invariants.
