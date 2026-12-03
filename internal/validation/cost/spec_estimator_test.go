// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package cost

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/google/cel-go/cel"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
	apiservercel "k8s.io/apiserver/pkg/cel"

	"github.com/openchoreo/openchoreo/internal/limits"
	"github.com/openchoreo/openchoreo/internal/template"
)

func TestSpecEstimator_LoopFree(t *testing.T) {
	env, err := cel.NewEnv(template.BaseCELExtensions(limits.CELExecutionLimits{})...)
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
	env, err := cel.NewEnv(template.BaseCELExtensions(limits.CELExecutionLimits{})...)
	require.NoError(t, err)

	roots := map[string]*apiservercel.DeclType{
		"item": apiservercel.StringType,
	}

	est := NewSpecEstimator(roots, WithBudget(1000))
	r := est.Resource("worker")

	forExpr := est.EstimateExpr(env, "spec.resources[worker].forEach", "'a,b,c'.split(',')")
	r.SetLoop(LoopInfo{
		Bound:   10,
		Unknown: false,
		Expr:    &forExpr,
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
	assert.Equal(t, VerdictOverBudget, budgetVerdict(math.MaxUint64, false, DefaultCELRenderBudget, false))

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
	env, err := cel.NewEnv(template.BaseCELExtensions(limits.CELExecutionLimits{})...)
	require.NoError(t, err)

	est := NewSpecEstimator(nil, WithBudget(10_000_000))
	// 9 resources * 500 expansions = 4500 > DefaultCELForEachLimit (2500), all cheap expressions.
	for i := range 9 {
		r := est.Resource(ItemPath("res", i, ""))
		r.SetLoop(LoopInfo{Bound: 500})
		r.AddExpr(env, ItemPath("resources", i, "")+".template.name", "'x'")
	}

	res := est.Result()
	assert.Equal(t, uint64(9*500), res.TotalForEachExpansions)
	assert.Equal(t, VerdictOverBudget, res.Verdict, "forEach render cap breach must classify as OVER BUDGET, not UNKNOWN")

	diag := formatCostDiagnostics(res)
	assert.Contains(t, diag, "worst-case forEach expansions (4,500) exceeded render cap (2,500) across res[0] (500), res[1] (500), res[2] (500), res[3] (500), res[4] (500) (+4 more)")
}

func TestSpecEstimator_UnknownForEachMarksLoopExprUnknownForRatchet(t *testing.T) {
	env, err := cel.NewEnv(template.BaseCELExtensions(limits.CELExecutionLimits{})...)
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
	rb.SetLoop(LoopInfo{Bound: DefaultCELForEachLimit, Unknown: true, Expr: &forExpr})
	newRes := newEst.Result()

	// Loop expression itself must be marked VerdictUnknown so Ratchet Rule #1 rejects the new unknown forEach.
	require.Len(t, newRes.Resources[1].Expressions, 1)
	assert.Equal(t, VerdictUnknown, newRes.Resources[1].Expressions[0].Verdict)

	regs := newRes.Regressions(oldRes)
	require.NotEmpty(t, regs)
	viol := formatRegressionReason(regs[0])
	assert.Contains(t, viol, "resources[res-b].forEach")
	assert.Contains(t, viol, "introduced UNKNOWN cost bounds")
}

func TestSpecEstimator_EstimateCollectionSizeAndMissingBounds(t *testing.T) {
	baseOpts := append(template.BaseCELExtensions(limits.CELExecutionLimits{}),
		cel.Variable("parameters", cel.DynType),
		cel.Variable("items", cel.ListType(cel.StringType)),
		cel.Variable("other", cel.ListType(cel.StringType)),
		cel.Variable("flag", cel.BoolType),
	)
	env, err := cel.NewEnv(baseOpts...)
	require.NoError(t, err)

	roots := map[string]*apiservercel.DeclType{
		"parameters": apiservercel.NewObjectType("Parameters", map[string]*apiservercel.DeclField{
			"unbounded": {Type: apiservercel.NewListType(apiservercel.StringType, 0)},
		}),
		"items": apiservercel.NewListType(apiservercel.StringType, 10),
		"other": apiservercel.NewListType(apiservercel.StringType, 7),
		"flag":  apiservercel.BoolType,
	}
	est := NewSpecEstimator(roots)

	tests := []struct {
		name        string
		expr        string
		wantBound   uint64
		wantUnknown bool
		wantMissing bool
	}{
		{name: "bounded list", expr: "${items}", wantBound: 10},
		{name: "empty list literal", expr: "[]", wantBound: 0},
		{name: "list literal", expr: "['a', 'b', 'c']", wantBound: 3},
		{name: "map literal", expr: "{'a': 1, 'b': 2}", wantBound: 2},
		{name: "filter with inner size", expr: "items.filter(x, size(x) > 0)", wantBound: 10},
		{name: "list concatenation", expr: "items + other", wantBound: 17},
		{name: "ternary union", expr: "flag ? items : other", wantBound: 10},
		{name: "split call", expr: "'a,b,c'.split(',')", wantBound: 5},
		{name: "unbounded parameter records missing bound", expr: "${parameters.unbounded}", wantBound: maxItemsInObject(2), wantMissing: true},
		{name: "non-collection string is unknown", expr: "'hello'", wantBound: DefaultCELForEachLimit, wantUnknown: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			bound, unknown, missing := est.EstimateCollectionSize(env, tc.expr)
			assert.Equal(t, tc.wantBound, bound)
			assert.Equal(t, tc.wantUnknown, unknown)
			if tc.wantMissing {
				require.NotEmpty(t, missing)
				assert.Equal(t, "parameters.unbounded", missing[0].FieldPath)
				assert.Equal(t, "maxItems", missing[0].MissingLimit)
			}
		})
	}
}

func TestSpecEstimator_EdgeCasesAndTimeoutOutcome(t *testing.T) {
	// UnwrapCEL must not corrupt multi-expression interpolated strings.
	assert.Equal(t, "parameters.a", UnwrapCEL("${parameters.a}"))
	assert.Equal(t, "${a}-${b}", UnwrapCEL("${a}-${b}"))

	// RenderCap collects MissingBounds from ALL looped resources (not just the first).
	est := NewSpecEstimator(nil, WithBudget(10_000_000))
	r1 := est.Resource("bounded")
	r1Expr := ExpressionEstimate{FieldPath: "resources[bounded].forEach", Expression: "parameters.small", Cost: 1, Verdict: VerdictWithinBudget}
	r1.SetLoop(LoopInfo{Bound: 10, Expr: &r1Expr})

	r2 := est.Resource("unbounded")
	r2Expr := ExpressionEstimate{
		FieldPath:  "resources[unbounded].forEach",
		Expression: "parameters.big",
		Cost:       1,
		Verdict:    VerdictWithinBudget,
		MissingBounds: []MissingBound{{
			FieldPath:    "parameters.big",
			YAMLPath:     "spec.parameters.openAPIV3Schema.properties.big",
			MissingLimit: "maxItems",
			AssumedValue: 524287,
		}},
	}
	r2.SetLoop(LoopInfo{Bound: 524287, Expr: &r2Expr})

	res := est.Result()
	require.Len(t, res.Violations, 1)
	assert.Equal(t, "resources[unbounded].forEach", res.Violations[0].FieldPath, "render cap must attribute to highest-bound loop")
	assert.Equal(t, "parameters.big", res.Violations[0].Expression)

	diag := formatCostDiagnostics(res)
	assert.Contains(t, diag, `Field "parameters.big": missing maxItems`)

	// Child [] maxLength is suppressed when parent array already lacks maxItems.
	filtered := suppressRedundantChildBounds([]MissingBound{
		{FieldPath: "parameters.items", MissingLimit: "maxItems"},
		{FieldPath: "parameters.items[]", MissingLimit: "maxLength"},
		{FieldPath: "parameters.other", MissingLimit: "maxLength"},
	})
	require.Len(t, filtered, 2)
	assert.Equal(t, "parameters.items", filtered[0].FieldPath)
	assert.Equal(t, "parameters.other", filtered[1].FieldPath)

	// walkMap records UNKNOWN on malformed CEL key (nested ${...}) and combines multi-expression keys into one estimate.
	env, err := cel.NewEnv(cel.Variable("a", cel.StringType), cel.Variable("b", cel.StringType))
	require.NoError(t, err)
	raw := &runtime.RawExtension{Raw: []byte(`{"${a}-${b}": "val", "${${a}}": "bad"}`)}
	rMap := est.Resource("map-keys")
	rMap.AddTemplate(env, "template", raw)
	mapEst := rMap.build(10_000_000)
	require.Len(t, mapEst.Expressions, 2)
	// Sorted key order: "${${a}}" before "${a}-${b}"
	assert.Equal(t, VerdictUnknown, mapEst.Expressions[0].Verdict)
	assert.Equal(t, VerdictWithinBudget, mapEst.Expressions[1].Verdict)

	// runWithTimeout deadline must classify as "timeout", not "error".
	err = runWithTimeout(context.Background(), 5*time.Millisecond, func() error {
		time.Sleep(50 * time.Millisecond)
		return nil
	})
	require.Error(t, err)
	assert.Equal(t, "timeout", outcomeForError(err))
}

func TestSpecEstimatorRecordPatchOps(t *testing.T) {
	est := NewSpecEstimator(nil, WithPatchLimit(5))
	est.RecordPatchOps("patches[0]", 3)
	est.RecordPatchOps("patches[1]", 2)
	within := est.Result()
	assert.Equal(t, VerdictWithinBudget, within.Verdict)
	assert.Empty(t, within.Violations)

	est.RecordPatchOps("patches[2]", 1)
	over := est.Result()
	assert.Equal(t, VerdictOverBudget, over.Verdict)
	require.Len(t, over.Violations, 1)
	assert.Equal(t, ViolationKindPatchCap, over.Violations[0].Kind)
	assert.Equal(t, uint64(5), over.Violations[0].Limit)
	assert.Equal(t, uint64(6), over.Violations[0].Actual)
}
