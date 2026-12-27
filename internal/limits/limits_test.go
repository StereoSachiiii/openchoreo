// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package limits_test

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/openriti-platform/openriti/internal/limits"
)

func TestCELExecutionLimits_Validate(t *testing.T) {
	assert.NoError(t, (limits.CELExecutionLimits{}).Validate())
	assert.NoError(t, (limits.CELExecutionLimits{ListsRangeLimit: 100}).Validate())
	assert.Error(t, (limits.CELExecutionLimits{ListsRangeLimit: -1}).Validate())
}

func TestCELExecutionLimits_Resolve(t *testing.T) {
	t.Run("fills zero and non-positive fields from defaults", func(t *testing.T) {
		resolved := (limits.CELExecutionLimits{}).Resolve()
		assert.Equal(t, limits.DefaultCELExpressionLimit, resolved.ExpressionLimit)
		assert.Equal(t, limits.DefaultCELBudgetFactor, resolved.BudgetFactor)
		assert.Equal(t, limits.DefaultCELForEachLimit, resolved.ForEachLimit)
		assert.Equal(t, limits.DefaultCELPatchLimit, resolved.PatchLimit)
		assert.Equal(t, limits.DefaultCELListsRangeLimit, resolved.ListsRangeLimit)
	})

	t.Run("preserves explicit positive values", func(t *testing.T) {
		in := limits.CELExecutionLimits{
			ExpressionLimit: 10,
			BudgetFactor:    2,
			ForEachLimit:    30,
			PatchLimit:      40,
			ListsRangeLimit: 50,
		}
		assert.Equal(t, in, in.Resolve())
	})
}

func TestCELExecutionLimits_RenderBudget(t *testing.T) {
	assert.Equal(t, limits.DefaultCELRenderBudget, (limits.CELExecutionLimits{}).RenderBudget())
	assert.Equal(t, uint64(20), (limits.CELExecutionLimits{ExpressionLimit: 10, BudgetFactor: 2}).RenderBudget())
	assert.Equal(t, uint64(math.MaxUint64), (limits.CELExecutionLimits{ExpressionLimit: math.MaxUint64, BudgetFactor: 2}).RenderBudget())
}

func TestReconcileBudget(t *testing.T) {
	assert.Equal(t, limits.DefaultCELRenderBudget, limits.ReconcileBudget(0, 0))
	assert.Equal(t, uint64(20), limits.ReconcileBudget(10, 2))
	assert.Equal(t, uint64(math.MaxUint64), limits.ReconcileBudget(math.MaxUint64, 2))
}
