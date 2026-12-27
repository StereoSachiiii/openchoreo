// Copyright 2026 The OpenRiti Authors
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
	// Preserved from upstream main: sits under the ~2.68M cost-unit memory cliff per evaluation
	// while leaving >28x headroom above the heaviest measured corpus render (Rmax_global = 69,437).
	DefaultCELExpressionLimit uint64 = 2_000_000

	// DefaultCELBudgetFactor scales the resolved per-expression cost limit into the cumulative
	// per-reconcile render budget. Preserved from upstream main: ceil((69,437 x 10) / 2,000,000) = 1
	// (2,000,000 budget leaves 28.8x headroom over the heaviest measured reconcile).
	DefaultCELBudgetFactor uint64 = 1

	// DefaultCELRenderBudget is the total allowable compute across all expressions in a render pass.
	DefaultCELRenderBudget uint64 = DefaultCELExpressionLimit * DefaultCELBudgetFactor

	// DefaultCELListsRangeLimit bounds lists.range so a single call cannot materialize an unbounded slice.
	DefaultCELListsRangeLimit int64 = 10_000

	// DefaultCELForEachLimit is the cumulative expansion cap across an entire render pass.
	// Preserved from upstream main's maxForEachItemsPerRender = 10,000 so existing clusters
	// see no tightening on upgrade.
	DefaultCELForEachLimit uint64 = 10_000

	// DefaultCELPatchLimit bounds the total number of rendered JSON Patch operations applied
	// across all traits in one component render. Preserved from upstream main's
	// maxPatchOperations = 10,000 (two orders of magnitude above typical tens-of-ops samples).
	DefaultCELPatchLimit uint64 = 10_000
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

// Enforced Kubernetes & OpenRiti CRD Context Bounds (single source of truth for reflect.go and cost estimators)
const (
	// DefaultDeclTypeMaxItems and DefaultDeclTypeMaxProperties are fallback collection sizes
	// used when reflecting Go slices/maps into CEL DeclTypes (decltype/reflect.go) and for
	// intermediate list results such as .filter() outputs (cost/decltype_estimator.go).
	// They are NOT OpenAPI schema defaults.
	DefaultDeclTypeMaxItems      int64 = 2_500
	DefaultDeclTypeMaxProperties int64 = 2_500

	MaxKubernetesNameLength    int64 = 253
	MaxDNSLabelLength          int64 = 63
	MaxAnnotationValueLength   int64 = 256 * 1024                         // Kubernetes TotalAnnotationSizeLimitB (256 KiB)
	MaxAnnotationEntries       int64 = (MaxAnnotationValueLength - 2) / 5 // max JSON entries (`"":"",`) fitting in 256 KiB (52,428)
	MaxMetadataLabels          int64 = 16
	MaxMetadataPodSelectors    int64 = 9   // 7 base keys + ReleaseLine + ReleaseLineUID + ReleaseLineComponentUID - ComponentUID = 9
	MaxConfigVolumeMounts      int64 = 512 // base Workload (256 files) + ReleaseBinding override (256 files) = 512 total files
	MaxEndpointBackendRefs     int64 = 16
	MaxEndpointResourcesPerEp  int64 = 256
	MaxEndpointRules           int64 = 17 // up to 16 match rules + 1 default rule
	MaxEndpointRuleMatches     int64 = 1
	MaxEndpointMirrors         int64 = 16
	MaxEndpointMatchConditions int64 = 9 // up to 8 headers + 1 cookie
	MaxEndpointMatchHeaders    int64 = 8
	MaxEndpointMatchCookies    int64 = 1
	MaxContainerEnvFromEntries int64 = 2
	MaxEnvsByContainerEntries  int64 = 1
	MaxAppliedResources        int64 = 100
	MaxWorkflowExternalRefs    int64 = 100
)
