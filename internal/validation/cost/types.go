// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

// Package cost evaluates static and runtime CEL cost, checks bounds, and enforces update ratchets.
package cost

import (
	"cmp"
	"math"
	"slices"
	"time"

	"github.com/openchoreo/openchoreo/internal/limits"
)

// Option configures a SpecEstimator or WebhookCostChecker.
type Option func(*budgetConfig)

// WithBudget sets the cumulative render budget. Zero derives the budget from the expression
// limit through limits.ReconcileBudget.
func WithBudget(budget uint64) Option {
	return func(c *budgetConfig) { c.budget = budget }
}

// WithLimits applies the static CEL execution limits (expression limit, budget factor, forEach limit, patch limit) from cfg.
func WithLimits(cfg limits.CELExecutionLimits) Option {
	return func(c *budgetConfig) { c.limits = cfg }
}

// WithMode sets the webhook enforcement mode (off, warn, or enforce).
// Empty mode defaults to ModeWarn.
func WithMode(mode Mode) Option {
	return func(c *budgetConfig) { c.mode = mode }
}

// WithTimeout sets the watchdog execution deadline for webhook cost evaluation.
// Zero means DefaultCostTimeout (1s).
func WithTimeout(timeout time.Duration) Option {
	return func(c *budgetConfig) { c.timeout = timeout }
}

// WithSemaphore shares a concurrency-limiting semaphore channel across multiple
// WebhookCostChecker instances (e.g. manager-wide across all template webhooks).
// When nil, each checker allocates its own DefaultMaxConcurrentEstimations semaphore.
func WithSemaphore(sem chan struct{}) Option {
	return func(c *budgetConfig) { c.sem = sem }
}

// budgetConfig holds the resolved ceilings and webhook checker settings.
type budgetConfig struct {
	limits  limits.CELExecutionLimits
	budget  uint64
	mode    Mode
	timeout time.Duration
	sem     chan struct{}
}

// resolveBudgetConfig applies opts and fills in defaults via limits.CELExecutionLimits.Resolve.
func resolveBudgetConfig(opts []Option) budgetConfig {
	var c budgetConfig
	for _, opt := range opts {
		opt(&c)
	}
	c.limits = c.limits.Resolve()
	if c.budget == 0 {
		c.budget = c.limits.RenderBudget()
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
)

// ViolationKind specifies the class of budget or bounds violation.
type ViolationKind string

const (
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
	// or "template:patchCap").
	Key string
	// Kind classifies the violation (EXPR_OVER_BUDGET, RENDER_CAP, PATCH_CAP, TOTAL_BUDGET).
	Kind ViolationKind
	// ResourceID is the template resource or patch identifier (empty for template-wide caps).
	ResourceID string
	// FieldPath is the YAML path of the offending expression (e.g. "spec.resources[0].template.spec.env").
	FieldPath string
	// Expression is the raw CEL expression string that caused the violation (if expression-scoped).
	Expression string
	// Actual is the estimated cost, expansion count, or patch count observed (math.MaxUint64 if unbounded).
	Actual uint64
	// Limit is the configured ceiling that Actual exceeded.
	Limit uint64
	// MissingBounds lists any unbounded schema fields encountered while estimating this expression.
	MissingBounds []MissingBound
}

// budgetVerdict classifies a cost against a ceiling.
func budgetVerdict(costVal, ceiling uint64, anyOverBudget bool) Verdict {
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
	// Unlooped is true for expressions evaluated once per resource (forEach, includeWhen, when)
	// rather than once per loop iteration.
	Unlooped bool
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
	BoundedTotalCost       uint64
	UnboundedCount         uint64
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
//   - Matches new violations against prev.Violations so list shifts, reorders, simultaneous
//     shift + edit, and resource renames never trigger false regressions while regressions
//     and newly introduced violations keep accurate blame:
//     1. Exact (Key, Expression, Actual) — untouched violations and unchanged singletons.
//     2. Exact (Expression, Actual) for EXPR_OVER_BUDGET — shifted untouched expressions.
//     3. Exact Key for singleton caps (template:budget, template:renderCap, template:patchCap).
//     4. Sorted-descending cost dominance on remaining EXPR_OVER_BUDGET items: admitted when
//     len(cur) <= len(prev) and every cur[k].Actual <= prev[k].Actual. When a regression
//     exists, sameKey runs first before descending fallback so in-place edits keep exact blame.
//   - Flags any violation that is unmatched (newly introduced) or has Actual > prev.Actual
//     (moving from math.MaxUint64 unbounded to any finite cost is progress and allowed).
//
// An empty slice means the update did not worsen cost and is admitted with a ratchet warning.
func (e TemplateEstimate) Regressions(prev TemplateEstimate) []Regression {
	if e.Verdict == VerdictWithinBudget {
		return nil
	}

	matched := matchViolations(e.Violations, prev.Violations)

	var regs []Regression
	for i, v := range e.Violations {
		prevV := matched[i]
		if prevV == nil {
			regs = append(regs, Regression{Current: v, Previous: nil})
		} else if v.Actual > prevV.Actual {
			p := *prevV
			regs = append(regs, Regression{Current: v, Previous: &p})
		}
	}

	// When both old and new totals are saturated at math.MaxUint64, per-key Actual comparisons
	// cannot detect additional unbounded items or newly added finite work. Compare
	// (UnboundedCount, BoundedTotalCost) lexicographically: reducing UnboundedCount is always
	// strict progress even when BoundedTotalCost grows (because the newly bounded expression
	// or forEach loop moves from the unbounded bucket into the bounded bucket).
	if len(regs) == 0 && e.TotalCost == math.MaxUint64 && prev.TotalCost == math.MaxUint64 {
		unboundedGrew := e.UnboundedCount > prev.UnboundedCount
		boundedGrewAtSameUnbounded := e.UnboundedCount == prev.UnboundedCount && e.BoundedTotalCost > prev.BoundedTotalCost
		if unboundedGrew || boundedGrewAtSameUnbounded {
			if curBudget, ok := findViolation(e.Violations, "template:budget"); ok {
				prevBudget, hadPrev := findViolation(prev.Violations, "template:budget")
				if boundedGrewAtSameUnbounded {
					curBudget.Actual = e.BoundedTotalCost
					prevBudget.Actual = prev.BoundedTotalCost
				}
				regs = append(regs, *makeRegression(curBudget, prevBudget, hadPrev))
			}
		}
	}

	return regs
}

func matchViolations(cur, prev []Violation) []*Violation {
	matched := make([]*Violation, len(cur))
	usedOld := make([]bool, len(prev))

	matchPass(cur, prev, matched, usedOld, sameKeyExprAndActual)
	matchPass(cur, prev, matched, usedOld, sameExprAndActual)
	matchPass(cur, prev, matched, usedOld, sameSingletonKey)
	matchRemainingExprViolations(cur, prev, matched, usedOld)
	return matched
}

func matchPass(cur, prev []Violation, matched []*Violation, usedOld []bool, pred func(a, b Violation) bool) {
	for i, cv := range cur {
		if matched[i] != nil {
			continue
		}
		for j, pv := range prev {
			if usedOld[j] {
				continue
			}
			if pred(cv, pv) {
				usedOld[j] = true
				matched[i] = &prev[j]
				break
			}
		}
	}
}

func sameKeyExprAndActual(a, b Violation) bool {
	return a.Key == b.Key && a.Expression == b.Expression && a.Actual == b.Actual
}

func sameExprAndActual(a, b Violation) bool {
	return a.Kind == ViolationKindExprOverBudget &&
		b.Kind == ViolationKindExprOverBudget &&
		a.Expression != "" &&
		a.Expression == b.Expression &&
		a.Actual == b.Actual
}

func sameSingletonKey(a, b Violation) bool {
	return a.Kind != ViolationKindExprOverBudget && a.Key == b.Key
}

func sameKey(a, b Violation) bool {
	return a.Key == b.Key
}

func matchRemainingExprViolations(cur, prev []Violation, matched []*Violation, usedOld []bool) {
	curIdx := unmatchedExprIndices(cur, func(i int) bool { return matched[i] != nil })
	prevIdx := unmatchedExprIndices(prev, func(j int) bool { return usedOld[j] })
	if len(curIdx) == 0 {
		return
	}
	sortIndicesDescByActual(cur, curIdx)
	sortIndicesDescByActual(prev, prevIdx)
	if exprDominates(cur, prev, curIdx, prevIdx) {
		pairIndices(prev, matched, usedOld, curIdx, prevIdx)
		return
	}
	// A regression exists; match in-place keys first so opposite-direction edits keep accurate blame.
	matchPass(cur, prev, matched, usedOld, sameKey)
	curIdx = unmatchedExprIndices(cur, func(i int) bool { return matched[i] != nil })
	prevIdx = unmatchedExprIndices(prev, func(j int) bool { return usedOld[j] })
	sortIndicesDescByActual(cur, curIdx)
	sortIndicesDescByActual(prev, prevIdx)
	pairIndices(prev, matched, usedOld, curIdx, prevIdx)
}

func unmatchedExprIndices(vs []Violation, isUsed func(int) bool) []int {
	var idx []int
	for i, v := range vs {
		if !isUsed(i) && v.Kind == ViolationKindExprOverBudget {
			idx = append(idx, i)
		}
	}
	return idx
}

func sortIndicesDescByActual(vs []Violation, idx []int) {
	slices.SortStableFunc(idx, func(a, b int) int {
		return cmp.Compare(vs[b].Actual, vs[a].Actual)
	})
}

func exprDominates(cur, prev []Violation, curIdx, prevIdx []int) bool {
	if len(curIdx) > len(prevIdx) {
		return false
	}
	for k, ci := range curIdx {
		if cur[ci].Actual > prev[prevIdx[k]].Actual {
			return false
		}
	}
	return true
}

func pairIndices(prev []Violation, matched []*Violation, usedOld []bool, curIdx, prevIdx []int) {
	n := min(len(curIdx), len(prevIdx))
	for k := range n {
		usedOld[prevIdx[k]] = true
		matched[curIdx[k]] = &prev[prevIdx[k]]
	}
}

func findViolation(violations []Violation, key string) (Violation, bool) {
	for _, v := range violations {
		if v.Key == key {
			return v, true
		}
	}
	return Violation{}, false
}

func makeRegression(current, prev Violation, existed bool) *Regression {
	if !existed {
		return &Regression{Current: current, Previous: nil}
	}
	p := prev
	return &Regression{Current: current, Previous: &p}
}
