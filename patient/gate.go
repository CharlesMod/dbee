package patient

import (
	"context"
	"fmt"
	"strings"

	"github.com/CharlesMod/DBee/doctor"
)

// PolicyGate is DBee's default standalone Gate.
// It mirrors a monotonic security-declaration tier model:
//   - TierFree: allowed autonomously.
//   - TierReversible: allowed autonomously when AllowReversible is true and no
//     suspicious signs (untrusted args, high touch, missing undo) raise it.
//   - TierConfirm: requires Confirm callback approval; fails closed if Confirm is nil.
//   - TierNever: unconditionally refused.
//
// Content or model prose can never lower a tier.
type PolicyGate struct {
	AllowReversible bool
	Confirm         func(ctx context.Context, decl doctor.Declaration) (bool, error)
	DenyActs        map[string]string
}

// Check evaluates decl and returns an auditable Decision with actionable refusals.
func (g *PolicyGate) Check(ctx context.Context, decl doctor.Declaration) doctor.Decision {
	tier := doctor.MaxTier(decl.Act.Tier, decl.RequestedTier)

	if reason, denied := g.DenyActs[decl.Act.ID]; denied {
		if reason == "" {
			reason = fmt.Sprintf("act %q is explicitly denied by local policy", decl.Act.ID)
		}
		return doctor.Decision{
			Allowed: false,
			Tier:    doctor.TierNever,
			Refusal: &doctor.Refusal{
				Rule:  "policy.deny_act",
				Why:   reason,
				Lifts: "remove the act from PolicyGate.DenyActs or perform it manually",
			},
		}
	}

	if tier == doctor.TierNever {
		return doctor.Decision{
			Allowed: false,
			Tier:    doctor.TierNever,
			Refusal: &doctor.Refusal{
				Rule:  "policy.never",
				Why:   fmt.Sprintf("act %q is classified as tier never", decl.Act.ID),
				Lifts: "cannot be lifted automatically; run manually if intended",
			},
		}
	}

	var signs []string
	if decl.HighTouch {
		tier = doctor.MaxTier(tier, doctor.TierConfirm)
		signs = append(signs, "high-touch target")
	}
	if len(decl.OutsideArgs) > 0 && tier != doctor.TierFree {
		tier = doctor.MaxTier(tier, doctor.TierConfirm)
		signs = append(signs, "untrusted argument source: "+strings.Join(decl.OutsideArgs, ", "))
	}
	if tier == doctor.TierReversible && !decl.Reversible {
		tier = doctor.TierConfirm
		signs = append(signs, "act declares no reversible undo")
	}

	switch tier {
	case doctor.TierFree:
		return doctor.Decision{
			Allowed: true,
			Tier:    doctor.TierFree,
			Notes:   "read-only look allowed",
		}

	case doctor.TierReversible:
		if !g.AllowReversible {
			return doctor.Decision{
				Allowed: false,
				Tier:    doctor.TierReversible,
				Refusal: &doctor.Refusal{
					Rule:  "policy.reversible_disabled",
					Why:   fmt.Sprintf("autonomous reversible cures are disabled for act %q", decl.Act.ID),
					Lifts: "enable autonomous reversible cures (remove --dry-run) or run the cure manually",
				},
			}
		}
		return doctor.Decision{
			Allowed: true,
			Tier:    doctor.TierReversible,
			Notes:   "clean reversible cure allowed within policy",
		}

	case doctor.TierConfirm:
		why := fmt.Sprintf("act %q requires operator confirmation", decl.Act.ID)
		if len(signs) > 0 {
			why += " (" + strings.Join(signs, "; ") + ")"
		}
		if g.Confirm == nil {
			return doctor.Decision{
				Allowed: false,
				Tier:    doctor.TierConfirm,
				Refusal: &doctor.Refusal{
					Rule:  "policy.confirm_required",
					Why:   why,
					Lifts: "obtain interactive operator confirmation or run the action manually",
				},
			}
		}
		ok, err := g.Confirm(ctx, decl)
		if err != nil || !ok {
			if err != nil {
				why = fmt.Sprintf("%s: confirmation error: %v", why, err)
			}
			return doctor.Decision{
				Allowed: false,
				Tier:    doctor.TierConfirm,
				Refusal: &doctor.Refusal{
					Rule:  "policy.confirm_denied",
					Why:   why,
					Lifts: "operator approval over this security declaration",
				},
			}
		}
		return doctor.Decision{
			Allowed: true,
			Tier:    doctor.TierConfirm,
			Notes:   "approved by operator confirmation",
		}

	default:
		return doctor.Decision{
			Allowed: false,
			Tier:    doctor.TierNever,
			Refusal: &doctor.Refusal{
				Rule:  "policy.unknown_tier",
				Why:   fmt.Sprintf("unknown tier %q; failing closed", tier),
				Lifts: "declare a valid tier on the act specification",
			},
		}
	}
}
