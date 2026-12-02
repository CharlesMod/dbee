package doctor

import (
	"fmt"
	"strings"
	"time"
)

// FormatReport renders a plain, human-readable incident report for a Case.
func FormatReport(c Case) string {
	var b strings.Builder

	fmt.Fprintf(&b, "Case:     %s\n", c.ID)
	fmt.Fprintf(&b, "Target:   %s\n", c.Signal.Target)
	fmt.Fprintf(&b, "Fault:    %s (%s)\n", c.Signal.FaultKey, c.Signal.Kind)
	if c.Signal.Summary != "" {
		fmt.Fprintf(&b, "Summary:  %s\n", c.Signal.Summary)
	}
	fmt.Fprintf(&b, "Outcome:  %s", c.Outcome)
	if c.Outcome == OutcomeFixed {
		fmt.Fprintf(&b, " (cause_removed=%t)", c.CauseRemoved)
	}
	b.WriteByte('\n')

	if !c.StartedAt.IsZero() && !c.EndedAt.IsZero() {
		dur := c.EndedAt.Sub(c.StartedAt).Round(time.Millisecond)
		fmt.Fprintf(&b, "Duration: %s (turns=%d, compactions=%d)\n", dur, c.Turns, c.Compactions)
	}

	fmt.Fprintf(&b, "Health:   initial=%t (%s) -> final=%t (%s)\n",
		c.InitialHealth.Healthy, c.InitialHealth.Summary,
		c.FinalHealth.Healthy, c.FinalHealth.Summary,
	)

	if len(c.Observations) > 0 {
		b.WriteString("\nObservations:\n")
		for _, o := range c.Observations {
			fmt.Fprintf(&b, "  - [%s] %s (exit %d)\n", o.ID, o.ActID, o.ExitCode)
		}
	}

	if c.Diagnosis != nil {
		b.WriteString("\nDiagnosis:\n")
		fmt.Fprintf(&b, "  %s\n", c.Diagnosis.Summary)
		fmt.Fprintf(&b, "  Evidence: [%s] %q\n", strings.Join(c.Diagnosis.EvidenceIDs, ", "), c.Diagnosis.EvidenceQuote)
	}

	if len(c.Receipts) > 0 {
		b.WriteString("\nCures:\n")
		for _, r := range c.Receipts {
			status := "refused"
			if r.Executed {
				status = fmt.Sprintf("executed (exit %d)", r.ExitCode)
				if r.RolledBack {
					status += ", rolled back"
				}
			}
			fmt.Fprintf(&b, "  - [%s] %s: %s (tier=%s)\n", r.ID, r.ActID, status, r.Decision.Tier)
			if r.Decision.Refusal != nil {
				fmt.Fprintf(&b, "    %s\n", r.Decision.Refusal.Error())
			}
			if r.UndoSummary != "" {
				fmt.Fprintf(&b, "    undo: %s\n", r.UndoSummary)
			}
			if r.VerifiedAfter != nil {
				fmt.Fprintf(&b, "    verify: healthy=%t (%s)\n", r.VerifiedAfter.Healthy, r.VerifiedAfter.Summary)
			}
		}
	}

	if c.Handoff != nil {
		b.WriteString("\nHand-off:\n")
		fmt.Fprintf(&b, "  Reason: %s\n", c.Handoff.Reason)
		if c.Handoff.BlockedBy != nil {
			fmt.Fprintf(&b, "  Block:  %s\n", c.Handoff.BlockedBy.Error())
		}
		for _, step := range c.Handoff.NextSteps {
			fmt.Fprintf(&b, "  Next:   %s\n", step)
		}
	}

	return b.String()
}
