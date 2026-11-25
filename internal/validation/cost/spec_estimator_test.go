// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package cost

import (
	"math"
	"testing"

	"github.com/google/cel-go/cel"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
	apiservercel "k8s.io/apiserver/pkg/cel"

	"github.com/openchoreo/openchoreo/internal/template"
)

func TestSpecEstimator_LoopFree(t *testing.T) {
	env, err := cel.NewEnv(template.BaseCELExtensions()...)
	require.NoError(t, err)

	roots := map[string]*apiservercel.DeclType{
		"parameters": apiservercel.NewObjectType("Parameters", map[string]*apiservercel.DeclField{
			"replicas": {Type: apiservercel.IntType},
			"name":     {Type: apiservercel.StringType},
		}),
	}

	est := NewSpecEstimator(roots, WithBudget(500))

	// Spec validation is folded into the "validations" resource.
	est.AddValidation(env, "spec.validations[0]", "1 + 1 == 2")

	// Resource entry
	r := est.Resource("res1")
	r.AddWhen(env, "spec.resources[res1].includeWhen", "true")
	r.AddExpr(env, "spec.resources[res1].name", "'app-' + 'main'")
	r.AddTemplate(env, "spec.resources[res1].template", &runtime.RawExtension{
		Raw: []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"${'my-cfg'}"}}`),
	})

	res := est.Result()
	assert.Equal(t, VerdictWithinBudget, res.Verdict)
	assert.Greater(t, res.TotalCost, uint64(0))
	require.Len(t, res.Resources, 2) // "validations" + "res1"
	assert.Equal(t, "validations", res.Resources[0].ID)
	assert.Len(t, res.Resources[0].Expressions, 1)
	assert.Equal(t, "res1", res.Resources[1].ID)
	assert.Equal(t, uint64(1), res.Resources[1].LoopBound)
	assert.Len(t, res.Resources[1].Expressions, 3) // when + name + template
}

func TestSpecEstimator_Looped(t *testing.T) {
	env, err := cel.NewEnv(template.BaseCELExtensions()...)
	require.NoError(t, err)

	roots := map[string]*apiservercel.DeclType{
		"item": apiservercel.StringType,
	}

	est := NewSpecEstimator(roots, WithBudget(1000))
	r := est.Resource("worker")

	forExpr := est.EstimateExpr(env, "spec.resources[worker].forEach", "'a,b,c'.split(',')")
	r.SetLoop(LoopInfo{
		Bound:       10,
		CapExceeded: false,
		Unknown:     false,
		Expr:        &forExpr,
	})

	r.AddExpr(env, "spec.resources[worker].name", "1 + 2")

	res := est.Result()
	assert.Equal(t, VerdictWithinBudget, res.Verdict)
	require.Len(t, res.Resources, 1)
	assert.Equal(t, uint64(10), res.Resources[0].LoopBound)
	assert.Equal(t, uint64(10), res.TotalForEachExpansions)
}

func TestSpecEstimator_Uint64SaturationIsOverBudgetNotUnknown(t *testing.T) {
	assert.Equal(t, uint64(math.MaxUint64), satAdd(math.MaxUint64-1, 10))
	assert.Equal(t, uint64(math.MaxUint64), satMul(math.MaxUint64/2+1, 3))

	// A known cost saturating to math.MaxUint64 must classify as VerdictOverBudget, never VerdictUnknown.
	assert.Equal(t, VerdictOverBudget, budgetVerdict(math.MaxUint64, false, MaxCumulativeRenderBudget, false))

	// End-to-end via SpecEstimator: saturating loop multiplication produces VerdictOverBudget.
	est := NewSpecEstimator(nil, WithBudget(1000))
	r := est.Resource("huge")
	r.SetLoop(LoopInfo{Bound: math.MaxUint64 / 2})
	r.bodyExprs = append(r.bodyExprs, ExpressionEstimate{
		FieldPath:  "resources[huge].template.a",
		Expression: "1 + 1",
		Cost:       4,
		Verdict:    VerdictWithinBudget,
	})

	res := est.Result()
	assert.Equal(t, uint64(math.MaxUint64), res.TotalCost)
	assert.Equal(t, VerdictOverBudget, res.Resources[0].Verdict)
	assert.Equal(t, VerdictOverBudget, res.Verdict)
}

func TestSpecEstimator_ForEachRenderCapBreachIsOverBudgetWithDiagnostic(t *testing.T) {
	env, err := cel.NewEnv(template.BaseCELExtensions()...)
	require.NoError(t, err)

	est := NewSpecEstimator(nil, WithBudget(10_000_000))
	// 9 resources * 500 expansions = 4500 > MaxForEachItemsPerRender (2500), all cheap expressions.
	for i := range 9 {
		r := est.Resource(ItemPath("res", i, ""))
		r.SetLoop(LoopInfo{Bound: MaxForEachItemsPerLoop})
		r.AddExpr(env, ItemPath("resources", i, "")+".template.name", "'x'")
	}

	res := est.Result()
	assert.Equal(t, uint64(9*MaxForEachItemsPerLoop), res.TotalForEachExpansions)
	assert.Equal(t, VerdictOverBudget, res.Verdict, "forEach render cap breach must classify as OVER BUDGET, not UNKNOWN")

	diag := formatCostDiagnosticsWithSchema(DefaultCELCostLimit, 10_000_000, res, SchemaPair{})
	assert.Contains(t, diag, "worst-case forEach expansions (4500) exceeded render cap (2500)")
}

func TestSpecEstimator_UnknownForEachMarksLoopExprUnknownForRatchet(t *testing.T) {
	env, err := cel.NewEnv(template.BaseCELExtensions()...)
	require.NoError(t, err)

	// Old template has one UNKNOWN resource (res-a).
	oldEst := NewSpecEstimator(nil)
	ra := oldEst.Resource("res-a")
	ra.AddExpr(env, "resources[res-a].template.x", "undefinedVar")
	oldRes := oldEst.Result()
	require.Equal(t, VerdictUnknown, oldRes.Verdict)

	// New template keeps res-a UNKNOWN and adds res-b with a compilable but unresolvable forEach (LoopInfo.Unknown == true).
	newEst := NewSpecEstimator(nil)
	raNew := newEst.Resource("res-a")
	raNew.AddExpr(env, "resources[res-a].template.x", "undefinedVar")
	rb := newEst.Resource("res-b")
	forExpr := newEst.EstimateExpr(env, "resources[res-b].forEach", "'a,b'.split(',')")
	require.Equal(t, VerdictWithinBudget, forExpr.Verdict)
	rb.SetLoop(LoopInfo{Bound: MaxForEachItemsPerLoop, Unknown: true, Expr: &forExpr})
	newRes := newEst.Result()

	// Loop expression itself must be marked VerdictUnknown so Ratchet Rule #1 rejects the new unknown forEach.
	require.Len(t, newRes.Resources[1].Expressions, 1)
	assert.Equal(t, VerdictUnknown, newRes.Resources[1].Expressions[0].Verdict)

	allowed, _, viol := judgeRatchet("ComponentType", "ct", oldRes, newRes, MaxCumulativeRenderBudget)
	assert.False(t, allowed)
	assert.Contains(t, viol, "resources[res-b].forEach")
	assert.Contains(t, viol, "introduced UNKNOWN cost bounds")
}
