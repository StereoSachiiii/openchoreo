// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package cost

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestJudgeRatchet(t *testing.T) {
	const budget uint64 = 100_000

	t.Run("new estimate within budget is always allowed", func(t *testing.T) {
		oldEst := TemplateEstimate{Verdict: VerdictOverBudget, TotalCost: 200_000}
		newEst := TemplateEstimate{Verdict: VerdictWithinBudget, TotalCost: 50_000}

		allowed, warn, viol := judgeRatchet("ComponentType", "my-comp", oldEst, newEst, budget)
		assert.True(t, allowed)
		assert.Empty(t, warn)
		assert.Empty(t, viol)
	})

	t.Run("improvement from Unknown to OverBudget on same path is allowed with warning", func(t *testing.T) {
		oldEst := TemplateEstimate{
			Verdict: VerdictUnknown,
			Resources: []ResourceEstimate{{
				ID:      "r",
				Verdict: VerdictUnknown,
				Expressions: []ExpressionEstimate{
					{FieldPath: "resources[r].a", Cost: 1_500_000, Verdict: VerdictUnknown},
				},
			}},
		}
		newEst := TemplateEstimate{
			Verdict:   VerdictOverBudget,
			TotalCost: 150_000,
			Resources: []ResourceEstimate{{
				ID:      "r",
				Verdict: VerdictOverBudget,
				Expressions: []ExpressionEstimate{
					{FieldPath: "resources[r].a", Cost: 150_000, Verdict: VerdictOverBudget},
				},
			}},
		}

		allowed, warn, viol := judgeRatchet("ComponentType", "my-comp", oldEst, newEst, 500_000)
		assert.True(t, allowed)
		assert.Contains(t, warn, "improved cost verdict from UNKNOWN to OVER BUDGET (allowed by ratchet)")
		assert.Empty(t, viol)
	})

	t.Run("retained over budget with non-increasing cost is allowed with warning", func(t *testing.T) {
		oldEst := TemplateEstimate{Verdict: VerdictOverBudget, TotalCost: 200_000}
		newEst := TemplateEstimate{Verdict: VerdictOverBudget, TotalCost: 180_000}

		allowed, warn, viol := judgeRatchet("ComponentType", "my-comp", oldEst, newEst, budget)
		assert.True(t, allowed)
		assert.Contains(t, warn, "retained cost verdict OVER BUDGET (cost 180000 <= old 200000; allowed by ratchet)")
		assert.Empty(t, viol)
	})

	t.Run("retained over budget with equal cost is allowed with warning", func(t *testing.T) {
		oldEst := TemplateEstimate{Verdict: VerdictOverBudget, TotalCost: 200_000}
		newEst := TemplateEstimate{Verdict: VerdictOverBudget, TotalCost: 200_000}

		allowed, warn, viol := judgeRatchet("ComponentType", "my-comp", oldEst, newEst, budget)
		assert.True(t, allowed)
		assert.Contains(t, warn, "retained cost verdict OVER BUDGET (cost 200000 <= old 200000; allowed by ratchet)")
		assert.Empty(t, viol)
	})

	t.Run("retained over budget with increased cost is rejected", func(t *testing.T) {
		oldEst := TemplateEstimate{Verdict: VerdictOverBudget, TotalCost: 200_000}
		newEst := TemplateEstimate{Verdict: VerdictOverBudget, TotalCost: 250_000}

		allowed, warn, viol := judgeRatchet("ComponentType", "my-comp", oldEst, newEst, budget)
		assert.False(t, allowed)
		assert.Empty(t, warn)
		assert.Contains(t, viol, "CEL cost ratchet violated: estimated cost 250000 exceeded budget 100000 (old baseline: 200000)")
	})

	t.Run("retained unknown verdict is allowed with warning", func(t *testing.T) {
		oldEst := TemplateEstimate{Verdict: VerdictUnknown}
		newEst := TemplateEstimate{Verdict: VerdictUnknown}

		allowed, warn, viol := judgeRatchet("ComponentType", "my-comp", oldEst, newEst, budget)
		assert.True(t, allowed)
		assert.Contains(t, warn, "retained cost verdict UNKNOWN (allowed by ratchet)")
		assert.Empty(t, viol)
	})

	t.Run("degradation to unknown is rejected", func(t *testing.T) {
		oldEst := TemplateEstimate{Verdict: VerdictWithinBudget, TotalCost: 50_000}
		newEst := TemplateEstimate{Verdict: VerdictUnknown}

		allowed, warn, viol := judgeRatchet("ComponentType", "my-comp", oldEst, newEst, budget)
		assert.False(t, allowed)
		assert.Empty(t, warn)
		assert.Contains(t, viol, "CEL cost ratchet violated: degraded from WITHIN BUDGET to UNKNOWN (unbounded collection or expression introduced)")
	})

	t.Run("degradation from within budget to over budget is rejected", func(t *testing.T) {
		oldEst := TemplateEstimate{Verdict: VerdictWithinBudget, TotalCost: 50_000}
		newEst := TemplateEstimate{Verdict: VerdictOverBudget, TotalCost: 150_000}

		allowed, warn, viol := judgeRatchet("ComponentType", "my-comp", oldEst, newEst, budget)
		assert.False(t, allowed)
		assert.Empty(t, warn)
		assert.Contains(t, viol, "CEL cost ratchet violated: estimated cost 150000 exceeded budget 100000 (old baseline: 50000)")
	})

	t.Run("cross-expression budget trading is rejected", func(t *testing.T) {
		oldEst := TemplateEstimate{
			Verdict:   VerdictOverBudget,
			TotalCost: 1_700_000,
			Resources: []ResourceEstimate{{
				ID: "r",
				Expressions: []ExpressionEstimate{
					{FieldPath: "resources[r].a", Cost: 1_200_000, Verdict: VerdictOverBudget},
					{FieldPath: "resources[r].b", Cost: 500_000, Verdict: VerdictWithinBudget},
				},
			}},
		}
		newEst := TemplateEstimate{
			Verdict:   VerdictOverBudget,
			TotalCost: 1_650_000, // Lower total, but b newly crossed per-expression limit
			Resources: []ResourceEstimate{{
				ID: "r",
				Expressions: []ExpressionEstimate{
					{FieldPath: "resources[r].a", Cost: 600_000, Verdict: VerdictWithinBudget},
					{FieldPath: "resources[r].b", Cost: 1_050_000, Verdict: VerdictOverBudget},
				},
			}},
		}

		allowed, _, viol := judgeRatchet("ComponentType", "trade-ct", oldEst, newEst, 5_000_000)
		assert.False(t, allowed)
		assert.Contains(t, viol, "resources[r].b")
	})

	t.Run("forEach expansion cap regression is rejected", func(t *testing.T) {
		oldEst := TemplateEstimate{
			Verdict:                VerdictOverBudget,
			TotalCost:              10_000,
			TotalForEachExpansions: 2750,
		}
		newEst := TemplateEstimate{
			Verdict:                VerdictOverBudget,
			TotalCost:              10_000,
			TotalForEachExpansions: 3000,
		}

		allowed, _, viol := judgeRatchet("ComponentType", "loop-ct", oldEst, newEst, 5_000_000)
		assert.False(t, allowed)
		assert.Contains(t, viol, "worst-case forEach expansions 3000 exceeded render cap 2500 (old baseline: 2750)")

		// Retaining or shrinking expansions is allowed.
		sameEst := oldEst
		allowed, warn, viol := judgeRatchet("ComponentType", "loop-ct", oldEst, sameEst, 5_000_000)
		assert.True(t, allowed)
		assert.NotEmpty(t, warn)
		assert.Empty(t, viol)
	})
}

func TestMixedOverBudgetAndUnknown_NoMaskingAndNoRatchetBypass(t *testing.T) {
	const budget uint64 = 5_000_000

	baseOld := TemplateEstimate{
		Verdict:   VerdictUnknown,
		TotalCost: 3_000_000,
		Resources: []ResourceEstimate{
			{
				ID:        "res-a",
				TotalCost: 1_500_000,
				Verdict:   VerdictOverBudget,
				Expressions: []ExpressionEstimate{
					{FieldPath: "resources[res-a].template.x", Expression: "parameters.a.map(x, x)", Cost: 1_500_000, Verdict: VerdictOverBudget},
				},
			},
			{
				ID:        "res-b",
				TotalCost: 1_500_000,
				Verdict:   VerdictUnknown,
				Expressions: []ExpressionEstimate{
					{FieldPath: "resources[res-b].template.y", Expression: "unknownVar", Cost: 1_500_000, Verdict: VerdictUnknown},
				},
			},
		},
	}

	t.Run("diagnostics surface both OverBudget on Resource A and Unknown on Resource B", func(t *testing.T) {
		diag := formatCostDiagnosticsWithSchema(DefaultCELCostLimit, budget, baseOld, SchemaPair{})
		assert.Contains(t, diag, `Resource "res-a" (resources[res-a].template.x)`)
		assert.Contains(t, diag, `Resource "res-b": expression "unknownVar" at resources[res-b].template.y evaluated as UNKNOWN`)
	})

	t.Run("UPDATE rejects when Resource A regresses (1.5M -> 2M) while Resource B stays Unknown", func(t *testing.T) {
		regressed := TemplateEstimate{
			Verdict:   VerdictUnknown,
			TotalCost: 3_500_000,
			Resources: []ResourceEstimate{
				{
					ID:        "res-a",
					TotalCost: 2_000_000,
					Verdict:   VerdictOverBudget,
					Expressions: []ExpressionEstimate{
						{FieldPath: "resources[res-a].template.x", Cost: 2_000_000, Verdict: VerdictOverBudget},
					},
				},
				baseOld.Resources[1],
			},
		}

		allowed, _, viol := judgeRatchet("ComponentType", "mixed-ct", baseOld, regressed, budget)
		assert.False(t, allowed)
		assert.Contains(t, viol, "resources[res-a].template.x")
		assert.Contains(t, viol, "regressed from 1500000 to 2000000")
	})

	t.Run("UPDATE rejects when a new OverBudget expression is added while Resource B stays Unknown", func(t *testing.T) {
		addedOver := TemplateEstimate{
			Verdict:   VerdictUnknown,
			TotalCost: 4_200_000,
			Resources: []ResourceEstimate{
				baseOld.Resources[0],
				baseOld.Resources[1],
				{
					ID:        "res-c",
					TotalCost: 1_200_000,
					Verdict:   VerdictOverBudget,
					Expressions: []ExpressionEstimate{
						{FieldPath: "resources[res-c].template.z", Cost: 1_200_000, Verdict: VerdictOverBudget},
					},
				},
			},
		}

		allowed, _, viol := judgeRatchet("ComponentType", "mixed-ct", baseOld, addedOver, budget)
		assert.False(t, allowed)
		assert.Contains(t, viol, "resources[res-c].template.z")
		assert.Contains(t, viol, "newly exceeded per-expression cost limit")
	})

	t.Run("UPDATE rejects when a new Unknown path is added while Resource B stays Unknown", func(t *testing.T) {
		addedUnknown := TemplateEstimate{
			Verdict:   VerdictUnknown,
			TotalCost: 4_500_000,
			Resources: []ResourceEstimate{
				baseOld.Resources[0],
				baseOld.Resources[1],
				{
					ID:        "res-c",
					TotalCost: 1_500_000,
					Verdict:   VerdictUnknown,
					Expressions: []ExpressionEstimate{
						{FieldPath: "resources[res-c].template.u", Cost: 1_500_000, Verdict: VerdictUnknown},
					},
				},
			},
		}

		allowed, _, viol := judgeRatchet("ComponentType", "mixed-ct", baseOld, addedUnknown, budget)
		assert.False(t, allowed)
		assert.Contains(t, viol, "resources[res-c].template.u")
		assert.Contains(t, viol, "introduced UNKNOWN cost bounds")
	})

	t.Run("UPDATE rejects when TotalCost pushes past budget while Resource B stays Unknown", func(t *testing.T) {
		pushedPastBudget := TemplateEstimate{
			Verdict:   VerdictUnknown,
			TotalCost: 5_500_000, // > budget (5M) and > old TotalCost (3M)
			Resources: []ResourceEstimate{
				baseOld.Resources[0],
				baseOld.Resources[1],
				{
					ID:        "res-c",
					TotalCost: 2_500_000,
					Verdict:   VerdictWithinBudget,
					Expressions: []ExpressionEstimate{
						{FieldPath: "resources[res-c].template.ok1", Cost: 900_000, Verdict: VerdictWithinBudget},
						{FieldPath: "resources[res-c].template.ok2", Cost: 900_000, Verdict: VerdictWithinBudget},
						{FieldPath: "resources[res-c].template.ok3", Cost: 700_000, Verdict: VerdictWithinBudget},
					},
				},
			},
		}

		allowed, _, viol := judgeRatchet("ComponentType", "mixed-ct", baseOld, pushedPastBudget, budget)
		assert.False(t, allowed)
		assert.Contains(t, viol, "estimated cost 5500000 exceeded budget 5000000 (old baseline: 3000000)")
	})
}
