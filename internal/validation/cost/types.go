// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

// Package cost implements static and runtime CEL cost evaluation, bounds checking, and ratchets.
package cost

import (
	"time"

	"github.com/openchoreo/openchoreo/internal/limits"
)

// Option configures a SpecEstimator or WebhookCostChecker.
type Option func(*budgetConfig)

// WithBudget sets the cumulative render budget. Zero means "derive from the expression limit"
// (limits.ReconcileBudget).
func WithBudget(budget uint64) Option {
	return func(c *budgetConfig) { c.budget = budget }
}

// WithExpressionLimit sets the per-expression cost ceiling. Zero means DefaultCELExpressionLimit.
func WithExpressionLimit(limit uint64) Option {
	return func(c *budgetConfig) { c.expressionLimit = limit }
}

// WithBudgetFactor sets the multiplier scaling expressionLimit into the render budget.
// Zero means DefaultCELBudgetFactor.
func WithBudgetFactor(factor uint64) Option {
	return func(c *budgetConfig) { c.budgetFactor = factor }
}

// WithForEachLimit sets the cumulative forEach expansion cap per render.
// Zero means DefaultCELForEachLimit.
func WithForEachLimit(limit uint64) Option {
	return func(c *budgetConfig) { c.forEachLimit = limit }
}

// WithPatchLimit sets the cumulative trait patch operations cap per render.
// Zero means DefaultCELPatchLimit.
func WithPatchLimit(limit uint64) Option {
	return func(c *budgetConfig) { c.patchLimit = limit }
}

// WithListsRangeLimit sets the maximum slice size allowed in CEL lists.range().
// Zero or negative means DefaultCELListsRangeLimit.
func WithListsRangeLimit(limit int64) Option {
	return func(c *budgetConfig) { c.listsRangeLimit = limit }
}

// WithLimits applies the static CEL execution limits (expression limit, budget factor, forEach limit, patch limit, listsRange limit) from cfg.
func WithLimits(cfg limits.CELExecutionLimits) Option {
	return func(c *budgetConfig) {
		c.expressionLimit = cfg.ExpressionLimit
		c.budgetFactor = cfg.BudgetFactor
		c.forEachLimit = cfg.ForEachLimit
		c.patchLimit = cfg.PatchLimit
		c.listsRangeLimit = cfg.ListsRangeLimit
	}
}

// WithMode sets the webhook enforcement mode (off, warn, or enforce).
// Empty mode defaults to ModeWarn.
func WithMode(mode Mode) Option {
	return func(c *budgetConfig) { c.mode = mode }
}

// WithTimeout sets the watchdog execution deadline for webhook cost evaluation.
// Zero means DefaultCostTimeout (2s).
func WithTimeout(timeout time.Duration) Option {
	return func(c *budgetConfig) { c.timeout = timeout }
}

// budgetConfig holds the resolved ceilings and webhook checker settings.
type budgetConfig struct {
	expressionLimit uint64
	budgetFactor    uint64
	budget          uint64
	forEachLimit    uint64
	patchLimit      uint64
	listsRangeLimit int64
	mode            Mode
	timeout         time.Duration
}

// resolveBudgetConfig applies opts and fills in defaults:
//   - expressionLimit defaults to DefaultCELExpressionLimit;
//   - budgetFactor defaults to DefaultCELBudgetFactor;
//   - budget defaults to limits.ReconcileBudget(expressionLimit, budgetFactor);
//   - forEachLimit defaults to DefaultCELForEachLimit.
func resolveBudgetConfig(opts []Option) budgetConfig {
	var c budgetConfig
	for _, opt := range opts {
		opt(&c)
	}
	resolved := (limits.CELExecutionLimits{
		ExpressionLimit: c.expressionLimit,
		BudgetFactor:    c.budgetFactor,
		ForEachLimit:    c.forEachLimit,
		PatchLimit:      c.patchLimit,
		ListsRangeLimit: c.listsRangeLimit,
	}).Resolve()
	c.expressionLimit = resolved.ExpressionLimit
	c.budgetFactor = resolved.BudgetFactor
	c.forEachLimit = resolved.ForEachLimit
	c.patchLimit = resolved.PatchLimit
	c.listsRangeLimit = resolved.ListsRangeLimit
	if c.budget == 0 {
		c.budget = resolved.RenderBudget()
	}
	return c
}

// EstimateFunc computes a TemplateEstimate for a concrete template object using the provided options.
type EstimateFunc func(opts ...Option) (TemplateEstimate, error)

// Runtime render and loop budget constants.
const (
	DefaultCELExpressionLimit        = limits.DefaultCELExpressionLimit
	DefaultCELBudgetFactor           = limits.DefaultCELBudgetFactor
	DefaultCELRenderBudget           = limits.DefaultCELRenderBudget
	DefaultCELForEachLimit           = limits.DefaultCELForEachLimit
	InterpolationBaseCharge   uint64 = 1
)

const (
	rootParameters         = "parameters"
	rootEnvironmentConfigs = "environmentConfigs"
)

// Verdict denotes the static cost classification of an expression, resource, or template.
type Verdict string

const (
	VerdictWithinBudget Verdict = "WITHIN BUDGET"
	VerdictOverBudget   Verdict = "OVER BUDGET"
	VerdictUnknown      Verdict = "UNKNOWN"
)

// ViolationKind specifies the class of budget or bounds violation.
type ViolationKind string

const (
	ViolationKindExprUnknown    ViolationKind = "EXPR_UNKNOWN"
	ViolationKindExprOverBudget ViolationKind = "EXPR_OVER_BUDGET"
	ViolationKindRenderCap      ViolationKind = "RENDER_CAP"
	ViolationKindPatchCap       ViolationKind = "PATCH_CAP"
	ViolationKindTotalBudget    ViolationKind = "TOTAL_BUDGET"
)

// MissingBound represents an OpenAPI schema limit missing from an author's spec,
// recorded directly during DeclType cost estimation.
type MissingBound struct {
	FieldPath    string // e.g. "parameters.tags" or "parameters.items[]"
	YAMLPath     string // e.g. "spec.parameters.openAPIV3Schema.properties.tags"
	MissingLimit string // "maxItems", "maxLength", or "maxProperties"
	AssumedValue uint64 // Fallback ceiling assumed by the cost estimator
	Remediation  string // Actionable YAML remediation snippet
}

// Violation records a concrete cost, loop, patch, or render budget violation detected during estimation.
type Violation struct {
	// Key uniquely identifies this violation across UPDATE ratchet comparisons
	// (e.g. "expr:<resourceID>:<fieldPath>", "template:budget", "template:renderCap",
	// "template:patchCap", or "template:unknown").
	Key string
	// Kind classifies the violation (EXPR_UNKNOWN, EXPR_OVER_BUDGET, RENDER_CAP, PATCH_CAP, TOTAL_BUDGET).
	Kind ViolationKind
	// ResourceID is the template resource or patch identifier (empty for template-wide caps).
	ResourceID string
	// FieldPath is the YAML path of the offending expression (e.g. "spec.resources[0].template.spec.env").
	FieldPath string
	// Expression is the raw CEL expression string that caused the violation (if expression-scoped).
	Expression string
	// Actual is the estimated cost, expansion count, or patch count observed.
	Actual uint64
	// Limit is the configured ceiling that Actual exceeded (0 for EXPR_UNKNOWN).
	Limit uint64
	// MissingBounds lists any unbounded schema fields encountered while estimating this expression.
	MissingBounds []MissingBound
}

// budgetVerdict classifies a cost against a ceiling.
//
// Precedence: UNKNOWN (genuinely unestimatable) wins over OVER BUDGET, which wins over
// WITHIN BUDGET. Saturated uint64 costs (math.MaxUint64) are known costs exceeding ceiling
// and therefore classify as OVER BUDGET, not UNKNOWN.
func budgetVerdict(costVal uint64, unknown bool, ceiling uint64, anyOverBudget bool) Verdict {
	if unknown {
		return VerdictUnknown
	}
	if anyOverBudget || costVal > ceiling {
		return VerdictOverBudget
	}
	return VerdictWithinBudget
}

// ExpressionEstimate holds the static estimate for a single CEL expression.
type ExpressionEstimate struct {
	FieldPath     string
	Expression    string
	Cost          uint64
	Verdict       Verdict
	MissingBounds []MissingBound
}

// ResourceEstimate contains the aggregated cost estimate for a single ResourceTemplate.
type ResourceEstimate struct {
	ID          string
	TotalCost   uint64
	HasLoop     bool
	LoopBound   uint64
	Verdict     Verdict
	Expressions []ExpressionEstimate
}

// TemplateEstimate contains the aggregate cost analysis for an entire template CR.
type TemplateEstimate struct {
	TotalCost              uint64
	TotalForEachExpansions uint64
	Verdict                Verdict
	Resources              []ResourceEstimate
	Violations             []Violation
}

// Regression captures a violation in the updated template that is newly introduced or worse than before.
type Regression struct {
	Current  Violation
	Previous *Violation // nil if newly introduced
}

// Regressions compares this estimate against a previous baseline (the UPDATE ratchet)
// and returns only violations that are newly introduced or worsened:
//   - If the new estimate is already WITHIN BUDGET, returns nil (never blocks valid updates).
//   - Matches each new violation against prev.Violations by Violation.Key.
//   - Allows moving from UNKNOWN to finite OVER_BUDGET (bounding a previously unbounded expression is progress).
//   - Emits a template-level "template:unknown" regression if the overall verdict degrades to UNKNOWN.
//
// An empty slice means the update did not worsen cost and is admitted with a ratchet warning.
func (e TemplateEstimate) Regressions(prev TemplateEstimate) []Regression {
	if e.Verdict == VerdictWithinBudget {
		return nil
	}

	prevByKey := make(map[string]Violation, len(prev.Violations))
	for _, v := range prev.Violations {
		prevByKey[v.Key] = v
	}

	var regs []Regression
	for _, v := range e.Violations {
		if reg := checkViolationRegression(v, prevByKey, prev.Verdict); reg != nil {
			regs = append(regs, *reg)
		}
	}

	if len(regs) == 0 && e.Verdict == VerdictUnknown && prev.Verdict != VerdictUnknown {
		regs = append(regs, Regression{
			Current: Violation{
				Key:  "template:unknown",
				Kind: ViolationKindExprUnknown,
			},
		})
	}

	return regs
}

// checkViolationRegression decides whether a single violation v in the new estimate is a
// regression compared to the previous estimate's violations indexed by Key:
//   - EXPR_UNKNOWN: regression if newly introduced or previously bounded.
//   - EXPR_OVER_BUDGET: allowed if previously EXPR_UNKNOWN (progress); regression if new or Actual increased.
//   - RENDER_CAP / PATCH_CAP: regression if new or Actual increased.
//   - TOTAL_BUDGET: allowed if previous template was UNKNOWN (progress); regression if new or Actual increased.
func checkViolationRegression(v Violation, prevByKey map[string]Violation, prevVerdict Verdict) *Regression {
	prevV, ok := prevByKey[v.Key]
	switch v.Kind {
	case ViolationKindExprUnknown:
		if !ok || prevV.Kind != ViolationKindExprUnknown {
			return makeRegression(v, prevV, ok)
		}
	case ViolationKindExprOverBudget:
		if ok && prevV.Kind == ViolationKindExprUnknown {
			return nil
		}
		if !ok || (prevV.Kind == ViolationKindExprOverBudget && v.Actual > prevV.Actual) {
			return makeRegression(v, prevV, ok)
		}
	case ViolationKindRenderCap, ViolationKindPatchCap:
		if !ok || v.Actual > prevV.Actual {
			return makeRegression(v, prevV, ok)
		}
	case ViolationKindTotalBudget:
		if !ok {
			if prevVerdict == VerdictUnknown {
				return nil
			}
			return makeRegression(v, prevV, false)
		}
		if v.Actual > prevV.Actual {
			return makeRegression(v, prevV, true)
		}
	}
	return nil
}

func makeRegression(current, prev Violation, existed bool) *Regression {
	if !existed {
		return &Regression{Current: current, Previous: nil}
	}
	p := prev
	return &Regression{Current: current, Previous: &p}
}
