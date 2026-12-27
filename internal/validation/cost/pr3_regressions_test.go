// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package cost

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/ext"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/net"
	apiservercel "k8s.io/apiserver/pkg/cel"

	"github.com/openriti-platform/openriti/internal/limits"
	"github.com/openriti-platform/openriti/internal/template"
	"github.com/openriti-platform/openriti/internal/validation/decltype"
)

func buildCostTestEnv(t *testing.T, roots map[string]*apiservercel.DeclType) *cel.Env {
	t.Helper()
	var declTypes []*apiservercel.DeclType
	for _, dt := range roots {
		if dt != nil {
			declTypes = append(declTypes, dt)
		}
	}
	provider := apiservercel.NewDeclTypeProvider(declTypes...)
	baseEnv, err := cel.NewEnv(append(template.BaseCELExtensions(), ext.Bindings(), EnvOptions())...)
	require.NoError(t, err)
	opts, err := provider.EnvOptions(baseEnv.CELTypeProvider())
	require.NoError(t, err)
	for name, dt := range roots {
		if dt != nil {
			opts = append(opts, cel.Variable(name, dt.CelType()))
		} else {
			opts = append(opts, cel.Variable(name, cel.DynType))
		}
	}
	env, err := baseEnv.Extend(opts...)
	require.NoError(t, err)
	return env
}

// TestPR3Regressions_OverloadCompleteness verifies that every custom OverloadCostEstimate
// override in EnvOptions is self-contained (never returning nil to drop to cost 1).
func TestPR3Regressions_OverloadCompleteness(t *testing.T) {
	itemObj := apiservercel.NewObjectType("Item", map[string]*apiservercel.DeclField{
		"name": {Type: decltype.StringTypeWithLimit(16)},
	})
	params := apiservercel.NewObjectType("Parameters", map[string]*apiservercel.DeclField{
		"n":            {Type: apiservercel.IntType},
		"bigList":      {Type: apiservercel.NewListType(apiservercel.IntType, 1000)},
		"raw":          {Type: apiservercel.NewListType(apiservercel.DynType, 50)},
		"nestedLists":  {Type: apiservercel.NewListType(apiservercel.NewListType(apiservercel.IntType, 20), 20)},
		"shortStr":     {Type: decltype.StringTypeWithLimit(100)},
		"hugeStr":      {Type: apiservercel.StringType},
		"shortStrings": {Type: apiservercel.NewListType(decltype.StringTypeWithLimit(10), 20)},
		"items":        {Type: apiservercel.NewListType(itemObj, 20)},
		"unboundedMap": {Type: apiservercel.NewMapType(apiservercel.StringType, apiservercel.StringType, 0)},
		"boundedMap":   {Type: apiservercel.NewMapType(decltype.StringTypeWithLimit(16), decltype.StringTypeWithLimit(16), 5)},
	})
	roots := map[string]*apiservercel.DeclType{
		"parameters": params,
		"resource":   nil,
	}
	env := buildCostTestEnv(t, roots)

	t.Run("lists.range literal above limit and dynamic arg fail closed / charge full limit", func(t *testing.T) {
		estOver := NewSpecEstimator(roots)
		estOver.Resource("r").AddExpr(env, "r.a", `${lists.range(10000).map(i, lists.range(10000))}`)
		assert.Equal(t, VerdictOverBudget, estOver.Result().Verdict)

		estDyn := NewSpecEstimator(roots)
		estDyn.Resource("r").AddExpr(env, "r.b", `${lists.range(parameters.n).map(i, lists.range(parameters.n))}`)
		assert.Equal(t, VerdictOverBudget, estDyn.Result().Verdict)

		// Small literal lists.range(5) remains bounded and within budget.
		estSmall := NewSpecEstimator(roots)
		estSmall.Resource("r").AddExpr(env, "r.c", `${lists.range(5).map(i, i + 1)}`)
		assert.Equal(t, VerdictWithinBudget, estSmall.Result().Verdict)
	})

	t.Run("flatten literal outer list with large inner lists charges full flattened length", func(t *testing.T) {
		est := NewSpecEstimator(roots)
		est.Resource("r").AddExpr(env, "r.f", `${[parameters.bigList, parameters.bigList].flatten().map(x, [parameters.bigList, parameters.bigList].flatten())}`)
		out := est.Result()
		assert.Equal(t, VerdictOverBudget, out.Verdict, "got cost=%d exprs=%+v", out.TotalCost, out.Resources[0].Expressions)

		estSmall := NewSpecEstimator(roots)
		estSmall.Resource("r").AddExpr(env, "r.s", `${[[1, 2], [3, 4]].flatten().map(x, x + 1)}`)
		assert.Equal(t, VerdictWithinBudget, estSmall.Result().Verdict)
	})

	t.Run("split empty string produces 1 element and negative limit keeps len+1", func(t *testing.T) {
		// "".split(",") returns [""] (size 1, NOT 0), so nested bombs inside .map cannot vanish.
		estEmpty := NewSpecEstimator(roots)
		estEmpty.Resource("r").AddExpr(env, "r.e", `${"".split(",").map(s, parameters.bigList.map(a, parameters.bigList.map(b, a + b)))}`)
		outEmpty := estEmpty.Result()
		assert.Equal(t, VerdictOverBudget, outEmpty.Verdict, "got cost=%d exprs=%+v", outEmpty.TotalCost, outEmpty.Resources[0].Expressions)

		// Negative limit in 3-arg split(-1) means unlimited splits (101 items), NOT 0 or 1.
		estNeg := NewSpecEstimator(roots)
		estNeg.Resource("r").AddExpr(env, "r.n", `${parameters.shortStr.split("", -1).map(x, parameters.shortStr.split("", -1).map(y, parameters.shortStr.split("", -1).map(z, z)))}`)
		assert.Equal(t, VerdictOverBudget, estNeg.Result().Verdict)
	})

	t.Run("distinct fails closed on composite list/map/struct elements", func(t *testing.T) {
		estDyn := NewSpecEstimator(roots)
		estDyn.Resource("r").AddExpr(env, "r.d", `${parameters.raw.distinct()}`)
		assert.Equal(t, VerdictOverBudget, estDyn.Result().Verdict)

		estNested := NewSpecEstimator(roots)
		estNested.Resource("r").AddExpr(env, "r.l", `${parameters.nestedLists.distinct()}`)
		assert.Equal(t, VerdictOverBudget, estNested.Result().Verdict)

		// Scalar bounded string list distinct stays within budget.
		estScalar := NewSpecEstimator(roots)
		estScalar.Resource("r").AddExpr(env, "r.ok", `${parameters.shortStrings.distinct()}`)
		assert.Equal(t, VerdictWithinBudget, estScalar.Result().Verdict)
	})

	t.Run("sortBy inspects key strings in args[0], not target elements", func(t *testing.T) {
		// Sorting bounded objects by a small key field must stay WITHIN BUDGET.
		estObjs := NewSpecEstimator(roots)
		estObjs.Resource("r").AddExpr(env, "r.objs", `${parameters.items.sortBy(i, i.name)}`)
		assert.Equal(t, VerdictWithinBudget, estObjs.Result().Verdict)

		// Sorting short strings by an unbounded key string must be OVER BUDGET.
		estHugeKey := NewSpecEstimator(roots)
		estHugeKey.Resource("r").AddExpr(env, "r.huge", `${parameters.shortStrings.sortBy(s, parameters.hugeStr)}`)
		assert.Equal(t, VerdictOverBudget, estHugeKey.Result().Verdict)
	})

	t.Run("transformMapEntry fails closed on unbounded value map insertion", func(t *testing.T) {
		estBypass := NewSpecEstimator(roots)
		estBypass.Resource("r").AddExpr(env, "r.tme", `${[1, 2].transformMapEntry(i, x, parameters.unboundedMap)}`)
		assert.Equal(t, VerdictOverBudget, estBypass.Result().Verdict)

		// Legitimate single-entry map literal transformMapEntry stays within budget.
		estLegit := NewSpecEstimator(roots)
		estLegit.Resource("r").AddExpr(env, "r.ok", `${parameters.items.transformMapEntry(i, item, {item.name: "ok"})}`)
		assert.Equal(t, VerdictWithinBudget, estLegit.Result().Verdict)
	})
}

// TestPR3Regressions_CallCostsAndOptionalFailClosed verifies orValue fail-closed,
// string/bytes conversions, UTF-8 rune expansion, dyn(list) in riti_generate_name,
// join traversal, format() fail-closed, and resource.* optional/flatten bounds.
func TestPR3Regressions_CallCostsAndOptionalFailClosed(t *testing.T) {
	params := apiservercel.NewObjectType("Parameters", map[string]*apiservercel.DeclField{
		"unboundedList": {Type: apiservercel.NewListType(apiservercel.StringType, 0)},
		"unboundedStr":  {Type: apiservercel.StringType},
		"boundedStr":    {Type: decltype.StringTypeWithLimit(64)},
		"boundedParts":  {Type: apiservercel.NewListType(decltype.StringTypeWithLimit(100), 10)},
		"emptyParts":    {Type: apiservercel.NewListType(decltype.StringTypeWithLimit(0), 200)},
		"num":           {Type: apiservercel.IntType},
		"escaped": {Type: apiservercel.NewObjectType("Escaped", map[string]*apiservercel.DeclField{
			"app__dash__name": {Type: apiservercel.StringType},
		})},
	})
	applied := apiservercel.NewMapType(
		apiservercel.StringType,
		apiservercel.NewObjectType("AppliedEntry", map[string]*apiservercel.DeclField{
			"status": {Type: apiservercel.DynType},
		}),
		10,
	)
	roots := map[string]*apiservercel.DeclType{
		"parameters": params,
		"applied":    applied,
		"resource":   nil,
	}
	env := buildCostTestEnv(t, roots)

	t.Run("optional.none().orValue(unbounded) fails closed in expr and forEach", func(t *testing.T) {
		est := NewSpecEstimator(roots)
		est.Resource("r").AddExpr(env, "r.e", `${optional.none().orValue(parameters.unboundedList).map(x, x)}`)
		assert.Equal(t, VerdictOverBudget, est.Result().Verdict)

		estLoop := NewSpecEstimator(roots)
		estLoop.Resource("r").SetForEach(env, "r.forEach", `${optional.none().orValue(parameters.unboundedList)}`, "item", nil)
		out := estLoop.Result()
		assert.Equal(t, VerdictOverBudget, out.Verdict)
		assert.Equal(t, uint64((MaxObjectSizeBytes-2)/3), out.Resources[0].LoopBound)
	})

	t.Run("string() identity forwarding, dyn scalar >= 24, applied dyn = 1.5MiB, format() fail-closed", func(t *testing.T) {
		coster := newDeclTypeCostEstimator(roots)

		ast1, issues := env.Compile(`string(parameters.unboundedStr).lowerAscii()`)
		require.NoError(t, issues.Err())
		c1, err := env.EstimateCost(ast1, coster)
		require.NoError(t, err)
		assert.Greater(t, c1.Max, uint64(150_000), "string(unboundedStr) must forward 1.5 MiB ComputedSize")

		ast2, issues := env.Compile(`"%s".format([parameters.unboundedStr]).lowerAscii()`)
		require.NoError(t, issues.Err())
		c2, err := env.EstimateCost(ast2, coster)
		require.NoError(t, err)
		assert.Greater(t, c2.Max, uint64(150_000), "unpathed format() without ComputedSize must fail closed, not shrink to 253")

		ast3, issues := env.Compile(`string(dyn(parameters.num)).lowerAscii()`)
		require.NoError(t, issues.Err())
		c3, err := env.EstimateCost(ast3, coster)
		require.NoError(t, err)
		assert.GreaterOrEqual(t, c3.Max, uint64(8), "string(dyn(int64)) must account for up to 24 formatted bytes")

		ast4, issues := env.Compile(`string(applied.db.status.message)`)
		require.NoError(t, issues.Err())
		c4, err := env.EstimateCost(ast4, coster)
		require.NoError(t, err)
		assert.Greater(t, c4.Max, uint64(150_000), "string(applied.db.status.message) must not cap at MaxAppliedResources=100")
	})

	t.Run("riti_generate_name dyn(list), unknown dyn, output length >= 8, and UTF-8 4x schema runes", func(t *testing.T) {
		coster := newDeclTypeCostEstimator(roots)

		astDynList, issues := env.Compile(`riti_generate_name(dyn(parameters.unboundedList))`)
		require.NoError(t, issues.Err())
		coster.prepareAST(astDynList.NativeRep())
		cDynList, err := env.EstimateCost(astDynList, coster)
		require.NoError(t, err)
		assert.Greater(t, cDynList.Max, uint64(1_000_000_000_000), "dyn(unboundedList) must price full list bytes, not scalar string")

		astUnknownDyn, issues := env.Compile(`riti_generate_name(applied.db.status)`)
		require.NoError(t, issues.Err())
		coster.prepareAST(astUnknownDyn.NativeRep())
		cUnknownDyn, err := env.EstimateCost(astUnknownDyn, coster)
		require.NoError(t, err)
		assert.Equal(t, uint64(math.MaxUint64), cUnknownDyn.Max, "unknown dyn could hold an unbounded list")

		// riti_generate_name("") returns an 8-byte hash ("e3b0c442"); chaining .lowerAscii() must price >= 8 bytes.
		astEmpty, issues := env.Compile(`riti_generate_name("").lowerAscii()`)
		require.NoError(t, issues.Err())
		cEmpty, err := env.EstimateCost(astEmpty, coster)
		require.NoError(t, err)
		assert.GreaterOrEqual(t, cEmpty.Max, uint64(4))

		// riti_hash on a 64-rune schema string must apply 4x UTF-8 expansion (64*4=256 bytes -> traversal 26 + 1 = 27).
		astHash, issues := env.Compile(`riti_hash(parameters.boundedStr)`)
		require.NoError(t, issues.Err())
		cHash, err := env.EstimateCost(astHash, coster)
		require.NoError(t, err)
		assert.GreaterOrEqual(t, cHash.Max, uint64(27), "64-rune schema string can be 256 UTF-8 bytes")
	})

	t.Run("join empty-string list charges element traversal cost", func(t *testing.T) {
		coster := newDeclTypeCostEstimator(roots)
		ast, issues := env.Compile(`parameters.emptyParts.join("")`)
		require.NoError(t, issues.Err())
		c, err := env.EstimateCost(ast, coster)
		require.NoError(t, err)
		assert.GreaterOrEqual(t, c.Max, uint64(22), "200 empty elements must still pay ceil((200+1)*0.1) = 21 traversal")
	})

	t.Run("resource.* optional select and flatten use 2500 collection ceiling, not 253", func(t *testing.T) {
		coster := newDeclTypeCostEstimator(roots)
		ast, issues := env.Compile(`resource.?items.orValue([]).map(x, x)`)
		require.NoError(t, issues.Err())
		c, err := env.EstimateCost(ast, coster)
		require.NoError(t, err)
		assert.Greater(t, c.Max, uint64(2_000), "resource.?items must use 2,500 collection fallback, not 253")
	})

	t.Run("escaped OpenAPI property name resolves DeclType and unescapes YAMLPath", func(t *testing.T) {
		coster, rec := newDeclTypeCostEstimator(roots).withRecorder()
		ast, issues := env.Compile(`parameters.escaped.app__dash__name.lowerAscii()`)
		require.NoError(t, issues.Err())
		coster.prepareAST(ast.NativeRep())
		c, err := env.EstimateCost(ast, coster)
		require.NoError(t, err)
		assert.Greater(t, c.Max, uint64(150_000))
		require.NotEmpty(t, rec.bounds)
		assert.Contains(t, rec.bounds[0].YAMLPath, "properties.app-name")
		assert.NotContains(t, rec.bounds[0].YAMLPath, "__dash__")
	})
}

// TestPR3Regressions_LexicalScopeMapKeysAndForEach verifies lexical scoping of iter vars,
// map-key vs map-value bounds, root shadowing, unpathed schema forEach, MapEntry binding,
// trailing comments in forEach, and deduped MissingBounds.
func TestPR3Regressions_LexicalScopeMapKeysAndForEach(t *testing.T) {
	params := apiservercel.NewObjectType("Parameters", map[string]*apiservercel.DeclField{
		"unboundedStr": {Type: apiservercel.StringType},
		"smallMap":     {Type: apiservercel.NewMapType(apiservercel.StringType, decltype.StringTypeWithLimit(4), 10)},
		"boundedList":  {Type: apiservercel.NewListType(decltype.StringTypeWithLimit(8), 5)},
		"unboundedObj": {Type: apiservercel.NewMapType(
			decltype.StringTypeWithLimit(16),
			apiservercel.NewObjectType("Val", map[string]*apiservercel.DeclField{
				"items": {Type: apiservercel.NewListType(apiservercel.StringType, 0)},
			}),
			5,
		)},
		"nestedList": {Type: apiservercel.NewListType(apiservercel.NewListType(apiservercel.StringType, 0), 5)},
	})
	meta := apiservercel.NewObjectType("Metadata", map[string]*apiservercel.DeclField{
		"name": {Type: decltype.StringTypeWithLimit(253)},
	})
	roots := map[string]*apiservercel.DeclType{
		"parameters": params,
		"metadata":   meta,
		"resource":   nil,
	}
	env := buildCostTestEnv(t, roots)

	t.Run("unrelated empty comprehension cannot poison optMap or cel.bind variable", func(t *testing.T) {
		coster := newDeclTypeCostEstimator(roots)
		astOpt, issues := env.Compile(`[].exists(x, true) || optional.of(parameters.unboundedStr).optMap(x, x.lowerAscii()).hasValue()`)
		require.NoError(t, issues.Err())
		cOpt, err := env.EstimateCost(astOpt, coster)
		require.NoError(t, err)
		assert.Greater(t, cOpt.Max, uint64(150_000))

		astBind, issues := env.Compile(`[].exists(x, true) || cel.bind(x, parameters.unboundedStr, x.lowerAscii() == "a")`)
		require.NoError(t, issues.Err())
		cBind, err := env.EstimateCost(astBind, coster)
		require.NoError(t, err)
		assert.Greater(t, cBind.Max, uint64(150_000))
	})

	t.Run("map key comprehensions use @keys (unbounded) rather than @values (4 bytes)", func(t *testing.T) {
		coster := newDeclTypeCostEstimator(roots)
		for _, expr := range []string{
			`parameters.smallMap.map(k, k).join(",")`,
			`parameters.smallMap.filter(k, true).join(",")`,
			`parameters.smallMap.transformList(k, v, k).join(",")`,
		} {
			ast, issues := env.Compile(expr)
			require.NoError(t, issues.Err())
			c, err := env.EstimateCost(ast, coster)
			require.NoError(t, err)
			assert.Greater(t, c.Max, uint64(1_000_000), "map keys are unbounded for %s", expr)
		}
	})

	t.Run("comprehension shadowing resource or metadata does not hijack platform root", func(t *testing.T) {
		est := NewSpecEstimator(roots)
		est.Resource("r").AddExpr(env, "r.s", `${[parameters.unboundedStr].all(resource, resource.lowerAscii() == "a")}`)
		out := est.Result()
		assert.Greater(t, out.TotalCost, uint64(150_000), "shadowed resource iter var must not inherit 253-byte platform fallback")
	})

	t.Run("forEach shadowing resource uses schema bounds and trailing comment compiles", func(t *testing.T) {
		est := NewSpecEstimator(roots)
		est.Resource("r").SetForEach(env, "r.forEach", "${parameters.boundedList // comment}", "resource", nil)
		out := est.Result()
		assert.Equal(t, uint64(5), out.Resources[0].LoopBound, "trailing // comment must not comment out closing paren in size()")

		// Unpathed schema forEach (.map) keeps schema root semantics (1.5 MiB for unbounded strings).
		estUnpathed := NewSpecEstimator(roots)
		estUnpathed.Resource("r").SetForEach(env, "r.forEach", "${parameters.boundedList.map(x, parameters.unboundedStr)}", "item", nil)
		bodyEnv, err := env.Extend(cel.Variable("item", cel.StringType))
		require.NoError(t, err)
		estUnpathed.Resource("r").AddExpr(bodyEnv, "r.val", "${item.lowerAscii()}")
		outUnpathed := estUnpathed.Result()
		assert.Greater(t, outUnpathed.TotalCost, uint64(750_000), "unpathed schema forEach var must keep 1.5 MiB ceiling, not 253 B")
	})

	t.Run("map.filter(k, pred) forEach binds key type, not value type", func(t *testing.T) {
		est := NewSpecEstimator(roots)
		elem, _, fromSchema, fromMapKeys := est.resolveForEachSource(env, "${parameters.smallMap.filter(k, k != '')}")
		require.NotNil(t, elem)
		assert.True(t, fromSchema)
		assert.True(t, fromMapKeys)
		assert.Equal(t, int64(0), elem.MaxElements, "map.filter yields keys (unbounded), not values (maxLength=4)")
	})

	t.Run("non-MapEntry object with value field preserves value segment in schema path", func(t *testing.T) {
		objWithValue := apiservercel.NewObjectType("Entry", map[string]*apiservercel.DeclField{
			"value": {Type: apiservercel.StringType},
		})
		entryRoots := map[string]*apiservercel.DeclType{
			"parameters": apiservercel.NewObjectType("Parameters", map[string]*apiservercel.DeclField{
				"entries": {Type: apiservercel.NewListType(objWithValue, 5)},
			}),
			"entry": objWithValue,
		}
		entryEnv := buildCostTestEnv(t, entryRoots)
		coster, rec := newDeclTypeCostEstimator(entryRoots).
			withRootType("entry", objWithValue, []string{"parameters", "entries", pathSegItems}, true).
			withRecorder()
		ast, issues := entryEnv.Compile(`entry.value.lowerAscii()`)
		require.NoError(t, issues.Err())
		coster.prepareAST(ast.NativeRep())
		_, err := entryEnv.EstimateCost(ast, coster)
		require.NoError(t, err)
		require.NotEmpty(t, rec.bounds)
		assert.Contains(t, rec.bounds[0].FieldPath, ".value")
	})

	t.Run("duplicate MissingBounds are deduplicated in walkString", func(t *testing.T) {
		est := NewSpecEstimator(roots)
		raw := &runtime.RawExtension{Raw: []byte(`{"s":"${parameters.unboundedStr.lowerAscii()}-${parameters.unboundedStr.lowerAscii()}"}`)}
		est.Resource("r").AddTemplate(env, "r", raw)
		out := est.Result()
		require.Len(t, out.Resources[0].Expressions, 1)
		assert.Len(t, out.Resources[0].Expressions[0].MissingBounds, 1)
	})
}

// TestPR3Regressions_RatchetWatchdogAndWarnings verifies saturated patch/render/budget ratchets,
// big.Int finite saturation, UnboundedCount-drop smuggling, BodyMultiplier diagnostics, shared
// watchdog deadline, and kube-apiserver Warning header compliance.
func TestPR3Regressions_RatchetWatchdogAndWarnings(t *testing.T) {
	t.Run("saturated renderCap and patchCap detect regressions", func(t *testing.T) {
		prev := TemplateEstimate{
			Verdict:                  VerdictOverBudget,
			TotalForEachExpansions:   math.MaxUint64,
			UnboundedForEachCount:    1,
			BoundedForEachExpansions: 10,
			TotalPatchOps:            math.MaxUint64,
			UnboundedPatchCount:      1,
			BoundedPatchOps:          5,
			Violations: []Violation{
				{Key: "template:renderCap", Kind: ViolationKindRenderCap, Actual: math.MaxUint64, Limit: 500},
				{Key: "template:patchCap", Kind: ViolationKindPatchCap, Actual: math.MaxUint64, Limit: 500},
			},
		}
		moreRender := prev
		moreRender.BoundedForEachExpansions = 20
		assert.NotEmpty(t, moreRender.Regressions(prev))

		morePatch := prev
		morePatch.BoundedPatchOps = 10
		assert.NotEmpty(t, morePatch.Regressions(prev))
	})

	t.Run("saturated BoundedTotalCost uses exact big.Int comparison", func(t *testing.T) {
		halfMax := uint64(math.MaxUint64/2) + 100
		prev := TemplateEstimate{
			Verdict:          VerdictOverBudget,
			TotalCost:        math.MaxUint64,
			BoundedTotalCost: math.MaxUint64,
			UnboundedCount:   1,
			Resources: []ResourceEstimate{
				{ID: "r1", Expressions: []ExpressionEstimate{{Cost: halfMax}, {Cost: halfMax}}},
			},
			Violations: []Violation{{Key: "template:budget", Kind: ViolationKindTotalBudget, Actual: math.MaxUint64, Limit: DefaultCELRenderBudget}},
		}
		cur := prev
		cur.Resources = []ResourceEstimate{
			{ID: "r1", Expressions: []ExpressionEstimate{{Cost: halfMax}, {Cost: halfMax}, {Cost: 1_000_000}}},
		}
		assert.NotEmpty(t, cur.Regressions(prev), "adding finite cost when BoundedTotalCost is already MaxUint64 must regress")
	})

	t.Run("UnboundedCount decrease catches smuggled finite work while allowing legitimate loop fix", func(t *testing.T) {
		prev := TemplateEstimate{
			Verdict:          VerdictOverBudget,
			TotalCost:        math.MaxUint64,
			BoundedTotalCost: 500,
			UnboundedCount:   2,
			Resources: []ResourceEstimate{
				{ID: "r1", HasLoop: true, LoopBound: math.MaxUint64, Expressions: []ExpressionEstimate{
					{Cost: 100}, {Cost: 100}, {Cost: 100}, {Cost: 100}, {Cost: 100},
				}},
				{ID: "r2", HasLoop: true, LoopBound: math.MaxUint64},
			},
			Violations: []Violation{{Key: "template:budget", Kind: ViolationKindTotalBudget, Actual: math.MaxUint64, Limit: DefaultCELRenderBudget}},
		}

		// Legitimate fix of r1's loop (5 body exprs * 10 = 5,000) -> allowed!
		legit := prev
		legit.UnboundedCount = 1
		legit.BoundedTotalCost = 5_000
		legit.Resources = []ResourceEstimate{
			{ID: "r1", HasLoop: true, LoopBound: 10, Expressions: prev.Resources[0].Expressions},
			prev.Resources[1],
		}
		assert.Empty(t, legit.Regressions(prev))

		// Smuggling 5 x 1.9M finite expressions into unrelated r3 while fixing r1 -> rejected!
		smuggle := legit
		smuggle.BoundedTotalCost = 5_000 + 5*1_900_000
		smuggle.Resources = append(smuggle.Resources, ResourceEstimate{
			ID: "r3",
			Expressions: []ExpressionEstimate{
				{Cost: 1_900_000}, {Cost: 1_900_000}, {Cost: 1_900_000}, {Cost: 1_900_000}, {Cost: 1_900_000},
			},
		})
		assert.NotEmpty(t, smuggle.Regressions(prev))
	})

	t.Run("BodyMultiplier appears in cumulative contributor diagnostics", func(t *testing.T) {
		est := TemplateEstimate{
			TotalCost: 600,
			Resources: []ResourceEstimate{
				{ID: "p1", HasLoop: true, LoopBound: 3, BodyMultiplier: 2, Expressions: []ExpressionEstimate{
					{FieldPath: "spec.patches[0]", Expression: "${a}", Cost: 100},
				}},
			},
		}
		lines := formatCumulativeContributors(est, 5)
		require.NotEmpty(t, lines)
		assert.Contains(t, strings.Join(lines, "\n"), "× 6 iterations = 600")
	})

	t.Run("watchdog shares a single deadline across semaphore wait and execution", func(t *testing.T) {
		sem := make(chan struct{}, 1)
		sem <- struct{}{} // saturate shared semaphore
		defer func() { <-sem }()

		checker := NewWebhookCostChecker(
			WithMode(ModeEnforce),
			WithTimeout(40*time.Millisecond),
			WithSemaphore(sem),
		)
		start := time.Now()
		_, err := checker.CheckCreate(context.Background(), "ComponentType", "test", func(opts ...Option) (TemplateEstimate, error) {
			return TemplateEstimate{Verdict: VerdictWithinBudget}, nil
		})
		elapsed := time.Since(start)
		require.Error(t, err)
		assert.Less(t, elapsed, 150*time.Millisecond, "semaphore wait must respect 40ms shared timeout instead of blocking for 200ms")
	})

	t.Run("all emitted admission warnings satisfy Kubernetes net.NewWarningHeader", func(t *testing.T) {
		nasty := "spec.resources[0].template.data[\"a\tb\rc\x1bd\ne\"]: " + strings.Repeat("x", 300) + "\xff"
		est := TemplateEstimate{
			Verdict:   VerdictOverBudget,
			TotalCost: 5_000_000,
			Violations: []Violation{{
				Key:        "expr:r:" + nasty,
				Kind:       ViolationKindExprOverBudget,
				ResourceID: "res\t\x1b\nid",
				FieldPath:  nasty,
				Expression: "${parameters[\"\t\r\x1b\n\"]}",
				Actual:     5_000_000,
				Limit:      DefaultCELExpressionLimit,
				MissingBounds: []MissingBound{{
					FieldPath:    nasty,
					YAMLPath:     "spec.parameters.openAPIV3Schema.properties." + nasty,
					MissingLimit: "maxLength",
					AssumedValue: DefaultMaxLength,
					Remediation:  "Add maxLength: 100\n  example:\t\x1bval",
				}},
			}},
		}
		checker := NewWebhookCostChecker(WithMode(ModeWarn))
		warnings, err := checker.CheckCreate(context.Background(), "ComponentType", "bad", func(opts ...Option) (TemplateEstimate, error) {
			return est, nil
		})
		require.NoError(t, err)
		require.NotEmpty(t, warnings)
		for _, w := range warnings {
			assert.True(t, utf8.ValidString(w))
			for _, r := range w {
				assert.False(t, unicode.IsControl(r), "warning contains control rune %U: %q", r, w)
			}
			_, hdrErr := net.NewWarningHeader(299, "", w)
			assert.NoError(t, hdrErr, "warning failed net.NewWarningHeader: %q", w)
		}

		// Check regression warning formatting via CheckUpdate as well.
		regWarnings, err := checker.CheckUpdate(
			context.Background(),
			"ComponentType",
			"bad",
			func(opts ...Option) (TemplateEstimate, error) { return TemplateEstimate{Verdict: VerdictWithinBudget}, nil },
			func(opts ...Option) (TemplateEstimate, error) { return est, nil },
		)
		require.NoError(t, err)
		require.NotEmpty(t, regWarnings)
		for _, w := range regWarnings {
			_, hdrErr := net.NewWarningHeader(299, "", w)
			assert.NoError(t, hdrErr, "regression warning failed net.NewWarningHeader: %q", w)
		}
	})

	t.Run("synthetic scope ID collisions cannot bypass finiteSmuggled ratchet", func(t *testing.T) {
		prev := TemplateEstimate{
			Verdict:          VerdictOverBudget,
			TotalCost:        math.MaxUint64,
			BoundedTotalCost: 10,
			UnboundedCount:   2,
			Resources: []ResourceEstimate{
				{ID: "validations", Synthetic: false, HasLoop: true, LoopBound: math.MaxUint64},
				{ID: "other", Synthetic: false, Expressions: []ExpressionEstimate{{Cost: math.MaxUint64}}},
				{ID: "validations", Synthetic: true, Expressions: []ExpressionEstimate{{Cost: 10}}},
			},
			Violations: []Violation{{Key: "template:budget", Kind: ViolationKindTotalBudget, Actual: math.MaxUint64, Limit: DefaultCELRenderBudget}},
		}
		// Fix "other" (UnboundedCount 2->1) while smuggling 3x 650K finite cost into synthetic "validations"
		// even though user resource ID == "validations" had an unbounded loop!
		cur := TemplateEstimate{
			Verdict:          VerdictOverBudget,
			TotalCost:        math.MaxUint64,
			BoundedTotalCost: 1_950_010,
			UnboundedCount:   1,
			Resources: []ResourceEstimate{
				{ID: "validations", Synthetic: false, HasLoop: true, LoopBound: math.MaxUint64},
				{ID: "other", Synthetic: false, Expressions: []ExpressionEstimate{{Cost: 10}}},
				{ID: "validations", Synthetic: true, Expressions: []ExpressionEstimate{{Cost: 650_000}, {Cost: 650_000}, {Cost: 650_000}}},
			},
			Violations: []Violation{{Key: "template:budget", Kind: ViolationKindTotalBudget, Actual: math.MaxUint64, Limit: DefaultCELRenderBudget}},
		}
		assert.NotEmpty(t, cur.Regressions(prev))
	})

	t.Run("saturated renderCap and patchCap finite regressions use accurate phrasing", func(t *testing.T) {
		checker := NewWebhookCostChecker(WithMode(ModeEnforce))
		renderViol := Violation{Key: "template:renderCap", Kind: ViolationKindRenderCap, Actual: math.MaxUint64, Limit: 10_000}
		_, err := checker.CheckUpdate(
			context.Background(), "ComponentType", "sat-rc",
			func(...Option) (TemplateEstimate, error) {
				return TemplateEstimate{
					Verdict: VerdictOverBudget, TotalCost: 100,
					TotalForEachExpansions: math.MaxUint64, BoundedForEachExpansions: 5, UnboundedForEachCount: 1,
					Violations: []Violation{renderViol},
				}, nil
			},
			func(...Option) (TemplateEstimate, error) {
				return TemplateEstimate{
					Verdict: VerdictOverBudget, TotalCost: 100,
					TotalForEachExpansions: math.MaxUint64, BoundedForEachExpansions: 10, UnboundedForEachCount: 1,
					Violations: []Violation{renderViol},
				}, nil
			},
		)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "bounded forEach expansions regressed from 5 to 10")
		assert.NotContains(t, err.Error(), "10 exceeded render cap 10,000")
	})

	t.Run("applied/externalRefs dynamic CR subtrees, non-schema forEach string, and split()[i] bounds", func(t *testing.T) {
		applied := apiservercel.NewMapType(
			apiservercel.StringType,
			apiservercel.NewObjectType("AppliedEntry", map[string]*apiservercel.DeclField{
				"status": {Type: apiservercel.DynType},
			}),
			1,
		)
		extRefs := apiservercel.NewMapType(apiservercel.StringType, apiservercel.DynType, 1)
		roots := map[string]*apiservercel.DeclType{
			"applied":      applied,
			"externalRefs": extRefs,
			"svc":          decltype.StringTypeWithLimit(507),
		}
		env := buildCostTestEnv(t, roots)

		// 1. applied.db.status.blob.split('') uses 1.5 MiB string ceiling (not 100 or 253).
		estSplit := NewSpecEstimator(roots)
		estSplit.Resource("r").AddExpr(env, "r.ready", `${applied.db.status.blob.split('').map(c, [c == 'a', c == 'b', c == 'c']).size() > 0}`)
		assert.Equal(t, VerdictOverBudget, estSplit.Result().Verdict)

		// 2. externalRefs['creds'].spec.data quadratic map uses 2,500 collection ceiling (not 100).
		estQuad := NewSpecEstimator(roots)
		estQuad.Resource("r").AddExpr(env, "r.quad", `${externalRefs['creds'].spec.data.map(a, externalRefs['creds'].spec.data.map(b, a.k + b.k)).size()}`)
		assert.Equal(t, VerdictOverBudget, estQuad.Result().Verdict)

		// 3. Non-schema computed forEach loop var string uses 1.5 MiB ceiling (not 253 bytes).
		estLoop := NewSpecEstimator(roots)
		r := estLoop.Resource("r")
		r.SetForEach(env, "r.forEach", `${[lists.range(500).map(i, 'aaaaaaaaaa').join()]}`, "big", apiservercel.StringType)
		bodyEnv, err := env.Extend(cel.Variable("big", cel.StringType))
		require.NoError(t, err)
		r.AddExpr(bodyEnv, "r.body", `${string(lists.range(20).exists(i, big.contains('needle')))}`)
		assert.Equal(t, VerdictOverBudget, estLoop.Result().Verdict)

		// 4. svc.split("/")[1] + "." + svc.split("/")[0] stays bounded (never 5.5 quintillion!).
		estIdx := NewSpecEstimator(roots)
		estIdx.Resource("r").AddExpr(env, "r.host", `${svc.split("/")[1] + "." + svc.split("/")[0] + ".svc.cluster.local"}`)
		outIdx := estIdx.Result()
		assert.Equal(t, VerdictWithinBudget, outIdx.Verdict)
		assert.Less(t, outIdx.TotalCost, uint64(5_000))
	})

	t.Run("ExplicitZeroBound (maxItems/maxProperties/maxLength: 0) estimates as O(1) with zero MissingBounds", func(t *testing.T) {
		zeroStr := *apiservercel.StringType
		zeroStr.MaxElements = limits.ExplicitZeroBound
		rootsZero := map[string]*apiservercel.DeclType{
			"parameters": apiservercel.NewObjectType("Parameters", map[string]*apiservercel.DeclField{
				"items":  {Type: apiservercel.NewListType(&zeroStr, limits.ExplicitZeroBound)},
				"labels": {Type: apiservercel.NewMapType(apiservercel.StringType, &zeroStr, limits.ExplicitZeroBound)},
			}),
		}
		envZero := buildCostTestEnv(t, rootsZero)

		estZero := NewSpecEstimator(rootsZero)
		r := estZero.Resource("r")
		r.AddExpr(envZero, "r.quad", `${parameters.items.map(a, parameters.items.map(b, a + b)).size()}`)
		r.AddExpr(envZero, "r.map", `${parameters.labels.map(k, parameters.labels[k]).size()}`)
		outZero := estZero.Result()
		assert.Equal(t, VerdictWithinBudget, outZero.Verdict)
		assert.Less(t, outZero.TotalCost, uint64(500))
		for _, expr := range outZero.Resources[0].Expressions {
			assert.Empty(t, expr.MissingBounds, "ExplicitZeroBound must never emit MissingBounds for %s", expr.FieldPath)
		}

		// Relaxing maxItems: 0 -> 2000 on UPDATE must be rejected as a regression (not waived by ratchet).
		rootsBig := map[string]*apiservercel.DeclType{
			"parameters": apiservercel.NewObjectType("Parameters", map[string]*apiservercel.DeclField{
				"items": {Type: apiservercel.NewListType(decltype.StringTypeWithLimit(16), 2000)},
			}),
		}
		envBig := buildCostTestEnv(t, rootsBig)
		estBig := NewSpecEstimator(rootsBig)
		estBig.Resource("r").AddExpr(envBig, "r.quad", `${parameters.items.map(a, parameters.items.map(b, a + b)).size()}`)
		outBig := estBig.Result()
		assert.Equal(t, VerdictOverBudget, outBig.Verdict)
		assert.NotEmpty(t, outBig.Regressions(outZero))
	})
}
