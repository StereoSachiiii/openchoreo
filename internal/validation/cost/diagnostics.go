// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package cost

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
)

// formatUint formats a uint64 with comma thousands separators, such as 5000000 as "5,000,000",
// or returns "unbounded" for math.MaxUint64.
func formatUint(n uint64) string {
	if n == math.MaxUint64 {
		return "unbounded"
	}
	s := strconv.FormatUint(n, 10)
	if len(s) <= 3 {
		return s
	}
	var b strings.Builder
	rem := len(s) % 3
	if rem > 0 {
		b.WriteString(s[:rem])
	}
	for i := rem; i < len(s); i += 3 {
		if b.Len() > 0 {
			b.WriteByte(',')
		}
		b.WriteString(s[i : i+3])
	}
	return b.String()
}

// formatCostDiagnostics formats diagnostic messages for over-budget cost estimates.
func formatCostDiagnostics(estimate TemplateEstimate) string {
	details, missingBounds := collectExpressionViolations(estimate)

	// When no single expression or render cap failed but the total exceeded budget,
	// list the top contributing expressions.
	if len(details) == 0 && hasViolationKind(estimate.Violations, ViolationKindTotalBudget) {
		details = formatCumulativeContributors(estimate, 5)
	}

	if len(details) == 0 {
		return ""
	}

	msg := "Violations & Remediation Guidance:\n" + strings.Join(details, "\n")
	if len(missingBounds) > 0 {
		msg += "\n\n" + formatMissingBounds(missingBounds)
	}
	return msg
}

func hasViolationKind(violations []Violation, kind ViolationKind) bool {
	for _, v := range violations {
		if v.Kind == kind {
			return true
		}
	}
	return false
}

// collectExpressionViolations formats diagnostic lines from estimate.Violations
// and collects missing OpenAPI schema bounds from violating expressions.
func collectExpressionViolations(
	estimate TemplateEstimate,
) (details []string, missingBounds []MissingBound) {
	seenMissing := make(map[string]bool)

	for _, v := range estimate.Violations {
		switch v.Kind {
		case ViolationKindRenderCap:
			msg := fmt.Sprintf(
				"  * Template worst-case forEach expansions (%s) exceeded render cap (%s)",
				formatUint(v.Actual), formatUint(v.Limit),
			)
			if contributors := formatTopLoopedResources(estimate.Resources, 5); contributors != "" {
				msg += fmt.Sprintf(" across %s", contributors)
			}
			hint := "reduce maxItems/maxProperties in openAPIV3Schema across template resources"
			if v.Actual == math.MaxUint64 && len(v.MissingBounds) == 0 && !hasSchemaRootRef(v.Expression) {
				hint = "platform field has no static size bound; avoid iterating it in forEach or comprehensions"
			}
			details = append(details, msg+"; "+hint)
		case ViolationKindPatchCap:
			details = append(details, fmt.Sprintf(
				"  * Template worst-case patch operations (%s) exceeded patch limit (%s); reduce patch operations or forEach bounds across spec.patches",
				formatUint(v.Actual), formatUint(v.Limit),
			))
		case ViolationKindExprOverBudget:
			details = append(details, fmt.Sprintf(
				"  * Resource %q (%s): expression %q cost %s / limit %s: %s",
				v.ResourceID, v.FieldPath, v.Expression, formatUint(v.Actual), formatUint(v.Limit),
				formatOverBudgetHint(v.Expression, v.Actual == math.MaxUint64, len(v.MissingBounds) > 0)))
		}
		for _, mb := range v.MissingBounds {
			key := mb.FieldPath + ":" + mb.MissingLimit
			if !seenMissing[key] {
				seenMissing[key] = true
				missingBounds = append(missingBounds, mb)
			}
		}
	}

	return details, suppressRedundantChildBounds(missingBounds)
}

// suppressRedundantChildBounds drops element maxLength hints such as "parameters.items[]"
// when the parent collection "parameters.items" already lacks maxItems or maxProperties.
func suppressRedundantChildBounds(bounds []MissingBound) []MissingBound {
	if len(bounds) < 2 {
		return bounds
	}
	unboundedParents := make(map[string]bool)
	for _, mb := range bounds {
		if mb.MissingLimit == "maxItems" || mb.MissingLimit == "maxProperties" {
			unboundedParents[mb.FieldPath] = true
		}
	}
	filtered := make([]MissingBound, 0, len(bounds))
	for _, mb := range bounds {
		if mb.MissingLimit == "maxLength" && strings.HasSuffix(mb.FieldPath, "[]") {
			parent := strings.TrimSuffix(mb.FieldPath, "[]")
			if unboundedParents[parent] {
				continue
			}
		}
		filtered = append(filtered, mb)
	}
	return filtered
}

func hasSchemaRootRef(expr string) bool {
	for _, root := range []string{rootParameters, rootEnvironmentConfigs} {
		if strings.Contains(expr, root+".") ||
			strings.Contains(expr, root+"[") ||
			strings.Contains(expr, root+")") {
			return true
		}
	}
	return false
}

func formatOverBudgetHint(expr string, unbounded, hasMissingBounds bool) string {
	if unbounded && !hasMissingBounds && strings.Contains(expr, "oc_merge(") {
		return "oc_merge requires statically typed, bounded maps; avoid passing dyn() or non-map arguments"
	}
	if unbounded && !hasMissingBounds && !hasSchemaRootRef(expr) {
		return "platform field has no static size bound; avoid iterating it in forEach or comprehensions"
	}
	return "exceeds single-expression limit; reduce collection bounds (maxItems/maxProperties) in openAPIV3Schema or simplify the expression"
}

func collectLoopedResources(resources []ResourceEstimate) []ResourceEstimate {
	var looped []ResourceEstimate
	for _, r := range resources {
		if r.HasLoop && r.LoopBound > 0 {
			looped = append(looped, r)
		}
	}
	sort.Slice(looped, func(i, j int) bool {
		if looped[i].LoopBound != looped[j].LoopBound {
			return looped[i].LoopBound > looped[j].LoopBound
		}
		return looped[i].ID < looped[j].ID
	})
	return looped
}

func formatTopLoopedResources(resources []ResourceEstimate, topN int) string {
	looped := collectLoopedResources(resources)
	if len(looped) == 0 {
		return ""
	}
	limit := min(topN, len(looped))
	parts := make([]string, 0, limit)
	for i := 0; i < limit; i++ {
		parts = append(parts, fmt.Sprintf("%s (%s)", looped[i].ID, formatUint(looped[i].LoopBound)))
	}
	if len(looped) > limit {
		return fmt.Sprintf("%s (+%d more)", strings.Join(parts, ", "), len(looped)-limit)
	}
	return strings.Join(parts, ", ")
}

type exprCostContribution struct {
	resID     string
	expr      string
	fieldPath string
	rawCost   uint64
	loopBound uint64
	totalCost uint64
}

// formatCumulativeContributors formats the topN expressions contributing to a cumulative budget breach.
func formatCumulativeContributors(estimate TemplateEstimate, topN int) []string {
	var contribs []exprCostContribution
	for _, res := range estimate.Resources {
		for _, expr := range res.Expressions {
			if expr.Cost == 0 {
				continue
			}
			mult := uint64(1)
			if res.HasLoop && !expr.Unlooped {
				mult = res.LoopBound
			}
			if mult == 0 {
				continue
			}
			contribs = append(contribs, exprCostContribution{
				resID:     res.ID,
				expr:      expr.Expression,
				fieldPath: expr.FieldPath,
				rawCost:   expr.Cost,
				loopBound: mult,
				totalCost: satMul(expr.Cost, mult),
			})
		}
	}

	sort.Slice(contribs, func(i, j int) bool {
		if contribs[i].totalCost != contribs[j].totalCost {
			return contribs[i].totalCost > contribs[j].totalCost
		}
		if contribs[i].resID != contribs[j].resID {
			return contribs[i].resID < contribs[j].resID
		}
		return contribs[i].fieldPath < contribs[j].fieldPath
	})

	var lines []string
	lines = append(lines, "  No single expression exceeded the individual budget ceiling, but cumulative template render cost exceeded the budget.")
	lines = append(lines, "  Top contributing expressions to the cumulative cost:")

	limit := min(topN, len(contribs))
	for i := 0; i < limit; i++ {
		c := contribs[i]
		if c.loopBound > 1 {
			lines = append(lines, fmt.Sprintf("  * Resource %q: expression %q at %s (cost: %s × %s iterations = %s)",
				c.resID, c.expr, c.fieldPath, formatUint(c.rawCost), formatUint(c.loopBound), formatUint(c.totalCost)))
		} else {
			lines = append(lines, fmt.Sprintf("  * Resource %q: expression %q at %s (cost: %s)",
				c.resID, c.expr, c.fieldPath, formatUint(c.rawCost)))
		}
	}
	lines = append(lines, "  Remediation: reduce declared maxItems on collections or simplify comprehensions across these resources.")
	return lines
}

// formatMissingBounds formats remediation instructions for missing OpenAPI schema bounds.
func formatMissingBounds(missingBounds []MissingBound) string {
	lines := make([]string, 0, 1+len(missingBounds))
	lines = append(lines, "Missing OpenAPI Schema Constraints Detected:")
	for _, mb := range missingBounds {
		var assumedDesc string
		switch mb.MissingLimit {
		case "maxItems":
			assumedDesc = fmt.Sprintf("%s items", formatUint(mb.AssumedValue))
		case "maxLength":
			assumedDesc = fmt.Sprintf("%s characters", formatUint(mb.AssumedValue))
		case "maxProperties":
			assumedDesc = fmt.Sprintf("%s properties", formatUint(mb.AssumedValue))
		}
		lines = append(lines, fmt.Sprintf("• Field %q: missing %s (assumed %s)\n  %s",
			mb.FieldPath, mb.MissingLimit, assumedDesc, mb.Remediation))
	}
	return strings.Join(lines, "\n")
}
