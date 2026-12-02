package mind

import (
	"context"
	"strings"
	"sync"

	"github.com/CharlesMod/DBee/doctor"
)

// ScriptedTurn is one deterministic response returned by StandIn.
type ScriptedTurn struct {
	Step doctor.Step
	Err  error
}

// StandIn is a deterministic, zero-model Mind for offline examples, dry runs,
// and integration tests. When Turns is populated, each Ask pops the next
// scripted turn; otherwise StandIn runs a minimal rule-based triage flow.
type StandIn struct {
	Label string
	Turns []ScriptedTurn

	mu  sync.Mutex
	idx int
}

// Name identifies this stand-in mind.
func (s *StandIn) Name() string {
	if s.Label != "" {
		return "standin:" + s.Label
	}
	return "standin"
}

// Ask returns the next scripted turn or executes the built-in deterministic
// triage fallback when no script is provided.
func (s *StandIn) Ask(_ context.Context, p doctor.Prompt) (doctor.Step, error) {
	s.mu.Lock()
	if len(s.Turns) > 0 {
		if s.idx < len(s.Turns) {
			t := s.Turns[s.idx]
			s.idx++
			s.mu.Unlock()
			return t.Step, t.Err
		}
		s.mu.Unlock()
		return doctor.Step{
			Kind: doctor.ActionHandoff,
			Handoff: &doctor.Handoff{
				Reason: "stand-in script exhausted",
			},
		}, nil
	}
	s.mu.Unlock()

	return defaultHeuristicStep(p), nil
}

func defaultHeuristicStep(p doctor.Prompt) doctor.Step {
	// If health is already green after a cure, close honestly.
	if p.Health.Healthy && len(p.Receipts) > 0 {
		return doctor.Step{
			Kind:         doctor.ActionClose,
			CauseRemoved: true,
			Summary:      "objective health check returned green after cure",
		}
	}

	// Step 1: gather at least one read-only observation first.
	if len(p.Observations) == 0 && len(p.AvailableLooks) > 0 {
		look := pickFirstLook(p)
		return doctor.Step{
			Kind: doctor.ActionLook,
			Look: &look,
		}
	}

	// Step 2: ground a diagnosis from the latest non-empty observation.
	if p.Diagnosis == nil {
		for i := len(p.Observations) - 1; i >= 0; i-- {
			obs := p.Observations[i]
			quote := firstUsefulLine(obs.Excerpt)
			if len(quote) >= 6 {
				return doctor.Step{
					Kind: doctor.ActionDiagnose,
					Diagnosis: &doctor.Diagnosis{
						Summary:       "fault observed in " + obs.ActID + ": " + quote,
						EvidenceIDs:   []string{obs.ID},
						EvidenceQuote: quote,
						Confidence:    "medium",
					},
				}
			}
		}
		if quote := firstUsefulLine(p.Signal.Evidence); len(quote) >= 6 {
			return doctor.Step{
				Kind: doctor.ActionDiagnose,
				Diagnosis: &doctor.Diagnosis{
					Summary:       "fault reported by signal: " + quote,
					EvidenceIDs:   []string{"signal"},
					EvidenceQuote: quote,
					Confidence:    "low",
				},
			}
		}
		return doctor.Step{
			Kind: doctor.ActionHandoff,
			Handoff: &doctor.Handoff{
				Reason: "stand-in mind could not find enough diagnostic output to ground a diagnosis",
				NextSteps: []string{
					"Inspect system logs and service status manually.",
				},
			},
		}
	}

	// Step 3: if a reversible service_restart cure is available and untried for a unit fault, try it once.
	if p.CuresRemaining > 0 && len(p.Receipts) == 0 {
		for _, spec := range p.AvailableCures {
			if spec.ID == "service_restart" && strings.HasPrefix(p.Signal.FaultKey, "unit:") {
				svc := strings.TrimPrefix(p.Signal.FaultKey, "unit:")
				if svc != "" {
					return doctor.Step{
						Kind: doctor.ActionCure,
						Cure: &doctor.ActCall{
							ActID:      "service_restart",
							Args:       map[string]string{"service": svc},
							ArgSources: map[string]doctor.Source{"service": doctor.SourceMind},
							Reason:     "attempt reversible service restart after grounded diagnosis",
						},
					}
				}
			}
		}
	}

	// Otherwise hand off cleanly with the grounded diagnosis.
	return doctor.Step{
		Kind: doctor.ActionHandoff,
		Handoff: &doctor.Handoff{
			Reason:    "stand-in mind handed off after triage; run with easyEngine for full reasoning",
			Diagnosis: p.Diagnosis.Summary,
			NextSteps: []string{
				"Review the diagnosis and observations above.",
				"Run dbee heal with a local easyEngine instance or apply the fix manually.",
			},
		},
	}
}

func pickFirstLook(p doctor.Prompt) doctor.ActCall {
	if strings.HasPrefix(p.Signal.FaultKey, "unit:") {
		svc := strings.TrimPrefix(p.Signal.FaultKey, "unit:")
		for _, l := range p.AvailableLooks {
			if l.ID == "service_status" && svc != "" {
				return doctor.ActCall{
					ActID:      "service_status",
					Args:       map[string]string{"service": svc},
					ArgSources: map[string]doctor.Source{"service": doctor.SourceMind},
					Reason:     "inspect failing service status",
				}
			}
		}
	}
	return doctor.ActCall{
		ActID:  p.AvailableLooks[0].ID,
		Reason: "initial read-only triage inspection",
	}
}

func firstUsefulLine(text string) string {
	for _, line := range strings.Split(text, "\n") {
		t := strings.TrimSpace(line)
		if len(t) >= 6 {
			if len(t) > 120 {
				return t[:120]
			}
			return t
		}
	}
	return ""
}
