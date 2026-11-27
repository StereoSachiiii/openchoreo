// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package component

import (
	"testing"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/checker"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openchoreo/openchoreo/internal/validation/cost"
)

func TestEstimateLoopIterations_EmptyCollectionIsZeroNotUnknown(t *testing.T) {
	env, err := cel.NewEnv(cel.Variable("items", cel.ListType(cel.StringType)))
	require.NoError(t, err)

	// Statically known empty collection ({Min: 0, Max: 0}) must yield loopBound = 0, unknown = false.
	zeroSize := func(...string) *checker.SizeEstimate {
		return &checker.SizeEstimate{Min: 0, Max: 0}
	}

	loopBound, unknown := estimateLoopIterations(zeroSize, "items", env)
	assert.Equal(t, uint64(0), loopBound)
	assert.False(t, unknown, "sizeEst {Min: 0, Max: 0} must not be treated as unknown")

	// Bound > 500 returns sizeEst.Max unclamped so admission rejects in ModeEnforce.
	largeSize := func(...string) *checker.SizeEstimate {
		return &checker.SizeEstimate{Min: 0, Max: 1000}
	}
	loopBound, unknown = estimateLoopIterations(largeSize, "items", env)
	assert.Equal(t, uint64(1000), loopBound)
	assert.False(t, unknown)

	// nil sizeEst must still yield loopBound = MaxForEachItemsPerLoop, unknown = true.
	nilSize := func(...string) *checker.SizeEstimate { return nil }
	loopBound, unknown = estimateLoopIterations(nilSize, "items", env)
	assert.Equal(t, cost.MaxForEachItemsPerLoop, loopBound)
	assert.True(t, unknown)

	// SetLoop must preserve Bound == 0 (and not leave the default loopBound = 1).
	est := cost.NewSpecEstimator(nil)
	r := est.Resource("empty-loop")
	r.SetLoop(cost.LoopInfo{Bound: 0, Unknown: false})
	r.AddExpr(env, "resources[empty-loop].template.name", "'hello'")

	res := est.Result()
	require.Len(t, res.Resources, 1)
	assert.Equal(t, uint64(0), res.Resources[0].LoopBound)
	assert.Equal(t, uint64(0), res.TotalForEachExpansions)
	assert.Equal(t, cost.VerdictWithinBudget, res.Verdict)
}
