// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package component

import (
	"testing"

	"github.com/google/cel-go/cel"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiservercel "k8s.io/apiserver/pkg/cel"

	"github.com/openchoreo/openchoreo/internal/validation/cost"
)

func TestResolveForEachLoop_CollectionSizePropagation(t *testing.T) {
	env, err := cel.NewEnv(
		cel.Variable("large", cel.ListType(cel.StringType)),
	)
	require.NoError(t, err)

	roots := map[string]*apiservercel.DeclType{
		"large": apiservercel.NewListType(apiservercel.StringType, 3000),
	}
	est := cost.NewSpecEstimator(roots)

	// Statically known empty collection must yield Bound = 0, Unknown = false.
	_, loop, err := resolveForEachLoop(est, env, nil, "empty-loop", "${[]}", "item", "resources[empty-loop].forEach")
	require.NoError(t, err)
	assert.Equal(t, uint64(0), loop.Bound)
	assert.False(t, loop.Unknown)

	// Bound > MaxForEachItemsPerRender returns unclamped bound so admission rejects in ModeEnforce.
	_, loop, err = resolveForEachLoop(est, env, nil, "large-loop", "${large}", "item", "resources[large-loop].forEach")
	require.NoError(t, err)
	assert.Equal(t, uint64(3000), loop.Bound)
	assert.False(t, loop.Unknown)

	// List literals resolve to their exact element count instead of UNKNOWN.
	_, loop, err = resolveForEachLoop(est, env, nil, "lit-loop", "${['a', 'b']}", "item", "resources[lit-loop].forEach")
	require.NoError(t, err)
	assert.Equal(t, uint64(2), loop.Bound)
	assert.False(t, loop.Unknown)

	// SetLoop must preserve Bound == 0 (and not leave the default loopBound = 1).
	emptyEst := cost.NewSpecEstimator(nil)
	r := emptyEst.Resource("empty-loop")
	r.SetLoop(cost.LoopInfo{Bound: 0, Unknown: false})
	r.AddExpr(env, "resources[empty-loop].template.name", "'hello'")

	res := emptyEst.Result()
	require.Len(t, res.Resources, 1)
	assert.Equal(t, uint64(0), res.Resources[0].LoopBound)
	assert.Equal(t, uint64(0), res.TotalForEachExpansions)
	assert.Equal(t, cost.VerdictWithinBudget, res.Verdict)
}
