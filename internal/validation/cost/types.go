// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

// Package cost evaluates static and runtime CEL cost, checks bounds, and enforces update ratchets.
package cost

import (
	"cmp"
	"math"
	"math/big"
	"slices"
	"time"

	"github.com/openriti-platform/openriti/internal/limits"
)

// Option configures a SpecEstimator or WebhookCostChecker.
type Option func(*budgetConfig)

// WithBudget sets the cumulative render budget. Zero derives the budget from the expression
// limit through limits.ReconcileBudget.
func WithBudget(budget uint64) Option {
	return func(c *budgetConfig) { c.budget = budget }
}

// WithLimits applies the expression limit, budget factor, forEach limit, and patch limit from cfg.
func WithLimits(cfg limits.CELExecutionLimits) Option {
	return func(c *budgetConfig) { c.limits = cfg }
}

// WithMode sets the webhook enforcement mode to off, warn, or enforce.
// An empty mode defaults to ModeWarn.
func WithMode(mode Mode) Option {
	return func(c *budgetConfig) { c.mode = mode }
}

// WithTimeout sets the watchdog deadline for webhook cost evaluation.
// Zero uses DefaultCostTimeout, which is 1s.
func WithTimeout(timeout time.Duration) Option {
	return func(c *budgetConfig) { c.timeout = timeout }
}

// WithSemaphore shares a concurrency semaphore across multiple WebhookCostChecker
// instances, such as one channel shared by all template webhooks.
// When nil, each checker allocates a channel with capacity DefaultMaxConcurrentEstimations.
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

// ResolveLimits resolves the CELExecutionLimits configured by opts, filling defaults.
func ResolveLimits(opts []Option) limits.CELExecutionLimits {
	return resolveBudgetConfig(opts).limits
}

// resolveBudgetConfig applies opts and fills defaults with limits.CELExecutionLimits.Resolve.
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

// EstimateFunc computes a TemplateEstimate for a template object with the given options.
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

// MissingBound records an OpenAPI schema limit that is missing from a template spec.
type MissingBound struct {
	FieldPath    string // CEL field path, such as "parameters.tags" or "parameters.items[]".
	YAMLPath     string // Schema path, such as "spec.parameters.openAPIV3Schema.properties.tags".
	MissingLimit string // Missing keyword: "maxItems", "maxLength", or "maxProperties".
	AssumedValue uint64 // Fallback limit used by the cost estimator.
	Remediation  string // YAML snippet showing how to add the limit.
}

// Violation records a cost, loop, patch, or render budget violation found during estimation.
type Violation struct {
	// Key identifies this violation across update comparisons, such as
	// "expr:<resourceID>:<fieldPath>", "template:budget", "template:renderCap",
	// or "template:patchCap".
	Key string
	// Kind classifies the violation as EXPR_OVER_BUDGET, RENDER_CAP, PATCH_CAP, or TOTAL_BUDGET.
	Kind ViolationKind
	// ResourceID is the template resource or patch ID, or empty for template-wide caps.
	ResourceID string
	// FieldPath is the YAML path of the expression, such as "spec.resources[0].template.spec.env".
	FieldPath string
	// Expression is the raw CEL expression that caused the violation, when expression-scoped.
	Expression string
	// Actual is the estimated cost, expansion count, or patch count, or math.MaxUint64 when unbounded.
	Actual uint64
	// Limit is the configured ceiling that was exceeded.
	Limit uint64
	// MissingBounds lists unbounded schema fields encountered while estimating this expression.
	MissingBounds []MissingBound
	// HasSchemaRoot is true when the expression references parameters, environmentConfigs,
	// or a schema-derived forEach loop variable.
	HasSchemaRoot bool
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
	// Unlooped is true for expressions evaluated once per resource, such as forEach,
	// includeWhen, and when, rather than once per loop iteration.
	Unlooped bool
	// IsLoopExpr is true for the forEach collection expression itself (so unbounded loops
	// are counted once in UnboundedCount rather than twice).
	IsLoopExpr bool
	// HasSchemaRoot is true when the expression references a schema root or schema loop var.
	HasSchemaRoot bool
}

// ResourceEstimate contains the aggregated cost estimate for a single ResourceTemplate.
type ResourceEstimate struct {
	ID             string
	Synthetic      bool
	TotalCost      uint64
	HasLoop        bool
	LoopBound      uint64
	BodyMultiplier uint64
	Verdict        Verdict
	Expressions    []ExpressionEstimate
}

// TemplateEstimate contains the aggregate cost analysis for an entire template CR.
type TemplateEstimate struct {
	TotalCost                uint64
	BoundedTotalCost         uint64
	UnboundedCount           uint64
	TotalForEachExpansions   uint64
	BoundedForEachExpansions uint64
	UnboundedForEachCount    uint64
	TotalPatchOps            uint64
	BoundedPatchOps          uint64
	UnboundedPatchCount      uint64
	Verdict                  Verdict
	Resources                []ResourceEstimate
	Violations               []Violation
}

// Regression holds a violation in the updated template that is new or worse than before.
type Regression struct {
	Current  Violation
	Previous *Violation // nil when the violation is new
}

// Regressions compares this estimate against a previous estimate and returns violations
// that are new or worse than before.
//
// If this estimate is within budget, Regressions returns nil so valid updates pass.
// Otherwise it pairs current violations with previous violations in four passes, and applies
// saturated tie-breakers for template:renderCap, template:patchCap, and template:budget
// (including arbitrary-precision big.Int checks when finite uint64 costs saturate and
// smuggling checks when UnboundedCount drops).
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

	// Saturated tie-breaker for template:renderCap (math.MaxUint64 == math.MaxUint64).
	if len(regs) == 0 {
		if curCap, ok := findViolation(e.Violations, "template:renderCap"); ok && curCap.Actual == math.MaxUint64 {
			if prevCap, hadPrev := findViolation(prev.Violations, "template:renderCap"); hadPrev && prevCap.Actual == math.MaxUint64 {
				unboundedGrew := e.UnboundedForEachCount > prev.UnboundedForEachCount
				boundedGrew := e.UnboundedForEachCount == prev.UnboundedForEachCount && e.BoundedForEachExpansions > prev.BoundedForEachExpansions
				if unboundedGrew || boundedGrew {
					if boundedGrew {
						curCap.Actual = e.BoundedForEachExpansions
						prevCap.Actual = prev.BoundedForEachExpansions
					}
					regs = append(regs, *makeRegression(curCap, prevCap, true))
				}
			}
		}
	}

	// Saturated tie-breaker for template:patchCap (math.MaxUint64 == math.MaxUint64).
	if len(regs) == 0 {
		if curCap, ok := findViolation(e.Violations, "template:patchCap"); ok && curCap.Actual == math.MaxUint64 {
			if prevCap, hadPrev := findViolation(prev.Violations, "template:patchCap"); hadPrev && prevCap.Actual == math.MaxUint64 {
				unboundedGrew := e.UnboundedPatchCount > prev.UnboundedPatchCount
				boundedGrew := e.UnboundedPatchCount == prev.UnboundedPatchCount && e.BoundedPatchOps > prev.BoundedPatchOps
				if unboundedGrew || boundedGrew {
					if boundedGrew {
						curCap.Actual = e.BoundedPatchOps
						prevCap.Actual = prev.BoundedPatchOps
					}
					regs = append(regs, *makeRegression(curCap, prevCap, true))
				}
			}
		}
	}

	// Saturated tie-breaker for template:budget (math.MaxUint64 == math.MaxUint64).
	if len(regs) == 0 && e.TotalCost == math.MaxUint64 && prev.TotalCost == math.MaxUint64 {
		if curBudget, ok := findViolation(e.Violations, "template:budget"); ok {
			prevBudget, hadPrev := findViolation(prev.Violations, "template:budget")
			switch {
			case e.UnboundedCount > prev.UnboundedCount:
				regs = append(regs, *makeRegression(curBudget, prevBudget, hadPrev))
			case e.UnboundedCount == prev.UnboundedCount:
				boundedGrew := e.BoundedTotalCost > prev.BoundedTotalCost
				if !boundedGrew && e.BoundedTotalCost == math.MaxUint64 && prev.BoundedTotalCost == math.MaxUint64 &&
					len(e.Resources) > 0 && len(prev.Resources) > 0 {
					boundedGrew = exactFiniteTotalCost(e.Resources).Cmp(exactFiniteTotalCost(prev.Resources)) > 0
				}
				if boundedGrew {
					curBudget.Actual = e.BoundedTotalCost
					prevBudget.Actual = prev.BoundedTotalCost
					regs = append(regs, *makeRegression(curBudget, prevBudget, hadPrev))
				}
			default:
				// UnboundedCount decreased (author fixed delta unbounded expressions/loops).
				// Allow the delta newly-bounded expressions to move into BoundedTotalCost,
				// but reject smuggling additional finite work across unrelated resources.
				delta := prev.UnboundedCount - e.UnboundedCount
				if finiteSmuggled(e, prev, delta, curBudget.Limit) {
					curBudget.Actual = e.BoundedTotalCost
					prevBudget.Actual = prev.BoundedTotalCost
					regs = append(regs, *makeRegression(curBudget, prevBudget, hadPrev))
				}
			}
		}
	}

	return regs
}

func resHasUnboundedLoop(res ResourceEstimate) bool {
	return (res.HasLoop && res.LoopBound == math.MaxUint64) || res.BodyMultiplier == math.MaxUint64
}

func resourceFiniteCosts(res ResourceEstimate) []*big.Int {
	bodyMul := big.NewInt(1)
	if res.HasLoop && res.LoopBound != math.MaxUint64 {
		bodyMul.SetUint64(res.LoopBound)
	}
	if res.BodyMultiplier > 1 && res.BodyMultiplier != math.MaxUint64 {
		bodyMul.Mul(bodyMul, new(big.Int).SetUint64(res.BodyMultiplier))
	}
	costs := make([]*big.Int, 0, len(res.Expressions))
	for _, expr := range res.Expressions {
		if expr.Cost == math.MaxUint64 {
			continue
		}
		w := new(big.Int).SetUint64(expr.Cost)
		if !expr.Unlooped {
			w.Mul(w, bodyMul)
		}
		costs = append(costs, w)
	}
	return costs
}

// collectFiniteWeightedCosts returns every finite weighted expression cost from resources
// as exact big.Int values (immune to uint64 overflow).
func collectFiniteWeightedCosts(resources []ResourceEstimate) []*big.Int {
	var costs []*big.Int
	for _, res := range resources {
		costs = append(costs, resourceFiniteCosts(res)...)
	}
	return costs
}

func exactFiniteTotalCost(resources []ResourceEstimate) *big.Int {
	total := new(big.Int)
	for _, c := range collectFiniteWeightedCosts(resources) {
		total.Add(total, c)
	}
	return total
}

// finiteSmuggled checks whether an update that reduced UnboundedCount by delta smuggled
// extra finite cost beyond the delta newly-bounded expressions/loops:
//   - Resources whose own unbounded loop became bounded have up to budgetLimit of their
//     newly-scaled body cost accounted for by 1 loop fix each.
//   - Remaining fixes (exprDelta) drop the top exprDelta finite single-expression costs.
//   - Any remaining finite cost above prev's exact finite total indicates smuggled work.
func finiteSmuggled(e, prev TemplateEstimate, delta, budgetLimit uint64) bool {
	if budgetLimit == 0 {
		budgetLimit = DefaultCELRenderBudget
	}
	if len(e.Resources) > 0 && len(prev.Resources) > 0 {
		type scopeKey struct {
			synthetic bool
			id        string
		}
		prevUnboundedLoops := make(map[scopeKey]int)
		for _, r := range prev.Resources {
			if r.ID != "" && resHasUnboundedLoop(r) {
				prevUnboundedLoops[scopeKey{synthetic: r.Synthetic, id: r.ID}]++
			}
		}
		curUnboundedLoops := make(map[scopeKey]int)
		for _, r := range e.Resources {
			if r.ID != "" && resHasUnboundedLoop(r) {
				curUnboundedLoops[scopeKey{synthetic: r.Synthetic, id: r.ID}]++
			}
		}
		// Only grant loop-fix forgiveness for the net decrease in unbounded loops
		// within the same (Synthetic, ID) scope, and ONLY for resources that still
		// carry a bounded loop (HasLoop == true) whose body expressions scaled up.
		fixedLoops := make(map[scopeKey]int, len(prevUnboundedLoops))
		for k, prevCount := range prevUnboundedLoops {
			if net := prevCount - curUnboundedLoops[k]; net > 0 {
				fixedLoops[k] = net
			}
		}

		var remainingCosts []*big.Int
		var loopFixes uint64
		budgetBig := new(big.Int).SetUint64(budgetLimit)
		for _, res := range e.Resources {
			resCosts := resourceFiniteCosts(res)
			key := scopeKey{synthetic: res.Synthetic, id: res.ID}
			if res.ID != "" && res.HasLoop && !resHasUnboundedLoop(res) && fixedLoops[key] > 0 && loopFixes < delta {
				fixedLoops[key]--
				loopFixes++
				resTotal := new(big.Int)
				for _, c := range resCosts {
					resTotal.Add(resTotal, c)
				}
				// Forgive up to budgetLimit for a newly-bounded loop resource; retain any excess.
				if resTotal.Cmp(budgetBig) > 0 {
					remainingCosts = append(remainingCosts, new(big.Int).Sub(resTotal, budgetBig))
				}
				continue
			}
			remainingCosts = append(remainingCosts, resCosts...)
		}

		exprDelta := delta - loopFixes
		slices.SortFunc(remainingCosts, func(a, b *big.Int) int { return b.Cmp(a) })
		remaining := new(big.Int)
		skip := int(min(exprDelta, uint64(len(remainingCosts))))
		for _, c := range remainingCosts[skip:] {
			remaining.Add(remaining, c)
		}
		return remaining.Cmp(exactFiniteTotalCost(prev.Resources)) > 0
	}
	// Synthetic estimates without populated Resources: allow up to delta*budgetLimit growth.
	allowed := satAdd(prev.BoundedTotalCost, satMul(delta, budgetLimit))
	return e.BoundedTotalCost > allowed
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
	// A regression exists. Match in-place keys first so opposite-direction edits report the right previous violation.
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
