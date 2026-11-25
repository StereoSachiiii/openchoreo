// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package cost

import (
	"fmt"
)

// judgeRatchet evaluates whether an update from oldEst to newEst satisfies the non-increasing cost ratchet.
//
// If newEst is within budget it is always allowed. Otherwise, UPDATE is rejected if any of four
// invariants regress:
//  1. No new UNKNOWN paths: every expression with VerdictUnknown in newEst must have been VerdictUnknown in oldEst.
//  2. No new or regressing OVER BUDGET paths: every expression with VerdictOverBudget in newEst must have existed
//     in oldEst with either old.Verdict == VerdictUnknown (improving from unknown to known on that same path)
//     or new.Cost <= old.Cost.
//  3. No cumulative budget regression: if newEst.TotalCost > budget and newEst.TotalCost > oldEst.TotalCost -> reject.
//  4. No forEach expansion cap regression: if newEst.TotalForEachExpansions > MaxForEachItemsPerRender and
//     newEst.TotalForEachExpansions > oldEst.TotalForEachExpansions -> reject.
func judgeRatchet(kind, name string, oldEst, newEst TemplateEstimate, budget uint64) (allowed bool, warningMsg string, violationMsg string) {
	if newEst.Verdict == VerdictWithinBudget {
		return true, "", ""
	}
	if reason := findRatchetViolation(oldEst, newEst, budget); reason != "" {
		return false, "", fmt.Sprintf("%s %q CEL cost ratchet violated: %s", kind, name, reason)
	}
	return true, formatRatchetWarning(kind, name, oldEst, newEst), ""
}

func findRatchetViolation(oldEst, newEst TemplateEstimate, budget uint64) string {
	oldByPath := indexExpressionsByPath(oldEst)
	for _, r := range newEst.Resources {
		for _, expr := range r.Expressions {
			if reason := checkExprRegression(oldByPath, expr); reason != "" {
				return reason
			}
		}
	}

	// Reject template-level degradation to UNKNOWN when not already caught by an expression path
	// (e.g. an unresolvable forEach loop bound on a resource or a template without expression entries).
	if newEst.Verdict == VerdictUnknown && oldEst.Verdict != VerdictUnknown {
		return fmt.Sprintf("degraded from %s to %s (unbounded collection or expression introduced)", oldEst.Verdict, newEst.Verdict)
	}
	if newEst.TotalCost > budget && newEst.TotalCost > oldEst.TotalCost {
		return fmt.Sprintf("estimated cost %d exceeded budget %d (old baseline: %d)", newEst.TotalCost, budget, oldEst.TotalCost)
	}
	if newEst.TotalForEachExpansions > MaxForEachItemsPerRender && newEst.TotalForEachExpansions > oldEst.TotalForEachExpansions {
		return fmt.Sprintf("worst-case forEach expansions %d exceeded render cap %d (old baseline: %d)",
			newEst.TotalForEachExpansions, MaxForEachItemsPerRender, oldEst.TotalForEachExpansions)
	}
	return ""
}

func checkExprRegression(oldByPath map[string]ExpressionEstimate, expr ExpressionEstimate) string {
	oldExpr, existed := oldByPath[expr.FieldPath]
	switch expr.Verdict {
	case VerdictUnknown:
		if !existed || oldExpr.Verdict != VerdictUnknown {
			return fmt.Sprintf("expression at %s introduced UNKNOWN cost bounds", expr.FieldPath)
		}
	case VerdictOverBudget:
		if !existed || oldExpr.Verdict == VerdictWithinBudget {
			return fmt.Sprintf("expression at %s newly exceeded per-expression cost limit (cost %d)", expr.FieldPath, expr.Cost)
		}
		if oldExpr.Verdict == VerdictOverBudget && expr.Cost > oldExpr.Cost {
			return fmt.Sprintf("expression at %s regressed from %d to %d", expr.FieldPath, oldExpr.Cost, expr.Cost)
		}
	}
	return ""
}

func formatRatchetWarning(kind, name string, oldEst, newEst TemplateEstimate) string {
	if oldEst.Verdict == VerdictUnknown && newEst.Verdict == VerdictOverBudget {
		return fmt.Sprintf("%s %q improved cost verdict from %s to %s (allowed by ratchet)",
			kind, name, oldEst.Verdict, newEst.Verdict)
	}
	if newEst.Verdict == VerdictOverBudget {
		return fmt.Sprintf("%s %q retained cost verdict %s (cost %d <= old %d; allowed by ratchet)",
			kind, name, newEst.Verdict, newEst.TotalCost, oldEst.TotalCost)
	}
	return fmt.Sprintf("%s %q retained cost verdict %s (allowed by ratchet)",
		kind, name, newEst.Verdict)
}

// indexExpressionsByPath maps each FieldPath to its worst ExpressionEstimate in est
// (VerdictUnknown > VerdictOverBudget > VerdictWithinBudget, highest Cost on ties).
func indexExpressionsByPath(est TemplateEstimate) map[string]ExpressionEstimate {
	byPath := make(map[string]ExpressionEstimate)
	for _, r := range est.Resources {
		for _, expr := range r.Expressions {
			prev, exists := byPath[expr.FieldPath]
			if !exists || isWorseExpression(expr, prev) {
				byPath[expr.FieldPath] = expr
			}
		}
	}
	return byPath
}

func isWorseExpression(candidate, current ExpressionEstimate) bool {
	if verdictSeverity(candidate.Verdict) != verdictSeverity(current.Verdict) {
		return verdictSeverity(candidate.Verdict) > verdictSeverity(current.Verdict)
	}
	return candidate.Cost > current.Cost
}

func verdictSeverity(v Verdict) int {
	switch v {
	case VerdictUnknown:
		return 2
	case VerdictOverBudget:
		return 1
	default:
		return 0
	}
}
