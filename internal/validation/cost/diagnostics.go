// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package cost

import (
	"fmt"
	"sort"
	"strings"

	"github.com/google/cel-go/cel"
	celast "github.com/google/cel-go/common/ast"
	apiextschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"

	"github.com/openchoreo/openchoreo/internal/limits"
	"github.com/openchoreo/openchoreo/internal/template"
)

var diagEnv, _ = cel.NewEnv(template.BaseCELExtensions()...)

// missingSchemaBound represents a detected OpenAPI schema limit missing from an author's spec.
type missingSchemaBound struct {
	// fieldPath is the normalized property path, such as "parameters.tags" or "parameters.items[]".
	fieldPath string
	// missingLimit is the type of limit missing from the schema ("maxItems", "maxLength", or "maxProperties").
	missingLimit string
	// assumedValue is the fallback ceiling assumed by the CEL cost estimator.
	assumedValue uint64
	// remediation is the actionable YAML snippet suggested to the user.
	remediation string
}

// inspectMissingBounds walks the AST of an offending CEL expression and checks the OpenAPI schema
// for missing maxItems, maxLength, or maxProperties.
func inspectMissingBounds(
	expr celast.Expr,
	paramSchema, envConfigSchema *apiextschema.Structural,
) []missingSchemaBound {
	if expr == nil {
		return nil
	}

	var missing []missingSchemaBound
	seen := make(map[string]bool)

	// Collect full attribute paths like ["parameters", "items"] or ["parameters", "tags"]
	visitor := celast.NewExprVisitor(func(e celast.Expr) {
		path := extractPathFromExpr(e)
		if len(path) == 0 {
			return
		}
		rootName := path[0]
		var rootSchema *apiextschema.Structural
		var yamlPrefix string
		switch rootName {
		case "parameters":
			rootSchema = paramSchema
			yamlPrefix = "spec.parameters.openAPIV3Schema"
		case "environmentConfigs":
			rootSchema = envConfigSchema
			yamlPrefix = "spec.environmentConfigs.openAPIV3Schema"
		default:
			return
		}

		if rootSchema == nil {
			return
		}

		// Walk through path segments looking for schemas and check their bounds
		segments := path[1:]
		current := rootSchema
		yamlPath := yamlPrefix
		fieldPath := rootName

		for _, seg := range segments {
			if current == nil {
				break
			}
			if len(current.Properties) > 0 {
				if prop, ok := current.Properties[seg]; ok {
					current = &prop
					yamlPath += ".properties." + seg
					fieldPath += "." + seg
				} else {
					break
				}
			} else {
				break
			}

			// Check current node bounds
			hasMissingMaxItems := checkNodeBounds(current, fieldPath, yamlPath, &missing, seen)

			// If current is array, check its items schema as well.
			// However, if the array itself is already unbounded (missing maxItems), the O(N) array size
			// is the primary cause of budget failure. Avoid spamming child scalar bounds (maxLength)
			// unless the parent array is either already bounded by maxItems or explicitly demands items bounds.
			if current.Generic.Type == schemaTypeArray && current.Items != nil {
				if !hasMissingMaxItems {
					itemFieldPath := fieldPath + "[]"
					itemYamlPath := yamlPath + ".items"
					checkNodeBounds(current.Items, itemFieldPath, itemYamlPath, &missing, seen)
				}
			}
		}
	})

	celast.PostOrderVisit(expr, visitor)
	return missing
}

func checkNodeBounds(
	node *apiextschema.Structural,
	fieldPath, yamlPath string,
	missing *[]missingSchemaBound,
	seen map[string]bool,
) bool {
	if node == nil {
		return false
	}

	missingFound := false

	// 1. Array missing maxItems
	if node.Generic.Type == schemaTypeArray || node.Items != nil {
		if node.ValueValidation == nil || node.ValueValidation.MaxItems == nil {
			missingFound = true
			key := fieldPath + ":maxItems"
			if !seen[key] {
				seen[key] = true
				*missing = append(*missing, missingSchemaBound{
					fieldPath:    fieldPath,
					missingLimit: "maxItems",
					assumedValue: maxItemsInObject(minItemSize(node, nil)),
					remediation:  fmt.Sprintf("Add a limit under %s, for example:\n        maxItems: 50", yamlPath),
				})
			}
		}
	}

	// 2. String missing maxLength
	if node.Generic.Type == "string" {
		if node.ValueValidation == nil || (node.ValueValidation.MaxLength == nil && len(node.ValueValidation.Enum) == 0) {
			missingFound = true
			key := fieldPath + ":maxLength"
			if !seen[key] {
				seen[key] = true
				*missing = append(*missing, missingSchemaBound{
					fieldPath:    fieldPath,
					missingLimit: "maxLength",
					assumedValue: DefaultMaxLength,
					remediation:  fmt.Sprintf("Add a limit under %s, for example:\n        maxLength: 100", yamlPath),
				})
			}
		}
	}

	// 3. Object / Map missing maxProperties
	if node.Generic.Type == "object" && node.AdditionalProperties != nil {
		if node.ValueValidation == nil || node.ValueValidation.MaxProperties == nil {
			missingFound = true
			key := fieldPath + ":maxProperties"
			if !seen[key] {
				seen[key] = true
				*missing = append(*missing, missingSchemaBound{
					fieldPath:    fieldPath,
					missingLimit: "maxProperties",
					assumedValue: DefaultMaxProperties,
					remediation:  fmt.Sprintf("Add a limit under %s, for example:\n        maxProperties: 20", yamlPath),
				})
			}
		}
	}

	return missingFound
}

// extractPathFromExpr walks backwards from a Select node to its root Ident.
func extractPathFromExpr(e celast.Expr) []string {
	if e == nil {
		return nil
	}
	var path []string
	curr := e
	for {
		if curr.Kind() == celast.SelectKind {
			sel := curr.AsSelect()
			path = append([]string{sel.FieldName()}, path...)
			curr = sel.Operand()
		} else if curr.Kind() == celast.IdentKind {
			ident := curr.AsIdent()
			path = append([]string{ident}, path...)
			return path
		} else {
			return nil
		}
	}
}

func formatCostDiagnosticsWithSchema(
	exprLimit, budget uint64,
	estimate TemplateEstimate,
	schemas SchemaPair,
) string {
	if exprLimit == 0 {
		exprLimit = DefaultCELCostLimit
	}
	if budget == 0 {
		budget = limits.ReconcileBudget(exprLimit)
	}

	details, missingBounds := collectExpressionViolations(exprLimit, estimate, schemas)

	if estimate.TotalForEachExpansions > MaxForEachItemsPerRender {
		details = append(details, fmt.Sprintf(
			"  * Template worst-case forEach expansions (%d) exceeded render cap (%d); reduce maxItems or split across templates",
			estimate.TotalForEachExpansions, MaxForEachItemsPerRender,
		))
	}

	// If no individual expression or render-cap violation was found but the cumulative total exceeds budget,
	// list the top expressions contributing to the cumulative spend.
	if len(details) == 0 && estimate.TotalCost > budget {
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

// collectExpressionViolations inspects expressions across all resources for budget or unknown violations.
// Both OVER BUDGET and UNKNOWN expressions are collected so one never masks the other.
func collectExpressionViolations(
	exprLimit uint64,
	estimate TemplateEstimate,
	schemas SchemaPair,
) (details []string, missingBounds []missingSchemaBound) {
	seenMissing := make(map[string]bool)
	if exprLimit == 0 {
		exprLimit = DefaultCELCostLimit
	}
	paramSchema := schemas.Parameters
	envConfigSchema := schemas.EnvironmentConfigs

	for _, res := range estimate.Resources {
		if res.Verdict == VerdictWithinBudget {
			continue
		}
		if res.LoopBound > MaxForEachItemsPerLoop {
			details = append(details, fmt.Sprintf(
				"  * Resource %q: forEach loop has no maxItems/maxProperties bound (assumed %d iterations / per-loop cap %d); declare maxItems <= %d in openAPIV3Schema",
				res.ID, res.LoopBound, MaxForEachItemsPerLoop, MaxForEachItemsPerLoop,
			))
		}
		for _, expr := range res.Expressions {
			if expr.Verdict == VerdictUnknown {
				hint := "ensure input collections have explicit maxItems or maxLength defined in openAPIV3Schema"
				if strings.Contains(expr.Expression, "parameters.") {
					hint = "add 'maxItems' to array parameters in spec.parameters.openAPIV3Schema so CEL static cost can be bounded"
				}
				details = append(details, fmt.Sprintf("  * Resource %q: expression %q at %s evaluated as UNKNOWN (%s)",
					res.ID, expr.Expression, expr.FieldPath, hint))
			} else if expr.Verdict == VerdictOverBudget || expr.Cost > exprLimit {
				reason := "cost exceeded single expression limit; simplify nested comprehensions or reduce collection bounds"
				fix := "reduce maxItems in openAPIV3Schema or split logic across separate resources"
				if strings.Contains(expr.Expression, ".map(") && (strings.Contains(expr.Expression, ".filter(") || strings.Count(expr.Expression, ".map(") > 1) {
					reason = "nested loops over collections"
					fix = "set maxLength on elements, lower maxItems in openAPIV3Schema, or avoid nesting loops over the same field"
				}
				details = append(details, fmt.Sprintf("  * Resource %q (%s): expression %q cost %d / limit %d: %s. Fix: %s",
					res.ID, expr.FieldPath, expr.Expression, expr.Cost, exprLimit, reason, fix))
			}

			// Parse AST and detect missing OpenAPI schema constraints
			if (paramSchema != nil || envConfigSchema != nil) && diagEnv != nil {
				exprsToInspect := []string{expr.Expression}
				if matches, err := template.FindCELExpressions(expr.Expression); err == nil && len(matches) > 0 {
					exprsToInspect = make([]string, 0, len(matches))
					for _, m := range matches {
						exprsToInspect = append(exprsToInspect, m.InnerExpr)
					}
				}
				for _, rawCEL := range exprsToInspect {
					clean := UnwrapCEL(rawCEL)
					if parsed, issues := diagEnv.Parse(clean); issues == nil || issues.Err() == nil {
						for _, mb := range inspectMissingBounds(parsed.NativeRep().Expr(), paramSchema, envConfigSchema) {
							key := mb.fieldPath + ":" + mb.missingLimit
							if !seenMissing[key] {
								seenMissing[key] = true
								missingBounds = append(missingBounds, mb)
							}
						}
					}
				}
			}
		}
	}

	return details, missingBounds
}

type exprCostContribution struct {
	resID     string
	expr      string
	fieldPath string
	rawCost   uint64
	loopBound uint64
	totalCost uint64
}

func isUnloopedFieldPath(fieldPath string) bool {
	return strings.HasSuffix(fieldPath, ".forEach") ||
		strings.HasSuffix(fieldPath, ".includeWhen") ||
		strings.HasSuffix(fieldPath, ".when")
}

// formatCumulativeContributors formats top-N expressions that contribute to a cumulative template budget breach.
func formatCumulativeContributors(estimate TemplateEstimate, topN int) []string {
	var contribs []exprCostContribution
	for _, res := range estimate.Resources {
		for _, expr := range res.Expressions {
			if expr.Cost == 0 {
				continue
			}
			mult := uint64(1)
			if res.LoopBound > 1 && !isUnloopedFieldPath(expr.FieldPath) {
				mult = res.LoopBound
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
		return contribs[i].totalCost > contribs[j].totalCost
	})

	var lines []string
	lines = append(lines, "  No single expression exceeded the individual budget ceiling, but cumulative template render cost exceeded the budget.")
	lines = append(lines, "  Top contributing expressions to the cumulative cost:")

	limit := min(topN, len(contribs))
	for i := 0; i < limit; i++ {
		c := contribs[i]
		if c.loopBound > 1 {
			lines = append(lines, fmt.Sprintf("  * Resource %q: expression %q at %s (cost: %d × %d iterations = %d)",
				c.resID, c.expr, c.fieldPath, c.rawCost, c.loopBound, c.totalCost))
		} else {
			lines = append(lines, fmt.Sprintf("  * Resource %q: expression %q at %s (cost: %d)",
				c.resID, c.expr, c.fieldPath, c.rawCost))
		}
	}
	lines = append(lines, "  Remediation: reduce declared maxItems on collections or simplify comprehensions across these resources.")
	return lines
}

// formatMissingBounds formats actionable remediation blocks for missing OpenAPI schema bounds.
func formatMissingBounds(missingBounds []missingSchemaBound) string {
	lines := make([]string, 0, 1+len(missingBounds))
	lines = append(lines, "Missing OpenAPI Schema Constraints Detected:")
	for _, mb := range missingBounds {
		var assumedDesc string
		switch mb.missingLimit {
		case "maxItems":
			assumedDesc = fmt.Sprintf("%d items", mb.assumedValue)
		case "maxLength":
			assumedDesc = fmt.Sprintf("%d characters", mb.assumedValue)
		case "maxProperties":
			assumedDesc = fmt.Sprintf("%d properties", mb.assumedValue)
		}
		lines = append(lines, fmt.Sprintf("• Field %q: missing %s (assumed %s)\n  %s",
			mb.fieldPath, mb.missingLimit, assumedDesc, mb.remediation))
	}
	return strings.Join(lines, "\n")
}
