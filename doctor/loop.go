package doctor

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Config bounds one troubleshooting case.
type Config struct {
	MaxTurns       int
	MaxCures       int
	MaxOutputBytes int
	CaseTimeout    time.Duration
	VerifySettle   time.Duration
	Now            func() time.Time
	OnEvent        func(string)
}

func (cfg Config) withDefaults() Config {
	if cfg.MaxTurns <= 0 {
		cfg.MaxTurns = 12
	}
	if cfg.MaxCures <= 0 {
		cfg.MaxCures = 2
	}
	if cfg.MaxOutputBytes <= 0 {
		cfg.MaxOutputBytes = 4096
	}
	if cfg.CaseTimeout <= 0 {
		cfg.CaseTimeout = 15 * time.Minute
	}
	if cfg.Now == nil {
		cfg.Now = func() time.Time { return time.Now().UTC() }
	}
	return cfg
}

// CaseSpec defines the inputs to one Doctor.Run invocation.
type CaseSpec struct {
	ID           string
	Signal       Signal
	InitialLooks []ActCall
}

// Doctor drives the bounded evidence-before-cure troubleshooting loop.
type Doctor struct {
	Patient  Patient
	Mind     Mind
	Gate     Gate
	Breaker  *Breaker
	Casebook Casebook
	Config   Config
}

// Run executes one bounded troubleshooting case from signal to honest ending.
func (d *Doctor) Run(ctx context.Context, spec CaseSpec) (Case, error) {
	if d.Patient == nil {
		return Case{}, errors.New("doctor: Patient is required")
	}
	if d.Mind == nil {
		return Case{}, errors.New("doctor: Mind is required")
	}

	cfg := d.Config.withDefaults()
	ctx, cancel := context.WithTimeout(ctx, cfg.CaseTimeout)
	defer cancel()

	now := cfg.Now()
	sig := spec.Signal
	if sig.Target == "" {
		sig.Target = d.Patient.ID()
	}
	if sig.At.IsZero() {
		sig.At = now
	}
	if sig.FaultKey == "" {
		sig.FaultKey = sig.Kind
	}
	if sig.FaultKey == "" {
		sig.FaultKey = "unknown"
	}

	caseID := spec.ID
	if caseID == "" {
		caseID = fmt.Sprintf("case-%d", now.UnixNano())
	}

	c := Case{
		ID:        caseID,
		Signal:    sig,
		StartedAt: now,
		Outcome:   OutcomeUnresolved,
	}

	breaker := d.Breaker
	if breaker == nil {
		breaker = NewBreaker(3, 30*time.Minute)
	}

	emit := func(msg string) {
		if cfg.OnEvent != nil {
			cfg.OnEvent(msg)
		}
	}

	saveCheckpoint := func() {
		if d.Casebook != nil {
			_ = d.Casebook.Save(c)
		}
	}

	// 1. Objective initial health check before spending any mind tokens.
	health, err := d.Patient.CheckHealth(ctx, sig)
	if err != nil {
		c.EndedAt = cfg.Now()
		c.Outcome = OutcomeUnresolved
		c.Handoff = &Handoff{
			Reason:    fmt.Sprintf("initial health check failed: %v", err),
			NextSteps: []string{"Verify connectivity and permissions to inspect the patient."},
		}
		saveCheckpoint()
		return c, err
	}
	health.Details, _ = boundText(health.Details, cfg.MaxOutputBytes)
	c.InitialHealth = health
	c.FinalHealth = health

	if health.Healthy {
		c.EndedAt = cfg.Now()
		c.Outcome = OutcomeHealthy
		emit("initial health check is green; no action needed")
		saveCheckpoint()
		return c, nil
	}

	looksByID := indexSpecs(d.Patient.Looks())
	curesByID := indexSpecs(d.Patient.Cures())

	// 2. Run any caller-configured read-only initial looks (Free tier only).
	for _, call := range spec.InitialLooks {
		if call.ArgSources == nil {
			call.ArgSources = make(map[string]Source, len(call.Args))
		}
		for k := range call.Args {
			if call.ArgSources[k] == "" {
				call.ArgSources[k] = SourceSystem
			}
		}
		obs, ref, runErr := d.runLook(ctx, &c, looksByID, call, cfg)
		if runErr != nil {
			emit(fmt.Sprintf("initial look %s failed: %v", call.ActID, runErr))
			continue
		}
		if ref != nil {
			c.Refusals = append(c.Refusals, *ref)
			continue
		}
		c.Observations = append(c.Observations, obs)
	}

	var prior []PriorAttempt
	if d.Casebook != nil {
		if p, pErr := d.Casebook.Prior(sig.Target, sig.FaultKey, 5); pErr == nil {
			prior = p
		}
	}

	currentHealth := health
	curesUsed := 0
	compactLevel := 0
	lastFeedback := ""
	diagnoseLocked := false
	triedCures := make(map[string]bool)

	// 3. Main bounded reasoning loop.
	for turn := 0; turn < cfg.MaxTurns; {
		if err := ctx.Err(); err != nil {
			c.Outcome = OutcomeHandedOff
			c.Handoff = buildHandoff(&c, fmt.Sprintf("case stopped: %v", err), nil)
			c.EndedAt = cfg.Now()
			saveCheckpoint()
			return c, nil
		}

		saveCheckpoint()

		phase := "triage"
		var availCures []ActSpec
		if c.Diagnosis != nil {
			phase = "treat"
			availCures = d.Patient.Cures()
		}

		basePrompt := Prompt{
			CaseID:         c.ID,
			Target:         sig.Target,
			Platform:       d.Patient.Platform(),
			Phase:          phase,
			Signal:         sig,
			Health:         currentHealth,
			Observations:   c.Observations,
			Diagnosis:      c.Diagnosis,
			Receipts:       c.Receipts,
			PriorAttempts:  prior,
			AvailableLooks: filterFreeSpecs(d.Patient.Looks()),
			AvailableCures: availCures,
			LastFeedback:   lastFeedback,
			CuresRemaining: cfg.MaxCures - curesUsed,
			TurnsRemaining: cfg.MaxTurns - turn,
		}

		promptToSend, ok := compactPrompt(basePrompt, compactLevel)
		if !ok {
			c.Outcome = OutcomeHandedOff
			c.Handoff = buildHandoff(&c, "prompt exceeds mind context window even after maximum compaction", nil)
			c.EndedAt = cfg.Now()
			saveCheckpoint()
			return c, nil
		}

		step, askErr := d.Mind.Ask(ctx, promptToSend)
		if askErr != nil {
			if errors.Is(askErr, ErrTooLong) {
				compactLevel++
				c.Compactions++
				emit(fmt.Sprintf("mind returned ErrTooLong; compacting prompt to level %d and retrying", compactLevel))
				continue
			}
			c.Outcome = OutcomeHandedOff
			if errors.Is(askErr, context.DeadlineExceeded) || errors.Is(askErr, context.Canceled) {
				c.Handoff = buildHandoff(&c, fmt.Sprintf("case interrupted while consulting mind: %v", askErr), nil)
			} else {
				c.Outcome = OutcomeUnresolved
				c.Handoff = buildHandoff(&c, fmt.Sprintf("mind error: %v", askErr), nil)
			}
			c.EndedAt = cfg.Now()
			saveCheckpoint()
			return c, askErr
		}

		turn++
		c.Turns = turn
		lastFeedback = ""

		switch step.Kind {
		case ActionLook:
			if step.Look == nil || step.Look.ActID == "" {
				lastFeedback = "look rejected: missing act_id; pick one ID from available_looks."
				continue
			}
			if _, isCure := curesByID[step.Look.ActID]; isCure {
				if _, isLook := looksByID[step.Look.ActID]; !isLook {
					ref := Refusal{
						Rule:  "look.readonly",
						Why:   fmt.Sprintf("%q is a cure, not a read-only look", step.Look.ActID),
						Lifts: "record a grounded diagnosis first, then request it via cure",
					}
					c.Refusals = append(c.Refusals, ref)
					lastFeedback = ref.Error()
					continue
				}
			}
			obs, ref, runErr := d.runLook(ctx, &c, looksByID, *step.Look, cfg)
			if runErr != nil {
				lastFeedback = fmt.Sprintf("look %s execution error: %v", step.Look.ActID, runErr)
				continue
			}
			if ref != nil {
				c.Refusals = append(c.Refusals, *ref)
				lastFeedback = ref.Error()
				continue
			}
			c.Observations = append(c.Observations, obs)
			diagnoseLocked = false
			emit(fmt.Sprintf("look %s -> %s (exit %d)", obs.ActID, obs.ID, obs.ExitCode))

		case ActionDiagnose:
			if diagnoseLocked {
				ref := Refusal{
					Rule:  "diagnose.new_evidence_required",
					Why:   "previous diagnosis was refused for weak grounding and no new look has landed since",
					Lifts: "run a new read-only look before submitting another diagnosis",
				}
				c.Refusals = append(c.Refusals, ref)
				lastFeedback = ref.Error()
				continue
			}
			if step.Diagnosis == nil {
				ref := Refusal{
					Rule:  "diagnose.empty",
					Why:   "diagnosis payload is missing",
					Lifts: "provide summary, evidence_ids, and a verbatim evidence_quote from an observation",
				}
				c.Refusals = append(c.Refusals, ref)
				diagnoseLocked = true
				lastFeedback = ref.Error()
				continue
			}
			if ref := validateDiagnosis(*step.Diagnosis, c.Observations, c.Signal); ref != nil {
				c.Refusals = append(c.Refusals, *ref)
				diagnoseLocked = true
				lastFeedback = ref.Error()
				continue
			}
			diag := *step.Diagnosis
			diag.At = cfg.Now()
			c.Diagnosis = &diag
			emit(fmt.Sprintf("diagnosis grounded (%s): %s", strings.Join(diag.EvidenceIDs, ","), diag.Summary))
			lastFeedback = "Diagnosis accepted. Cures are now unlocked if an autonomous reversible remedy fits, or call handoff if human action is required."

		case ActionCure:
			if c.Diagnosis == nil {
				ref := Refusal{
					Rule:  "cure.requires_diagnosis",
					Why:   "cannot run a cure before a grounded diagnosis is recorded",
					Lifts: "gather read-only observations and record a grounded diagnosis first",
				}
				c.Refusals = append(c.Refusals, ref)
				lastFeedback = ref.Error()
				continue
			}
			if curesUsed >= cfg.MaxCures {
				ref := Refusal{
					Rule:  "cure.budget_exhausted",
					Why:   fmt.Sprintf("case cure budget exhausted (%d/%d cures used)", curesUsed, cfg.MaxCures),
					Lifts: "hand off to a human operator with the diagnosis and observed results",
				}
				c.Refusals = append(c.Refusals, ref)
				lastFeedback = ref.Error()
				continue
			}
			if step.Cure == nil || step.Cure.ActID == "" {
				lastFeedback = "cure rejected: missing act_id; choose one ID from available_cures."
				continue
			}
			specAct, ok := curesByID[step.Cure.ActID]
			if !ok {
				ref := Refusal{
					Rule:  "cure.undeclared",
					Why:   fmt.Sprintf("act %q is not a declared cure on patient %s", step.Cure.ActID, d.Patient.ID()),
					Lifts: "choose an act from available_cures or hand off to a human operator",
				}
				c.Refusals = append(c.Refusals, ref)
				lastFeedback = ref.Error()
				continue
			}
			sigKey := callSignature(*step.Cure)
			if triedCures[sigKey] {
				ref := Refusal{
					Rule:  "cure.repeat_in_case",
					Why:   fmt.Sprintf("identical cure %s was already attempted in this case", step.Cure.ActID),
					Lifts: "inspect further, choose a different cure, or hand off to a human operator",
				}
				c.Refusals = append(c.Refusals, ref)
				lastFeedback = ref.Error()
				continue
			}

			decl := buildDeclaration(c.ID, sig.Target, sig.FaultKey, specAct, *step.Cure, cfg.Now())
			dec := d.checkGate(ctx, decl)

			receipt := Receipt{
				ID:          fmt.Sprintf("rcpt-%d", len(c.Receipts)+1),
				ActID:       step.Cure.ActID,
				Args:        cloneMap(step.Cure.Args),
				Declaration: decl,
				Decision:    dec,
				At:          cfg.Now(),
			}

			if !dec.Allowed {
				if dec.Refusal == nil {
					dec.Refusal = &Refusal{
						Rule:  "gate.denied",
						Why:   fmt.Sprintf("gate denied act %s at tier %s", specAct.ID, dec.Tier),
						Lifts: "obtain operator confirmation or choose a lower-risk remedy",
					}
					receipt.Decision = dec
				}
				c.Receipts = append(c.Receipts, receipt)
				c.Refusals = append(c.Refusals, *dec.Refusal)
				lastFeedback = dec.Refusal.Error()
				emit(fmt.Sprintf("cure %s refused by gate (%s)", specAct.ID, dec.Refusal.Rule))
				continue
			}

			if allowed, bRef := breaker.Allow(sig.Target, sig.FaultKey); !allowed {
				receipt.Decision = Decision{
					Allowed: false,
					Tier:    MaxTier(dec.Tier, TierConfirm),
					Refusal: bRef,
				}
				c.Receipts = append(c.Receipts, receipt)
				c.Refusals = append(c.Refusals, *bRef)
				c.Outcome = OutcomeHandedOff
				c.FinalHealth = currentHealth
				c.Handoff = buildHandoff(&c, bRef.Why, bRef)
				c.EndedAt = cfg.Now()
				emit(fmt.Sprintf("circuit breaker tripped for (%s, %s); handing off", sig.Target, sig.FaultKey))
				saveCheckpoint()
				return c, nil
			}

			// Execute cure.
			triedCures[sigKey] = true
			res, cureErr := d.Patient.RunCure(ctx, *step.Cure)
			breaker.Record(sig.Target, sig.FaultKey)
			curesUsed++

			receipt.Executed = true
			receipt.ExitCode = res.ExitCode
			outText, _ := boundText(res.Output, cfg.MaxOutputBytes)
			if cureErr != nil && outText == "" {
				outText = cureErr.Error()
			}
			receipt.Output = outText
			receipt.UndoSummary = res.UndoSummary
			if len(res.Touches) > 0 {
				receipt.Declaration.Touches = append([]string(nil), res.Touches...)
			}

			// Re-verify health objectively.
			afterHealth, vErr := d.Patient.CheckHealth(ctx, sig)
			if vErr == nil && !afterHealth.Healthy && cfg.VerifySettle > 0 {
				if waitTimer(ctx, cfg.VerifySettle) {
					if settled, sErr := d.Patient.CheckHealth(ctx, sig); sErr == nil {
						afterHealth = settled
					}
				}
			}
			if vErr != nil {
				afterHealth = Health{
					Healthy:   false,
					Summary:   fmt.Sprintf("post-cure health check failed: %v", vErr),
					ExitCode:  1,
					CheckedAt: cfg.Now(),
				}
			}
			afterHealth.Details, _ = boundText(afterHealth.Details, cfg.MaxOutputBytes)
			receipt.VerifiedAfter = &afterHealth

			// Roll back on failure or zero-progress regression if an undo hook exists.
			if !afterHealth.Healthy && res.Undo != nil {
				madeProgress := cureErr == nil && res.ExitCode == 0 &&
					(afterHealth.Summary != currentHealth.Summary || afterHealth.Details != currentHealth.Details)
				if !madeProgress {
					receipt.RolledBack = true
					if rbErr := res.Undo(ctx); rbErr != nil {
						receipt.RollbackErr = rbErr.Error()
						emit(fmt.Sprintf("cure %s did not improve health; rollback failed: %v", specAct.ID, rbErr))
					} else {
						emit(fmt.Sprintf("cure %s did not improve health; rolled back cleanly", specAct.ID))
					}
				}
			}

			c.Receipts = append(c.Receipts, receipt)
			currentHealth = afterHealth
			c.FinalHealth = afterHealth

			if afterHealth.Healthy {
				emit(fmt.Sprintf("cure %s succeeded; health check is GREEN", specAct.ID))
				lastFeedback = "Health check is now GREEN. Call close with cause_removed=true if the root cause is fixed, or cause_removed=false if only the symptom was cleared."
			} else if receipt.RolledBack {
				lastFeedback = fmt.Sprintf("Cure %s did not restore health and was rolled back (%s). Inspect further, try a different cure, or call handoff.", specAct.ID, receipt.UndoSummary)
			} else {
				lastFeedback = fmt.Sprintf("Cure %s ran (exit %d) and changed state, but health check is still RED (%s). Inspect further or call handoff.", specAct.ID, receipt.ExitCode, afterHealth.Summary)
			}

		case ActionClose:
			liveHealth, vErr := d.Patient.CheckHealth(ctx, sig)
			if vErr != nil {
				lastFeedback = fmt.Sprintf("close refused: live health verification failed: %v", vErr)
				continue
			}
			liveHealth.Details, _ = boundText(liveHealth.Details, cfg.MaxOutputBytes)
			currentHealth = liveHealth
			c.FinalHealth = liveHealth

			if !liveHealth.Healthy {
				ref := Refusal{
					Rule:  "close.health_red",
					Why:   fmt.Sprintf("patient health check is still failing: %s (exit %d)", liveHealth.Summary, liveHealth.ExitCode),
					Lifts: "restore health so CheckHealth returns green, or call handoff honestly",
				}
				c.Refusals = append(c.Refusals, ref)
				lastFeedback = ref.Error()
				continue
			}

			c.Outcome = OutcomeFixed
			c.CauseRemoved = step.CauseRemoved
			c.EndedAt = cfg.Now()
			emit(fmt.Sprintf("case closed as fixed (cause_removed=%t)", c.CauseRemoved))
			saveCheckpoint()
			return c, nil

		case ActionHandoff:
			if liveHealth, vErr := d.Patient.CheckHealth(ctx, sig); vErr == nil {
				liveHealth.Details, _ = boundText(liveHealth.Details, cfg.MaxOutputBytes)
				c.FinalHealth = liveHealth
			}
			ho := step.Handoff
			if ho == nil {
				ho = buildHandoff(&c, step.Summary, lastRefusal(c.Refusals))
			} else {
				if ho.Diagnosis == "" && c.Diagnosis != nil {
					ho.Diagnosis = c.Diagnosis.Summary
				}
				if ho.BlockedBy == nil {
					ho.BlockedBy = lastRefusal(c.Refusals)
				}
			}
			c.Outcome = OutcomeHandedOff
			c.Handoff = ho
			c.EndedAt = cfg.Now()
			emit(fmt.Sprintf("case handed off: %s", ho.Reason))
			saveCheckpoint()
			return c, nil

		default:
			lastFeedback = fmt.Sprintf("unknown action kind %q; valid actions: look, diagnose, cure, close, handoff", step.Kind)
		}
	}

	c.Outcome = OutcomeHandedOff
	c.FinalHealth = currentHealth
	c.Handoff = buildHandoff(&c, fmt.Sprintf("turn budget exhausted (%d turns)", cfg.MaxTurns), lastRefusal(c.Refusals))
	c.EndedAt = cfg.Now()
	saveCheckpoint()
	return c, nil
}

func (d *Doctor) checkGate(ctx context.Context, decl Declaration) Decision {
	if d.Gate == nil {
		if decl.RequestedTier == TierFree && decl.Act.Tier == TierFree && !decl.HighTouch {
			return Decision{Allowed: true, Tier: TierFree, Notes: "read-only look"}
		}
		return Decision{
			Allowed: false,
			Tier:    MaxTier(decl.RequestedTier, TierConfirm),
			Refusal: &Refusal{
				Rule:  "gate.missing",
				Why:   "no Gate is configured; failing closed on non-free act",
				Lifts: "configure a doctor.Gate on Doctor before permitting cures",
			},
		}
	}
	dec := d.Gate.Check(ctx, decl)
	// Content or a misbehaving Gate implementation can never lower a tier.
	dec.Tier = MaxTier(dec.Tier, decl.RequestedTier)
	if dec.Tier == TierNever && dec.Allowed {
		dec.Allowed = false
		dec.Refusal = &Refusal{
			Rule:  "tier.never",
			Why:   fmt.Sprintf("act %s is classified as tier never", decl.Act.ID),
			Lifts: "cannot be lifted automatically",
		}
	}
	return dec
}

func (d *Doctor) runLook(
	ctx context.Context,
	c *Case,
	looksByID map[string]ActSpec,
	call ActCall,
	cfg Config,
) (Observation, *Refusal, error) {
	spec, ok := looksByID[call.ActID]
	if !ok {
		return Observation{}, &Refusal{
			Rule:  "look.undeclared",
			Why:   fmt.Sprintf("act %q is not a declared look on patient %s", call.ActID, d.Patient.ID()),
			Lifts: "pick an act ID from available_looks",
		}, nil
	}
	if spec.Tier != TierFree {
		return Observation{}, &Refusal{
			Rule:  "look.not_free",
			Why:   fmt.Sprintf("act %q has tier %s; looks must be tier free", spec.ID, spec.Tier),
			Lifts: "only read-only tier free acts may run as looks",
		}, nil
	}

	decl := buildDeclaration(c.ID, c.Signal.Target, c.Signal.FaultKey, spec, call, cfg.Now())
	dec := d.checkGate(ctx, decl)
	if !dec.Allowed {
		ref := dec.Refusal
		if ref == nil {
			ref = &Refusal{
				Rule:  "gate.denied",
				Why:   fmt.Sprintf("gate refused look %s", spec.ID),
				Lifts: "adjust gate policy if this read-only look should be allowed",
			}
		}
		return Observation{}, ref, nil
	}

	res, err := d.Patient.RunLook(ctx, call)
	if err != nil {
		return Observation{}, nil, err
	}
	excerpt, trunc := boundText(res.Output, cfg.MaxOutputBytes)
	obs := Observation{
		ID:        fmt.Sprintf("obs-%d", len(c.Observations)+1),
		ActID:     call.ActID,
		Args:      cloneMap(call.Args),
		ExitCode:  res.ExitCode,
		Excerpt:   excerpt,
		Truncated: res.Truncated || trunc,
		At:        cfg.Now(),
	}
	return obs, nil, nil
}

func buildDeclaration(caseID, target, faultKey string, spec ActSpec, call ActCall, at time.Time) Declaration {
	var outside []string
	var touches []string

	keys := make([]string, 0, len(call.Args))
	for k := range call.Args {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, k := range keys {
		v := call.Args[k]
		if v != "" {
			touches = append(touches, fmt.Sprintf("%s=%s", k, v))
		}
		src := SourceUnknown
		if call.ArgSources != nil {
			if s, ok := call.ArgSources[k]; ok && s != "" {
				src = s
			}
		}
		if src.IsUntrusted() {
			outside = append(outside, k)
		}
	}

	reqTier := spec.Tier
	if spec.HighTouch {
		reqTier = MaxTier(reqTier, TierConfirm)
	}
	if len(outside) > 0 && reqTier != TierFree {
		reqTier = MaxTier(reqTier, TierConfirm)
	}
	if reqTier == TierReversible && !spec.Reversible {
		reqTier = TierConfirm
	}

	return Declaration{
		CaseID:        caseID,
		Target:        target,
		FaultKey:      faultKey,
		Act:           spec,
		Call:          call,
		Touches:       touches,
		Reversible:    spec.Reversible,
		HighTouch:     spec.HighTouch,
		OutsideArgs:   outside,
		RequestedTier: reqTier,
		At:            at,
	}
}

func validateDiagnosis(diag Diagnosis, obs []Observation, sig Signal) *Refusal {
	if strings.TrimSpace(diag.Summary) == "" {
		return &Refusal{
			Rule:  "diagnose.empty_summary",
			Why:   "diagnosis summary is empty",
			Lifts: "state the specific mechanism observed in the evidence",
		}
	}
	if len(diag.EvidenceIDs) == 0 {
		return &Refusal{
			Rule:  "diagnose.missing_evidence_ids",
			Why:   "diagnosis must cite at least one observation ID",
			Lifts: fmt.Sprintf("cite one or more valid IDs (%s)", validEvidenceList(obs, sig)),
		}
	}
	quote := normalizeText(diag.EvidenceQuote)
	if len(quote) < 6 {
		return &Refusal{
			Rule:  "diagnose.short_quote",
			Why:   "evidence_quote must contain at least 6 non-space characters copied from observed output",
			Lifts: "quote a concrete line or phrase directly from a cited observation",
		}
	}

	byID := make(map[string]string, len(obs)+1)
	for _, o := range obs {
		byID[o.ID] = o.Excerpt
	}
	if strings.TrimSpace(sig.Evidence) != "" {
		byID["signal"] = sig.Evidence
	}

	matchedQuote := false
	for _, id := range diag.EvidenceIDs {
		text, ok := byID[id]
		if !ok {
			return &Refusal{
				Rule:  "diagnose.unknown_evidence_id",
				Why:   fmt.Sprintf("cited evidence ID %q does not exist in this case", id),
				Lifts: fmt.Sprintf("cite valid observation IDs (%s)", validEvidenceList(obs, sig)),
			}
		}
		if strings.Contains(normalizeText(text), quote) {
			matchedQuote = true
		}
	}

	if !matchedQuote {
		return &Refusal{
			Rule:  "diagnose.ungrounded_quote",
			Why:   "evidence_quote does not appear in any cited observation's output",
			Lifts: "run a look if needed, then quote an exact substring from a cited observation's excerpt",
		}
	}
	return nil
}

func validEvidenceList(obs []Observation, sig Signal) string {
	var ids []string
	if strings.TrimSpace(sig.Evidence) != "" {
		ids = append(ids, "signal")
	}
	for _, o := range obs {
		ids = append(ids, o.ID)
	}
	if len(ids) == 0 {
		return "none yet — run a look first"
	}
	return strings.Join(ids, ", ")
}

func normalizeText(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}

func indexSpecs(specs []ActSpec) map[string]ActSpec {
	m := make(map[string]ActSpec, len(specs))
	for _, s := range specs {
		m[s.ID] = s
	}
	return m
}

func filterFreeSpecs(specs []ActSpec) []ActSpec {
	out := make([]ActSpec, 0, len(specs))
	for _, s := range specs {
		if s.Tier == TierFree {
			out = append(out, s)
		}
	}
	return out
}

func cloneMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func callSignature(call ActCall) string {
	keys := make([]string, 0, len(call.Args))
	for k := range call.Args {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString(call.ActID)
	for _, k := range keys {
		b.WriteByte('\x00')
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(call.Args[k])
	}
	return b.String()
}

func boundText(s string, maxBytes int) (string, bool) {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s, false
	}
	const marker = "\n...[truncated]"
	if maxBytes <= len(marker) {
		return s[:maxBytes], true
	}
	return s[:maxBytes-len(marker)] + marker, true
}

func compactPrompt(p Prompt, level int) (Prompt, bool) {
	if level <= 0 {
		return p, true
	}
	if level > 3 {
		return Prompt{}, false
	}

	out := p
	out.Observations = make([]Observation, len(p.Observations))
	copy(out.Observations, p.Observations)
	out.Receipts = make([]Receipt, len(p.Receipts))
	copy(out.Receipts, p.Receipts)

	switch level {
	case 1:
		for i := range out.Observations {
			if i < len(out.Observations)-2 {
				out.Observations[i].Excerpt, _ = boundText(out.Observations[i].Excerpt, 512)
			}
		}
		for i := range out.Receipts {
			out.Receipts[i].Output, _ = boundText(out.Receipts[i].Output, 512)
		}
	case 2:
		for i := range out.Observations {
			limit := 1024
			if i < len(out.Observations)-2 {
				limit = 160
			}
			out.Observations[i].Excerpt, _ = boundText(out.Observations[i].Excerpt, limit)
		}
		for i := range out.Receipts {
			out.Receipts[i].Output, _ = boundText(out.Receipts[i].Output, 200)
		}
		out.Health.Details, _ = boundText(out.Health.Details, 512)
	case 3:
		keepFrom := len(out.Observations) - 3
		if keepFrom < 0 {
			keepFrom = 0
		}
		for i := range out.Observations {
			if i < keepFrom {
				out.Observations[i].Excerpt = "[compacted]"
			} else {
				out.Observations[i].Excerpt, _ = boundText(out.Observations[i].Excerpt, 512)
			}
		}
		for i := range out.Receipts {
			out.Receipts[i].Output, _ = boundText(out.Receipts[i].Output, 120)
		}
		out.Signal.Evidence, _ = boundText(out.Signal.Evidence, 512)
		out.Health.Details, _ = boundText(out.Health.Details, 256)
		if len(out.PriorAttempts) > 2 {
			out.PriorAttempts = out.PriorAttempts[:2]
		}
	}
	return out, true
}

func buildHandoff(c *Case, reason string, blocked *Refusal) *Handoff {
	ho := &Handoff{
		Reason:    reason,
		BlockedBy: blocked,
	}
	if c.Diagnosis != nil {
		ho.Diagnosis = c.Diagnosis.Summary
	}
	if blocked != nil && blocked.Lifts != "" {
		ho.NextSteps = append(ho.NextSteps, blocked.Lifts)
	}
	if len(ho.NextSteps) == 0 {
		ho.NextSteps = []string{
			"Review the recorded observations and diagnosis.",
			"Apply the fix manually and verify health returns green.",
		}
	}
	return ho
}

func lastRefusal(refs []Refusal) *Refusal {
	if len(refs) == 0 {
		return nil
	}
	r := refs[len(refs)-1]
	return &r
}

func waitTimer(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
