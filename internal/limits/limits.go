// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

// Package limits defines platform-wide compute, loop, and schema bounds.
package limits

import (
	"fmt"
	"math"
)

// CEL Execution & Computational Budget Limits
const (
	// DefaultCELExpressionLimit is the computational ceiling for a single CEL expression.
	DefaultCELExpressionLimit uint64 = 1_000_000

	// DefaultCELBudgetFactor scales the resolved per-expression cost limit into the cumulative render budget.
	DefaultCELBudgetFactor uint64 = 5

	// DefaultCELRenderBudget is the total allowable compute across all expressions in a render pass.
	DefaultCELRenderBudget uint64 = DefaultCELExpressionLimit * DefaultCELBudgetFactor

	// DefaultCELListsRangeLimit bounds lists.range so a single call cannot materialize an unbounded slice.
	DefaultCELListsRangeLimit int64 = 10_000

	// DefaultCELForEachLimit is the cumulative expansion cap across an entire render pass.
	// Calibrated to 2,500 (~56 ms materialization) to keep worst-case reconcile time under 500 ms.
	// There is intentionally no separate per-loop cap: unlike a single CEL expression (which holds
	// intermediate state in memory until completion and needs DefaultCELExpressionLimit), forEach
	// materializes items sequentially, so 1 loop of 600 items has the same CPU/memory profile as
	// 6 loops of 100 items. Any expensive CEL inside the loop body is bounded by the per-expression
	// limit and loopBound * bodyCost against DefaultCELRenderBudget.
	DefaultCELForEachLimit uint64 = 2_500

	// DefaultCELPatchLimit bounds the total number of rendered JSON Patch operations applied across all traits (~27.5 ms).
	DefaultCELPatchLimit uint64 = 2_500
)

// CELExecutionLimits configures runtime and static CEL execution ceilings.
// Any zero value resolves to its corresponding DefaultCEL* constant.
type CELExecutionLimits struct {
	ExpressionLimit uint64
	BudgetFactor    uint64
	ForEachLimit    uint64
	PatchLimit      uint64
	ListsRangeLimit int64
}

// Validate rejects invalid negative bounds before Resolve applies defaults.
func (c CELExecutionLimits) Validate() error {
	if c.ListsRangeLimit < 0 {
		return fmt.Errorf("CEL lists range limit cannot be negative: %d", c.ListsRangeLimit)
	}
	return nil
}

// Resolve returns a copy with any zero field filled from the DefaultCEL* constants.
func (c CELExecutionLimits) Resolve() CELExecutionLimits {
	if c.ExpressionLimit == 0 {
		c.ExpressionLimit = DefaultCELExpressionLimit
	}
	if c.BudgetFactor == 0 {
		c.BudgetFactor = DefaultCELBudgetFactor
	}
	if c.ForEachLimit == 0 {
		c.ForEachLimit = DefaultCELForEachLimit
	}
	if c.PatchLimit == 0 {
		c.PatchLimit = DefaultCELPatchLimit
	}
	if c.ListsRangeLimit <= 0 {
		c.ListsRangeLimit = DefaultCELListsRangeLimit
	}
	return c
}

// RenderBudget returns the cumulative render budget (ExpressionLimit * BudgetFactor), saturated at math.MaxUint64.
func (c CELExecutionLimits) RenderBudget() uint64 {
	return ReconcileBudget(c.ExpressionLimit, c.BudgetFactor)
}

// ReconcileBudget returns the cumulative render budget given a per-expression cost limit and factor.
// Zero inputs resolve to DefaultCELExpressionLimit and DefaultCELBudgetFactor. Large inputs saturate at math.MaxUint64.
func ReconcileBudget(exprLimit, factor uint64) uint64 {
	if exprLimit == 0 {
		exprLimit = DefaultCELExpressionLimit
	}
	if factor == 0 {
		factor = DefaultCELBudgetFactor
	}
	if exprLimit > math.MaxUint64/factor {
		return math.MaxUint64
	}
	return exprLimit * factor
}

// Enforced Kubernetes & OpenChoreo CRD Context Bounds (single source of truth for reflect.go and cost estimators)
const (
	// DefaultDeclTypeMaxItems and DefaultDeclTypeMaxProperties are fallback collection sizes
	// used when reflecting Go slices/maps into CEL DeclTypes (decltype/reflect.go) and for
	// intermediate list results such as .filter() outputs (cost/decltype_estimator.go).
	// They are NOT OpenAPI schema defaults (see SchemaDefaults in schema_defaults.go).
	DefaultDeclTypeMaxItems      int64 = 2_500
	DefaultDeclTypeMaxProperties int64 = 2_500

	MaxKubernetesNameLength    int64 = 253
	MaxDNSLabelLength          int64 = 63
	MaxMetadataLabels          int64 = 16
	MaxMetadataPodSelectors    int64 = 8
	MaxConfigVolumeMounts      int64 = 512 // 256 config files + 256 secret files
	MaxEndpointBackendRefs     int64 = 16
	MaxEndpointResourcesPerEp  int64 = 256
	MaxContainerEnvFromEntries int64 = 2
	MaxEnvsByContainerEntries  int64 = 1
	MaxAppliedResources        int64 = 100
	MaxWorkflowExternalRefs    int64 = 100
)
