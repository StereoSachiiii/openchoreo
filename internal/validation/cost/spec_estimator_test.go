// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package cost

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
	apiservercel "k8s.io/apiserver/pkg/cel"

	"github.com/openriti-platform/openriti/internal/limits"
	"github.com/openriti-platform/openriti/internal/template"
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

	forExpr := est.estimateExpr(env, est.coster, "spec.resources[worker].forEach", "'a,b,c'.split(',')")
	r.hasLoop = true
	r.loopBound = 10
	r.loopExprEst = &forExpr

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

	// A cost saturating to math.MaxUint64 classifies as VerdictOverBudget.
	assert.Equal(t, VerdictOverBudget, budgetVerdict(math.MaxUint64, DefaultCELRenderBudget, false))

	// End-to-end via SpecEstimator: saturating loop multiplication produces VerdictOverBudget.
	est := NewSpecEstimator(nil, WithBudget(1000))
	r := est.Resource("huge")
	r.hasLoop = true
	r.loopBound = math.MaxUint64 / 2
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
	// 9 resources * 1500 expansions = 13500 > DefaultCELForEachLimit (10000), all cheap expressions.
	for i := range 9 {
		r := est.Resource(ItemPath("res", i, ""))
		r.hasLoop = true
		r.loopBound = 1500
		r.AddExpr(env, ItemPath("resources", i, "")+".template.name", "'x'")
	}

	res := est.Result()
	assert.Equal(t, uint64(9*1500), res.TotalForEachExpansions)
	assert.Equal(t, VerdictOverBudget, res.Verdict, "forEach render cap breach must classify as OVER BUDGET")

	diag := formatCostDiagnostics(res)
	assert.Contains(t, diag, "worst-case forEach expansions (13,500) exceeded render cap (10,000) across res[0] (1,500), res[1] (1,500), res[2] (1,500), res[3] (1,500), res[4] (1,500) (+4 more)")
}

func TestSpecEstimator_UnboundedForEachMarksLoopExprOverBudgetForRatchet(t *testing.T) {
	env, err := cel.NewEnv(template.BaseCELExtensions()...)
	require.NoError(t, err)

	// Old template has one unbounded resource (res-a).
	oldEst := NewSpecEstimator(nil)
	ra := oldEst.Resource("res-a")
	ra.AddExpr(env, "resources[res-a].template.x", "undefinedVar")
	oldRes := oldEst.Result()
	require.Equal(t, VerdictOverBudget, oldRes.Verdict)

	// New template keeps res-a unbounded and adds res-b with an unresolvable forEach (LoopInfo.Bound == math.MaxUint64).
	newEst := NewSpecEstimator(nil)
	raNew := newEst.Resource("res-a")
	raNew.AddExpr(env, "resources[res-a].template.x", "undefinedVar")
	rb := newEst.Resource("res-b")
	forExpr := newEst.estimateExpr(env, newEst.coster, "resources[res-b].forEach", "'a,b'.split(',')")
	require.Equal(t, VerdictWithinBudget, forExpr.Verdict)
	rb.hasLoop = true
	rb.loopBound = math.MaxUint64
	rb.loopExprEst = &forExpr
	newRes := newEst.Result()

	// Loop expression itself must be marked VerdictOverBudget (unbounded) so the ratchet rejects the new unbounded forEach.
	require.Len(t, newRes.Resources[1].Expressions, 1)
	assert.Equal(t, VerdictOverBudget, newRes.Resources[1].Expressions[0].Verdict)
	assert.Equal(t, uint64(math.MaxUint64), newRes.Resources[1].Expressions[0].Cost)

	regs := newRes.Regressions(oldRes)
	require.NotEmpty(t, regs)
	viol := formatRegressionReason(regs[0])
	assert.Contains(t, viol, "resources[res-b].forEach")
	assert.Contains(t, viol, "cost unbounded")
}

func TestSpecEstimator_EstimateCollectionSizeAndMissingBounds(t *testing.T) {
	baseOpts := append(template.BaseCELExtensions(),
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
		{name: "unbounded parameter records missing bound", expr: "${parameters.unbounded}", wantBound: maxItemsInObject(MaxObjectSizeBytes, 2), wantMissing: true},
		{name: "non-collection string is unbounded", expr: "'hello'", wantBound: math.MaxUint64},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			bound, missing := est.estimateCollectionSize(env, tc.expr)
			assert.Equal(t, tc.wantBound, bound)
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
	r1.hasLoop = true
	r1.loopBound = 10
	r1.loopExprEst = &r1Expr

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
	r2.hasLoop = true
	r2.loopBound = 524287
	r2.loopExprEst = &r2Expr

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

	// walkMap records OVER BUDGET (unbounded) on malformed CEL key (nested ${...}) and combines multi-expression keys into one estimate.
	env, err := cel.NewEnv(cel.Variable("a", cel.StringType), cel.Variable("b", cel.StringType))
	require.NoError(t, err)
	raw := &runtime.RawExtension{Raw: []byte(`{"${a}-${b}": "val", "${${a}}": "bad"}`)}
	rMap := est.Resource("map-keys")
	rMap.AddTemplate(env, "template", raw)
	mapEst := rMap.build(10_000_000)
	require.Len(t, mapEst.Expressions, 2)
	// Sorted key order: "${${a}}" before "${a}-${b}"
	assert.Equal(t, VerdictOverBudget, mapEst.Expressions[0].Verdict)
	assert.Equal(t, uint64(math.MaxUint64), mapEst.Expressions[0].Cost)
	assert.Equal(t, VerdictWithinBudget, mapEst.Expressions[1].Verdict)

	// runWithTimeout deadline must classify as "timeout", not "error".
	err = runWithTimeout(context.Background(), 5*time.Millisecond, nil, nil, func() error {
		time.Sleep(50 * time.Millisecond)
		return nil
	})
	require.Error(t, err)
	assert.Equal(t, "timeout", outcomeForError(err))

	// Saturated concurrency semaphore must fail fast with throttled (429) without spawning another goroutine.
	fullSem := make(chan struct{}, 1)
	fullSem <- struct{}{}
	ran := false
	err = runWithTimeout(context.Background(), 5*time.Millisecond, fullSem, nil, func() error {
		ran = true
		return nil
	})
	require.Error(t, err)
	assert.Equal(t, "throttled", outcomeForError(err))
	assert.False(t, ran)
}

func TestSpecEstimatorRecordPatchOps(t *testing.T) {
	est := NewSpecEstimator(nil, WithLimits(limits.CELExecutionLimits{PatchLimit: 5}))
	est.RecordPatchOps("patches[0]", 3, 1)
	est.RecordPatchOps("patches[1]", 2, 1)
	within := est.Result()
	assert.Equal(t, VerdictWithinBudget, within.Verdict)
	assert.Empty(t, within.Violations)

	est.RecordPatchOps("patches[2]", 1, 1)
	over := est.Result()
	assert.Equal(t, VerdictOverBudget, over.Verdict)
	require.Len(t, over.Violations, 1)
	assert.Equal(t, ViolationKindPatchCap, over.Violations[0].Kind)
	assert.Equal(t, uint64(5), over.Violations[0].Limit)
	assert.Equal(t, uint64(6), over.Violations[0].Actual)

	// Unbounded forEach with multiple patch operations must saturate to MaxUint64 (never wrap).
	unbounded := NewSpecEstimator(nil, WithLimits(limits.CELExecutionLimits{PatchLimit: 5}))
	unbounded.RecordPatchOps("patches[0]", 2, math.MaxUint64)
	res := unbounded.Result()
	assert.Equal(t, VerdictOverBudget, res.Verdict)
	require.Len(t, res.Violations, 1)
	assert.Equal(t, uint64(math.MaxUint64), res.Violations[0].Actual)
}

func TestResolveElemDeclType_PreservingChains(t *testing.T) {
	boundedStr := apiservercel.NewSimpleTypeWithMinSize("string", cel.StringType, nil, apiservercel.MinStringSize)
	boundedStr.MaxElements = 50
	hostsList := apiservercel.NewListType(boundedStr, 10)
	params := apiservercel.NewObjectType("Parameters", map[string]*apiservercel.DeclField{
		"hosts":      {Type: hostsList},
		"nestedList": {Type: apiservercel.NewListType(hostsList, 5)},
	})
	est := NewSpecEstimator(map[string]*apiservercel.DeclType{"parameters": params})
	env, err := cel.NewEnv(template.BaseCELExtensions()...)
	require.NoError(t, err)

	// Simple path, dyn(), indexed/optional paths, and element-preserving chains must all preserve items.maxLength = 50.
	for _, expr := range []string{
		"${parameters.hosts}",
		"${dyn(parameters).hosts}",
		"${parameters.nestedList[0]}",
		`${parameters.?hosts.orValue([])}`,
		`${parameters.hosts.filter(h, h != "")}`,
		`${parameters.hosts.filter(h, h.startsWith("https://")).distinct().sort()}`,
		`${parameters.hosts.sortBy(h, h).reverse()}`,
	} {
		elem, schemaPath, fromSchema, fromMapKeys := est.resolveForEachSource(env, expr)
		require.NotNil(t, elem, "expected ElemType for %s", expr)
		assert.NotEmpty(t, schemaPath, "expected schemaPath for %s", expr)
		assert.True(t, fromSchema, "expected fromSchema for %s", expr)
		assert.False(t, fromMapKeys, "expected !fromMapKeys for %s", expr)
		assert.Equal(t, int64(50), elem.MaxElements, "expected preserved maxLength for %s", expr)
	}

	// Element-transforming .map() must NOT pretend to keep the source element type,
	// while still marking fromSchema=true so its loop variable keeps schema fail-closed semantics.
	elem, _, fromSchema, _ := est.resolveForEachSource(env, `${parameters.hosts.map(h, size(h))}`)
	assert.Nil(t, elem)
	assert.True(t, fromSchema)
}

func TestRegressions_SaturatedTemplateBlocksNewWork(t *testing.T) {
	baseBudgetViol := Violation{
		Key:    "template:budget",
		Kind:   ViolationKindTotalBudget,
		Actual: math.MaxUint64,
		Limit:  DefaultCELRenderBudget,
	}
	prev := TemplateEstimate{
		TotalCost:        math.MaxUint64,
		BoundedTotalCost: 100,
		UnboundedCount:   1,
		Verdict:          VerdictOverBudget,
		Violations:       []Violation{baseBudgetViol},
	}

	// Same saturated baseline with no new work -> allowed by ratchet.
	same := prev
	assert.Empty(t, same.Regressions(prev))

	// Adding new finite work (BoundedTotalCost 100 -> 900,100) while saturated must be flagged.
	addedFinite := prev
	addedFinite.BoundedTotalCost = 900_100
	regs := addedFinite.Regressions(prev)
	require.Len(t, regs, 1)
	assert.Equal(t, ViolationKindTotalBudget, regs[0].Current.Kind)

	// Adding a second unbounded expression/loop (UnboundedCount 1 -> 2) while saturated must be flagged.
	addedUnbounded := prev
	addedUnbounded.UnboundedCount = 2
	regs = addedUnbounded.Regressions(prev)
	require.Len(t, regs, 1)
	assert.Equal(t, ViolationKindTotalBudget, regs[0].Current.Kind)
}

func TestCostBugFixes_Layer1(t *testing.T) {
	// 1. listArgBytesAndCount fails closed to MaxUint64 on an unbounded list arg.
	coster := newDeclTypeCostEstimator(map[string]*apiservercel.DeclType{})
	unboundedListArg := pathAstNode{pathParts: []string{"unknownList"}, nodeType: types.NewListType(types.StringType)}
	bytes, elems := coster.listArgBytesAndCount(unboundedListArg)
	assert.Equal(t, uint64(math.MaxUint64), bytes)
	assert.Equal(t, uint64(math.MaxUint64), elems)

	// 2. bindLoopVar preserves inner list MaxElements when caller passes an unbounded list DeclType.
	innerList := apiservercel.NewListType(apiservercel.StringType, 7)
	paramType := apiservercel.NewObjectType("parameters", map[string]*apiservercel.DeclField{
		"matrix": apiservercel.NewDeclField("matrix", apiservercel.NewListType(innerList, 5), false, nil, nil),
	})
	env, err := cel.NewEnv(append(
		template.BaseCELExtensions(),
		EnvOptions(),
		cel.Variable("parameters", cel.DynType),
		cel.Variable("row", cel.ListType(cel.StringType)),
	)...)
	require.NoError(t, err)
	est := NewSpecEstimator(map[string]*apiservercel.DeclType{"parameters": paramType})
	scope := est.Resource("deploy")
	scope.SetForEach(env, "resources[deploy].forEach", "${parameters.matrix}", "row", apiservercel.NewListType(apiservercel.StringType, 0))
	scope.AddExpr(env, "resources[deploy].template.when", "${row.map(x, x)}")
	res := est.Result()
	assert.Equal(t, VerdictWithinBudget, res.Verdict, "bindLoopVar must preserve inner list MaxElements=7")

	// 3. Body expression ending in ".when" is still multiplied by LoopBound (Unlooped=false).
	require.Len(t, res.Resources, 1)
	var bodyWhen ExpressionEstimate
	for _, e := range res.Resources[0].Expressions {
		if e.FieldPath == "resources[deploy].template.when" {
			bodyWhen = e
		}
	}
	assert.False(t, bodyWhen.Unlooped)
	assert.GreaterOrEqual(t, res.BoundedTotalCost, bodyWhen.Cost*5, "body field ending in .when must be multiplied by LoopBound")

	// 4. truncateUTF8 never splits multi-byte runes (e.g. '•', '×').
	multiByte := strings.Repeat("•×", 100)
	trunc := truncateUTF8(multiByte, maxAdmissionWarningLineBytes)
	assert.LessOrEqual(t, len(trunc), maxAdmissionWarningLineBytes)
	assert.True(t, utf8.ValidString(trunc), "truncated warning must remain valid UTF-8")

	// 5. hasSchemaRootRef recognizes optional select, bracket index, and dyn() wrapper.
	assert.True(t, hasSchemaRootRef(`parameters.?items`))
	assert.True(t, hasSchemaRootRef(`parameters["items"]`))
	assert.True(t, hasSchemaRootRef(`dyn(parameters).items`))
	assert.False(t, hasSchemaRootRef(`metadata.annotations.map(k, k)`))
}

func TestRegressions_ThreePassShiftMatching(t *testing.T) {
	mkExpr := func(resID, fieldPath, expr string, actual uint64) Violation {
		return Violation{
			Key:        "expr:" + resID + ":" + fieldPath,
			Kind:       ViolationKindExprOverBudget,
			ResourceID: resID,
			FieldPath:  fieldPath,
			Expression: expr,
			Actual:     actual,
			Limit:      DefaultCELExpressionLimit,
		}
	}
	mkEst := func(vs ...Violation) TemplateEstimate {
		return TemplateEstimate{Verdict: VerdictOverBudget, Violations: vs}
	}

	t.Run("benign insert shifts two legacy over-budget rules with zero false regressions", func(t *testing.T) {
		oldEst := mkEst(
			mkExpr("validations", "preRenderValidations[0].rule", "exprA", 5_000_000),
			mkExpr("validations", "preRenderValidations[1].rule", "exprB", 3_000_000),
		)
		newEst := mkEst(
			mkExpr("validations", "preRenderValidations[1].rule", "exprA", 5_000_000),
			mkExpr("validations", "preRenderValidations[2].rule", "exprB", 3_000_000),
		)
		assert.Empty(t, newEst.Regressions(oldEst))
	})

	t.Run("new bad rule inserted ahead of legacy rule blames the new rule", func(t *testing.T) {
		oldEst := mkEst(mkExpr("validations", "preRenderValidations[0].rule", "exprA", 5_000_000))
		newEst := mkEst(
			mkExpr("validations", "preRenderValidations[0].rule", "exprC", 3_000_000),
			mkExpr("validations", "preRenderValidations[1].rule", "exprA", 5_000_000),
		)
		regs := newEst.Regressions(oldEst)
		require.Len(t, regs, 1)
		assert.Equal(t, "exprC", regs[0].Current.Expression)
		assert.Nil(t, regs[0].Previous)
	})

	t.Run("in-place edit at [0] while [1] is unchanged matches [0] in pass 3", func(t *testing.T) {
		oldEst := mkEst(
			mkExpr("validations", "preRenderValidations[0].rule", "exprA", 5_000_000),
			mkExpr("validations", "preRenderValidations[1].rule", "exprB", 3_000_000),
		)
		improved := mkEst(
			mkExpr("validations", "preRenderValidations[0].rule", "exprA_better", 4_000_000),
			mkExpr("validations", "preRenderValidations[1].rule", "exprB", 3_000_000),
		)
		assert.Empty(t, improved.Regressions(oldEst))

		worsened := mkEst(
			mkExpr("validations", "preRenderValidations[0].rule", "exprA_worse", 6_000_000),
			mkExpr("validations", "preRenderValidations[1].rule", "exprB", 3_000_000),
		)
		regs := worsened.Regressions(oldEst)
		require.Len(t, regs, 1)
		assert.Equal(t, "exprA_worse", regs[0].Current.Expression)
		require.NotNil(t, regs[0].Previous)
		assert.Equal(t, uint64(5_000_000), regs[0].Previous.Actual)
	})

	t.Run("duplicating a legacy over-budget expression is rejected via 1-to-1 consumption", func(t *testing.T) {
		oldEst := mkEst(mkExpr("validations", "preRenderValidations[0].rule", "exprA", 5_000_000))
		newEst := mkEst(
			mkExpr("validations", "preRenderValidations[0].rule", "exprA", 5_000_000),
			mkExpr("validations", "preRenderValidations[1].rule", "exprA", 5_000_000),
		)
		regs := newEst.Regressions(oldEst)
		require.Len(t, regs, 1)
		assert.Equal(t, "preRenderValidations[1].rule", regs[0].Current.FieldPath)
		assert.Nil(t, regs[0].Previous)
	})

	t.Run("indexed ResourceIDs (patches[i]) and resource renames match without false regressions", func(t *testing.T) {
		oldPatch := mkEst(mkExpr("patches[0]", "patches[0].operations[0].value", "exprP", 4_000_000))
		newPatch := mkEst(mkExpr("patches[1]", "patches[1].operations[0].value", "exprP", 4_000_000))
		assert.Empty(t, newPatch.Regressions(oldPatch))

		oldNamed := mkEst(mkExpr("deploy", "resources[deploy].template.a", "exprX", 4_000_000))
		renamedSame := mkEst(mkExpr("svc", "resources[svc].template.a", "exprX", 4_000_000))
		assert.Empty(t, renamedSame.Regressions(oldNamed), "renaming resource without worsening cost must be allowed")

		renamedWorse := mkEst(mkExpr("svc", "resources[svc].template.a", "exprX_worse", 5_000_000))
		regs := renamedWorse.Regressions(oldNamed)
		require.Len(t, regs, 1)
		assert.Equal(t, uint64(5_000_000), regs[0].Current.Actual)
	})

	t.Run("simultaneous list shift and expression edit succeeds when non-increasing", func(t *testing.T) {
		oldEst := mkEst(
			mkExpr("patches[0]", "patches[0].operations[0].value", "exprA", 5_000_000),
			mkExpr("patches[1]", "patches[1].operations[0].value", "exprB", 10_000_000),
		)
		shiftedAndEdited := mkEst(
			mkExpr("patches[1]", "patches[1].operations[0].value", "exprA_better", 4_000_000),
			mkExpr("patches[2]", "patches[2].operations[0].value", "exprB_better", 9_000_000),
		)
		assert.Empty(t, shiftedAndEdited.Regressions(oldEst))

		reorderedAndEdited := mkEst(
			mkExpr("patches[1]", "patches[1].operations[0].value", "exprX", 4_000_000),
			mkExpr("patches[2]", "patches[2].operations[0].value", "exprY", 8_000_000),
		)
		assert.Empty(t, reorderedAndEdited.Regressions(oldEst))

		shiftedAndWorsened := mkEst(
			mkExpr("patches[1]", "patches[1].operations[0].value", "exprA_worse", 6_000_000),
			mkExpr("patches[2]", "patches[2].operations[0].value", "exprB", 10_000_000),
		)
		regs := shiftedAndWorsened.Regressions(oldEst)
		require.Len(t, regs, 1)
		assert.Equal(t, "exprA_worse", regs[0].Current.Expression)
		require.NotNil(t, regs[0].Previous)
		assert.Equal(t, uint64(5_000_000), regs[0].Previous.Actual)
	})

	t.Run("opposite-direction in-place edits blame the regressed resource accurately", func(t *testing.T) {
		oldEst := mkEst(
			mkExpr("deploy", "resources[deploy].a", "exprA", 10_000_000),
			mkExpr("svc", "resources[svc].b", "exprB", 5_000_000),
		)
		newEst := mkEst(
			mkExpr("deploy", "resources[deploy].a", "exprA_better", 7_000_000),
			mkExpr("svc", "resources[svc].b", "exprB_worse", 8_000_000),
		)
		regs := newEst.Regressions(oldEst)
		require.Len(t, regs, 1)
		assert.Equal(t, "svc", regs[0].Current.ResourceID)
		assert.Equal(t, uint64(8_000_000), regs[0].Current.Actual)
		require.NotNil(t, regs[0].Previous)
		assert.Equal(t, uint64(5_000_000), regs[0].Previous.Actual)
	})

	t.Run("splitting one legacy violation into two cheaper violations is rejected", func(t *testing.T) {
		oldEst := mkEst(mkExpr("deploy", "resources[deploy].a", "exprA", 10_000_000))
		newEst := mkEst(
			mkExpr("deploy", "resources[deploy].a", "exprA_better", 5_000_000),
			mkExpr("svc", "resources[svc].b", "exprB_new", 4_000_000),
		)
		regs := newEst.Regressions(oldEst)
		require.Len(t, regs, 1)
		assert.Equal(t, "svc", regs[0].Current.ResourceID)
		assert.Nil(t, regs[0].Previous)
	})

	t.Run("swapped identical expressions with different costs preserve exact baselines", func(t *testing.T) {
		oldEst := mkEst(
			mkExpr("deploy", "resources[deploy].a", "exprSame", math.MaxUint64),
			mkExpr("deploy", "resources[deploy].b", "exprSame", 3_000_000),
		)
		newEst := mkEst(
			mkExpr("deploy", "resources[deploy].c", "exprSame", 3_000_000),
			mkExpr("deploy", "resources[deploy].d", "exprSame", math.MaxUint64),
		)
		assert.Empty(t, newEst.Regressions(oldEst), "3M must not steal MaxUint64 baseline from the other copy")
	})

	t.Run("singleton template:renderCap matches in pass 3 even when blamed expression changes", func(t *testing.T) {
		oldEst := mkEst(Violation{
			Key: "template:renderCap", Kind: ViolationKindRenderCap,
			Expression: "parameters.a", Actual: 15_000, Limit: DefaultCELForEachLimit,
		})
		improved := mkEst(Violation{
			Key: "template:renderCap", Kind: ViolationKindRenderCap,
			Expression: "parameters.b", Actual: 12_000, Limit: DefaultCELForEachLimit,
		})
		assert.Empty(t, improved.Regressions(oldEst), "lower renderCap with different blamed expression must be allowed")

		worsened := mkEst(Violation{
			Key: "template:renderCap", Kind: ViolationKindRenderCap,
			Expression: "parameters.b", Actual: 16_000, Limit: DefaultCELForEachLimit,
		})
		regs := worsened.Regressions(oldEst)
		require.Len(t, regs, 1)
		require.NotNil(t, regs[0].Previous)
		assert.Equal(t, uint64(15_000), regs[0].Previous.Actual)
	})

	t.Run("shifted identical expressions with different loop costs do not steal baselines", func(t *testing.T) {
		oldEst := mkEst(
			mkExpr("patches[0]", "patches[0].value", "exprSame", 5_000_000),
			mkExpr("patches[1]", "patches[1].value", "exprSame", 10_000_000),
		)
		newEst := mkEst(
			mkExpr("patches[1]", "patches[1].value", "exprSame", 5_000_000),
			mkExpr("patches[2]", "patches[2].value", "exprSame", 10_000_000),
		)
		assert.Empty(t, newEst.Regressions(oldEst))
	})

	t.Run("end-to-end SpecEstimator shift in preRenderValidations produces zero regressions", func(t *testing.T) {
		paramType := apiservercel.NewObjectType("parameters", map[string]*apiservercel.DeclField{
			"a": apiservercel.NewDeclField("a", apiservercel.NewListType(apiservercel.StringType, 0), false, nil, nil),
			"b": apiservercel.NewDeclField("b", apiservercel.NewListType(apiservercel.StringType, 0), false, nil, nil),
		})
		env, err := cel.NewEnv(append(
			template.BaseCELExtensions(),
			EnvOptions(),
			cel.Variable("parameters", cel.DynType),
		)...)
		require.NoError(t, err)

		roots := map[string]*apiservercel.DeclType{"parameters": paramType}
		oldSpec := NewSpecEstimator(roots)
		oldSpec.AddValidation(env, "preRenderValidations[0].rule", "${parameters.a.all(x, x != '')}")
		oldSpec.AddValidation(env, "preRenderValidations[1].rule", "${parameters.b.all(x, x != '')}")
		oldEst := oldSpec.Result()
		require.Equal(t, VerdictOverBudget, oldEst.Verdict)

		// Insert a cheap rule at [0], shifting both legacy over-budget rules down to [1] and [2].
		newSpec := NewSpecEstimator(roots)
		newSpec.AddValidation(env, "preRenderValidations[0].rule", "${true}")
		newSpec.AddValidation(env, "preRenderValidations[1].rule", "${parameters.a.all(x, x != '')}")
		newSpec.AddValidation(env, "preRenderValidations[2].rule", "${parameters.b.all(x, x != '')}")
		newEst := newSpec.Result()
		assert.Empty(t, newEst.Regressions(oldEst), "real SpecEstimator shift must produce zero false regressions")
	})

	t.Run("saturated baseline with shifted unbounded expr and added finite work flags budget regression only", func(t *testing.T) {
		budgetViol := Violation{Key: "template:budget", Kind: ViolationKindTotalBudget, Actual: math.MaxUint64, Limit: DefaultCELRenderBudget}
		oldEst := TemplateEstimate{
			Verdict:          VerdictOverBudget,
			TotalCost:        math.MaxUint64,
			BoundedTotalCost: 100,
			UnboundedCount:   1,
			Violations:       []Violation{mkExpr("validations", "validations[0].rule", "metadata.annotations.all(k, k != '')", math.MaxUint64), budgetViol},
		}
		newEst := TemplateEstimate{
			Verdict:          VerdictOverBudget,
			TotalCost:        math.MaxUint64,
			BoundedTotalCost: 600,
			UnboundedCount:   1,
			Violations:       []Violation{mkExpr("validations", "validations[1].rule", "metadata.annotations.all(k, k != '')", math.MaxUint64), budgetViol},
		}
		regs := newEst.Regressions(oldEst)
		require.Len(t, regs, 1)
		assert.Equal(t, ViolationKindTotalBudget, regs[0].Current.Kind)
		assert.Equal(t, uint64(600), regs[0].Current.Actual)
		require.NotNil(t, regs[0].Previous)
		assert.Equal(t, uint64(100), regs[0].Previous.Actual)
	})

	t.Run("monotonicity: fixing 1 of 2 unbounded expressions or forEach loops is allowed even as BoundedTotalCost grows", func(t *testing.T) {
		budgetViol := Violation{Key: "template:budget", Kind: ViolationKindTotalBudget, Actual: math.MaxUint64, Limit: DefaultCELRenderBudget}
		oldTwoUnbounded := TemplateEstimate{
			Verdict:          VerdictOverBudget,
			TotalCost:        math.MaxUint64,
			BoundedTotalCost: 10,
			UnboundedCount:   2,
			Violations: []Violation{
				mkExpr("res", "res.a", "expr1", math.MaxUint64),
				mkExpr("res", "res.b", "expr2", math.MaxUint64),
				budgetViol,
			},
		}
		// Author bounds expr1 so it moves from MaxUint64 into BoundedTotalCost (10 -> 510) while expr2 stays unbounded.
		fixedOne := TemplateEstimate{
			Verdict:          VerdictOverBudget,
			TotalCost:        math.MaxUint64,
			BoundedTotalCost: 510,
			UnboundedCount:   1,
			Violations: []Violation{
				mkExpr("res", "res.b", "expr2", math.MaxUint64),
				budgetViol,
			},
		}
		assert.Empty(t, fixedOne.Regressions(oldTwoUnbounded), "reducing UnboundedCount must be strict progress even when BoundedTotalCost increases")
	})

	t.Run("reflexivity: JSON key reordering and whitespace changes in RawExtension produce zero regressions", func(t *testing.T) {
		paramType := apiservercel.NewObjectType("parameters", map[string]*apiservercel.DeclField{
			"tags": apiservercel.NewDeclField("tags", apiservercel.NewListType(apiservercel.StringType, 0), false, nil, nil),
		})
		env, err := cel.NewEnv(append(
			template.BaseCELExtensions(),
			EnvOptions(),
			cel.Variable("parameters", cel.DynType),
		)...)
		require.NoError(t, err)
		roots := map[string]*apiservercel.DeclType{"parameters": paramType}

		rawA := &runtime.RawExtension{Raw: []byte(`{"a":"${parameters.tags.map(t, t)}","b":"${parameters.tags.size()}"}`)}
		rawB := &runtime.RawExtension{Raw: []byte("{\n  \"b\": \"${parameters.tags.size()}\",\n  \"a\": \"${parameters.tags.map(t, t)}\"\n}")}

		estA := NewSpecEstimator(roots)
		estA.Resource("deploy").AddTemplate(env, "resources[deploy].template", rawA)
		resA := estA.Result()
		require.Equal(t, VerdictOverBudget, resA.Verdict)

		estB := NewSpecEstimator(roots)
		estB.Resource("deploy").AddTemplate(env, "resources[deploy].template", rawB)
		resB := estB.Result()

		assert.Empty(t, resB.Regressions(resA), "reordered JSON keys / whitespace must be idempotent under ratchet")
		assert.Empty(t, resA.Regressions(resB))
	})
}

func TestReviewRegressions_FlattenSplitJoinRangeOptionalAndDifferential(t *testing.T) {
	strWithLimit := func(n int64) *apiservercel.DeclType {
		s := apiservercel.NewSimpleTypeWithMinSize("string", cel.StringType, types.String(""), apiservercel.MinStringSize)
		s.MaxElements = n
		return s
	}

	t.Run("bounded flatten in forEach resolves loop bound and element string bound", func(t *testing.T) {
		innerList := apiservercel.NewListType(strWithLimit(42), 5)
		outerList := apiservercel.NewListType(innerList, 10)
		roots := map[string]*apiservercel.DeclType{
			"parameters": apiservercel.NewObjectType("Parameters", map[string]*apiservercel.DeclField{
				"nested": {Type: outerList},
			}),
		}
		env, err := cel.NewEnv(append(
			template.BaseCELExtensions(),
			EnvOptions(),
			cel.Variable("parameters", cel.DynType),
		)...)
		require.NoError(t, err)

		est := NewSpecEstimator(roots)
		res := est.Resource("flat")
		res.SetForEach(env, "resources[flat].forEach", "${parameters.nested.flatten()}", "item", nil)
		itemEnv, err := env.Extend(cel.Variable("item", cel.StringType))
		require.NoError(t, err)
		res.AddExpr(itemEnv, "resources[flat].template.hash", "${riti_hash(item)}")

		out := est.Result()
		require.Len(t, out.Resources, 1)
		assert.Equal(t, uint64(50), out.Resources[0].LoopBound, "flatten of 10x5 list must yield loopBound 50")
		assert.Equal(t, VerdictWithinBudget, out.Verdict)
		for _, expr := range out.Resources[0].Expressions {
			assert.Empty(t, expr.MissingBounds, "bounded flattened string must not report missing maxLength")
		}
	})

	t.Run("lists.range enforces configured ListsRangeLimit statically", func(t *testing.T) {
		cfg := limits.CELExecutionLimits{ListsRangeLimit: 5}
		env, err := cel.NewEnv(append(
			template.BaseCELExtensions(template.WithListsRangeLimit(cfg.ListsRangeLimit)),
			EnvOptions(),
		)...)
		require.NoError(t, err)

		estOK := NewSpecEstimator(nil, WithLimits(cfg))
		estOK.Resource("ok").AddExpr(env, "ok.trivial", "${lists.range(0)}")
		estOK.Resource("ok").AddExpr(env, "ok.atLimit", "${lists.range(5)}")
		assert.Equal(t, VerdictWithinBudget, estOK.Result().Verdict)

		estOver := NewSpecEstimator(nil, WithLimits(cfg))
		estOver.Resource("over").AddExpr(env, "over.aboveLimit", "${lists.range(6)}")
		assert.Equal(t, VerdictOverBudget, estOver.Result().Verdict)
	})

	t.Run("split limit bounds min(len+1, limit) and prices list allocation", func(t *testing.T) {
		roots := map[string]*apiservercel.DeclType{
			"parameters": apiservercel.NewObjectType("Parameters", map[string]*apiservercel.DeclField{
				"a": {Type: strWithLimit(1)},
			}),
		}
		env, err := cel.NewEnv(append(
			template.BaseCELExtensions(),
			EnvOptions(),
			cel.Variable("parameters", cel.DynType),
		)...)
		require.NoError(t, err)

		est := NewSpecEstimator(roots)
		bound, _ := est.estimateCollectionSize(env, `${parameters.a.split(",", 2)}`)
		assert.Equal(t, uint64(2), bound, `maxLength=1 split(",", 2) can produce 2 items`)

		estZero := NewSpecEstimator(roots)
		boundZero, _ := estZero.estimateCollectionSize(env, `${parameters.a.split(",", 0)}`)
		assert.Equal(t, uint64(0), boundZero)
	})

	t.Run("differential: sortBy, distinct, json.encode, and join never underestimate runtime", func(t *testing.T) {
		tags := make([]any, 990)
		for i := range tags {
			tags[i] = "abcdefghij"
		}
		paramObj := apiservercel.NewObjectType("Parameters", map[string]*apiservercel.DeclField{
			"tags": {Type: apiservercel.NewListType(strWithLimit(10), 990)},
			"s":    {Type: strWithLimit(10)},
		})
		roots := map[string]*apiservercel.DeclType{"parameters": paramObj}
		provider := apiservercel.NewDeclTypeProvider(paramObj)
		baseOpts := append(template.BaseCELExtensions(), EnvOptions())
		baseEnv, err := cel.NewEnv(baseOpts...)
		require.NoError(t, err)
		providerOpts, err := provider.EnvOptions(baseEnv.CELTypeProvider())
		require.NoError(t, err)
		env, err := baseEnv.Extend(append(providerOpts, cel.Variable("parameters", paramObj.CelType()))...)
		require.NoError(t, err)

		// sortBy and distinct on 990 10-char strings exceed 2,000,000 at runtime; static must also exceed 2,000,000.
		for _, expr := range []string{
			`${parameters.tags.sortBy(t, string(t))}`,
			`${parameters.tags.distinct()}`,
			`${json.encode("a")}`,
		} {
			est := NewSpecEstimator(roots)
			est.Resource("r").AddExpr(env, "r.expr", expr)
			out := est.Result()
			assert.Equal(t, VerdictOverBudget, out.Verdict, "static estimate must reject %s", expr)
		}

		// join("") on 990 10-char strings must be >= runtime cost (~10,003).
		estJoin := NewSpecEstimator(roots)
		estJoin.Resource("r").AddExpr(env, "r.join", `${parameters.tags.join("")}`)
		outJoin := estJoin.Result()
		assert.Equal(t, VerdictWithinBudget, outJoin.Verdict)
		assert.GreaterOrEqual(t, outJoin.TotalCost, uint64(10_003), "join static cost must not undercut runtime traversal")

		// Trivial versions on small bounded lists pass both static and runtime.
		smallRoots := map[string]*apiservercel.DeclType{
			"parameters": apiservercel.NewObjectType("Parameters", map[string]*apiservercel.DeclField{
				"tags": {Type: apiservercel.NewListType(strWithLimit(10), 5)},
			}),
		}
		estSmall := NewSpecEstimator(smallRoots)
		estSmall.Resource("r").AddExpr(env, "r.sort", `${parameters.tags.sortBy(t, string(t))}`)
		estSmall.Resource("r").AddExpr(env, "r.dist", `${parameters.tags.distinct()}`)
		estSmall.Resource("r").AddExpr(env, "r.join", `${parameters.tags.join(",")}`)
		assert.Equal(t, VerdictWithinBudget, estSmall.Result().Verdict)

		// Verify engine runtime agrees on trivial input.
		eng := template.NewEngine()
		rendered, err := eng.Render(context.Background(), "${parameters.tags.join(',')}", map[string]any{
			"parameters": map[string]any{"tags": []any{"a", "b"}},
		})
		require.NoError(t, err)
		assert.Equal(t, "a,b", rendered)
		_ = tags
	})

	t.Run("optional chains: trivial and nested bounded optional paths", func(t *testing.T) {
		itemObj := apiservercel.NewObjectType("Item", map[string]*apiservercel.DeclField{
			"label": {Type: strWithLimit(32)},
		})
		nestedObj := apiservercel.NewObjectType("Nested", map[string]*apiservercel.DeclField{
			"items": {Type: apiservercel.NewListType(itemObj, 10)},
		})
		roots := map[string]*apiservercel.DeclType{
			"parameters": apiservercel.NewObjectType("Parameters", map[string]*apiservercel.DeclField{
				"name":   {Type: strWithLimit(64)},
				"count":  {Type: apiservercel.IntType},
				"flag":   {Type: apiservercel.BoolType},
				"nested": {Type: nestedObj},
			}),
		}
		env, err := cel.NewEnv(append(
			template.BaseCELExtensions(),
			EnvOptions(),
			cel.Variable("parameters", cel.DynType),
		)...)
		require.NoError(t, err)

		est := NewSpecEstimator(roots)
		r := est.Resource("opt")
		r.AddExpr(env, "opt.trivialStr", `${parameters.?name.orValue("default")}`)
		r.AddExpr(env, "opt.trivialInt", `${parameters.?count.orValue(1)}`)
		r.AddExpr(env, "opt.trivialBool", `${parameters.?flag.orValue(false)}`)
		r.AddExpr(env, "opt.chainedList", `${parameters.?nested.?items.orValue([]).map(x, x.?label.orValue(""))}`)
		r.AddExpr(env, "opt.optIndex", `${parameters.?nested.?items[?0].?label.orValue("none")}`)
		r.AddExpr(env, "opt.dynOpt", `${dyn(parameters).nested.?items.orValue([]).map(x, x)}`)

		out := est.Result()
		assert.Equal(t, VerdictWithinBudget, out.Verdict)
		for _, expr := range out.Resources[0].Expressions {
			assert.Empty(t, expr.MissingBounds)
		}
	})

	t.Run("trivial expressions and optional operators (hasValue, or, optMap, has, unbounded optional)", func(t *testing.T) {
		nestedObj := apiservercel.NewObjectType("Nested", map[string]*apiservercel.DeclField{
			"bounded":   {Type: apiservercel.NewListType(strWithLimit(16), 8)},
			"unbounded": {Type: apiservercel.NewListType(apiservercel.StringType, 0)},
		})
		roots := map[string]*apiservercel.DeclType{
			"parameters": apiservercel.NewObjectType("Parameters", map[string]*apiservercel.DeclField{
				"name":   {Type: strWithLimit(32)},
				"count":  {Type: apiservercel.IntType},
				"nested": {Type: nestedObj},
			}),
		}
		env, err := cel.NewEnv(append(
			template.BaseCELExtensions(),
			EnvOptions(),
			cel.Variable("parameters", cel.DynType),
		)...)
		require.NoError(t, err)

		est := NewSpecEstimator(roots)
		r := est.Resource("triv")
		r.AddExpr(env, "triv.litStr", `${"hello"}`)
		r.AddExpr(env, "triv.litInt", `${42}`)
		r.AddExpr(env, "triv.litBool", `${true}`)
		r.AddExpr(env, "triv.ident", `${parameters.name}`)
		r.AddExpr(env, "triv.add", `${parameters.count + 1}`)
		r.AddExpr(env, "triv.has", `${has(parameters.nested.bounded)}`)
		r.AddExpr(env, "triv.hasVal", `${parameters.?name.hasValue()}`)
		r.AddExpr(env, "triv.or", `${parameters.?name.or(optional.of("fallback")).value()}`)
		r.AddExpr(env, "triv.optMap", `${parameters.?name.optMap(n, n + "-svc").orValue("default")}`)
		r.AddExpr(env, "triv.optIdx2", `${parameters.?nested.?bounded[?0].orValue("")}`)

		out := est.Result()
		assert.Equal(t, VerdictWithinBudget, out.Verdict)
		for _, expr := range out.Resources[0].Expressions {
			assert.Empty(t, expr.MissingBounds, "bounded/trivial expr %s should have no missing bounds", expr.FieldPath)
		}

		// Optional chain over an unbounded list must still fail closed and record MissingBounds.
		estUnb := NewSpecEstimator(roots)
		estUnb.Resource("unb").AddExpr(env, "unb.optList", `${parameters.?nested.?unbounded.orValue([]).map(x, x)}`)
		outUnb := estUnb.Result()
		assert.Equal(t, VerdictOverBudget, outUnb.Verdict)
		assert.NotEmpty(t, outUnb.Resources[0].Expressions[0].MissingBounds)
	})

	t.Run("flatten(0) preserves outer list bound and flatten(2) descends two element levels", func(t *testing.T) {
		lvl3 := apiservercel.NewListType(strWithLimit(20), 5)
		lvl2 := apiservercel.NewListType(lvl3, 4)
		lvl1 := apiservercel.NewListType(lvl2, 3)
		roots := map[string]*apiservercel.DeclType{
			"parameters": apiservercel.NewObjectType("Parameters", map[string]*apiservercel.DeclField{
				"cube": {Type: lvl1},
			}),
		}
		env, err := cel.NewEnv(append(
			template.BaseCELExtensions(),
			EnvOptions(),
			cel.Variable("parameters", cel.DynType),
		)...)
		require.NoError(t, err)

		est0 := NewSpecEstimator(roots)
		est0.Resource("f0").SetForEach(env, "resources[f0].forEach", "${parameters.cube.flatten(0)}", "item", nil)
		// flatten(0) binds item to lvl2 (list), not string.
		elemType0, _, _, _ := est0.resolveForEachSource(env, "${parameters.cube.flatten(0)}")
		require.NotNil(t, elemType0)
		assert.True(t, elemType0.IsList(), "flatten(0) must keep inner element as list")

		est2 := NewSpecEstimator(roots)
		elemType2, elemPath2, _, _ := est2.resolveForEachSource(env, "${parameters.cube.flatten(2)}")
		require.NotNil(t, elemType2)
		assert.Equal(t, int64(20), elemType2.MaxElements, "flatten(2) must descend to leaf string with maxLength=20")
		assert.Equal(t, []string{"parameters", "cube", "@items", "@items", "@items"}, elemPath2)

		// Huge flatten depth literal must be capped so it cannot OOM or hang admission.
		estHuge := NewSpecEstimator(roots)
		elemTypeHuge, _, _, _ := estHuge.resolveForEachSource(env, "${parameters.cube.flatten(1000000000)}")
		assert.Nil(t, elemTypeHuge)
	})
}
