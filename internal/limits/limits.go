// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

// Package limits defines runtime CEL execution and schema expansion bounds.
package limits

import (
	"fmt"
	"math"
)

// Default runtime CEL execution and expansion limits.
const (
	// DefaultCELExpressionLimit caps the cost of a single CEL expression.
	DefaultCELExpressionLimit uint64 = 2_000_000

	// DefaultCELBudgetFactor scales ExpressionLimit into the per-reconcile render budget.
	DefaultCELBudgetFactor uint64 = 1

	// DefaultCELRenderBudget is the default cumulative cost budget for a render pass.
	DefaultCELRenderBudget uint64 = DefaultCELExpressionLimit * DefaultCELBudgetFactor

	// DefaultCELListsRangeLimit caps the slice length produced by CEL lists.range().
	DefaultCELListsRangeLimit int64 = 10_000

	// DefaultCELForEachItemLimit caps items expanded by a single forEach loop.
	DefaultCELForEachItemLimit uint64 = 100

	// DefaultCELForEachLimit caps cumulative forEach expansions across a render pass.
	DefaultCELForEachLimit uint64 = 10_000

	// DefaultCELPatchLimit caps cumulative trait JSON Patch operations per component render.
	DefaultCELPatchLimit uint64 = 10_000
)

// Schema extraction and $ref expansion bounds.
const (
	MaxEndpointResourcesPerEp int64 = 256
	MaxRefDepth               int   = 64
	MaxRefExpandedNodes       int   = 20_000
)

// CELExecutionLimits configures runtime CEL execution ceilings.
// Zero fields resolve to the corresponding DefaultCEL* constants.
type CELExecutionLimits struct {
	ExpressionLimit  uint64
	BudgetFactor     uint64
	ForEachItemLimit uint64
	ForEachLimit     uint64
	PatchLimit       uint64
	ListsRangeLimit  int64
}

// Validate rejects invalid limit configurations before Resolve applies defaults.
func (c CELExecutionLimits) Validate() error {
	if c.ListsRangeLimit < 0 {
		return fmt.Errorf("CEL lists range limit cannot be negative: %d", c.ListsRangeLimit)
	}
	effectiveRenderLimit := c.ForEachLimit
	if effectiveRenderLimit == 0 {
		effectiveRenderLimit = DefaultCELForEachLimit
	}
	if c.ForEachItemLimit > 0 && c.ForEachItemLimit > effectiveRenderLimit {
		return fmt.Errorf("CEL forEach item limit (%d) cannot exceed cumulative forEach limit (%d)",
			c.ForEachItemLimit, effectiveRenderLimit)
	}
	return nil
}

// Resolve returns a copy with zero fields filled from DefaultCEL* constants.
// If a custom ForEachLimit is smaller than the default ForEachItemLimit, ForEachItemLimit is clamped to it.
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
	if c.ForEachItemLimit == 0 {
		c.ForEachItemLimit = DefaultCELForEachItemLimit
	}
	if c.ForEachItemLimit > c.ForEachLimit {
		c.ForEachItemLimit = c.ForEachLimit
	}
	if c.PatchLimit == 0 {
		c.PatchLimit = DefaultCELPatchLimit
	}
	if c.ListsRangeLimit <= 0 {
		c.ListsRangeLimit = DefaultCELListsRangeLimit
	}
	return c
}

// RenderBudget returns ExpressionLimit * BudgetFactor, saturated at math.MaxUint64.
func (c CELExecutionLimits) RenderBudget() uint64 {
	return ReconcileBudget(c.ExpressionLimit, c.BudgetFactor)
}

// ReconcileBudget returns exprLimit * factor (zeros use defaults), saturated at math.MaxUint64.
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
