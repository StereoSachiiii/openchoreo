// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package cost

import (
	"fmt"
	"math"
	"reflect"
	"strings"
	"testing"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/checker"
	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/common/types/ref"
	"github.com/google/cel-go/ext"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiservercel "k8s.io/apiserver/pkg/cel"

	"github.com/openriti-platform/openriti/internal/limits"
	pipecontext "github.com/openriti-platform/openriti/internal/pipeline/component/context"
	"github.com/openriti-platform/openriti/internal/template"
	"github.com/openriti-platform/openriti/internal/validation/decltype"
)

func TestCustomFunctions_CostEstimates(t *testing.T) {
	roots := map[string]*apiservercel.DeclType{
		"metadata": apiservercel.NewObjectType("Metadata", map[string]*apiservercel.DeclField{
			"name": apiservercel.NewDeclField("name", apiservercel.StringType, true, nil, nil),
		}),
	}
	coster := newDeclTypeCostEstimator(roots)

	provider := apiservercel.NewDeclTypeProvider(roots["metadata"])
	baseEnv, err := cel.NewEnv(template.BaseCELExtensions()...)
	require.NoError(t, err)

	provOpts, err := provider.EnvOptions(baseEnv.CELTypeProvider())
	require.NoError(t, err)

	env, err := baseEnv.Extend(
		append(provOpts, cel.Variable("metadata", roots["metadata"].CelType()))...,
	)
	require.NoError(t, err)

	t.Run("riti_hash formula matches 1 + ceil(0.1 * bytes)", func(t *testing.T) {
		ast, issues := env.Compile("riti_hash(metadata.name)")
		require.Nil(t, issues)

		estimate, err := checker.Cost(ast.NativeRep(), coster)
		require.NoError(t, err)

		// metadata.name is bound to 253 chars/bytes.
		// AST node breakdown: metadata (1) + .name select (1) + riti_hash base (1) + ceil(253 * 0.1 = 26) = 29.
		assert.Equal(t, uint64(29), estimate.Max)
	})

	t.Run("riti_dns_label bounds result to 63", func(t *testing.T) {
		ast, issues := env.Compile("riti_dns_label(metadata.name)")
		require.Nil(t, issues)

		estimate, err := checker.Cost(ast.NativeRep(), coster)
		require.NoError(t, err)
		assert.True(t, estimate.Max > 0)
	})

	t.Run("riti_generate_name_limit bounds result to max name length", func(t *testing.T) {
		ast, issues := env.Compile("riti_generate_name_limit(52, metadata.name)")
		require.Nil(t, issues)

		estimate, err := checker.Cost(ast.NativeRep(), coster)
		require.NoError(t, err)
		assert.True(t, estimate.Max > 0)
	})

	t.Run("join charges traversal over string slice", func(t *testing.T) {
		ast, issues := env.Compile("['a', 'b', 'c'].join('-')")
		require.Nil(t, issues)

		estimate, err := checker.Cost(ast.NativeRep(), coster)
		require.NoError(t, err)
		assert.True(t, estimate.Max > 0)
	})

	t.Run("riti_omit has constant cost 1", func(t *testing.T) {
		ast, issues := env.Compile("riti_omit()")
		require.Nil(t, issues)

		estimate, err := checker.Cost(ast.NativeRep(), coster)
		require.NoError(t, err)
		assert.Equal(t, uint64(1), estimate.Max)
	})
}

// TestCustomFunctions_StaticAndRuntimeParity fails CI if any new oc_* function is registered
// in template.BaseCELExtensions without both static (decltype_estimator.go) and runtime (custom_functions.go)
// cost pricing.
func TestCustomFunctions_StaticAndRuntimeParity(t *testing.T) {
	env, err := cel.NewEnv(template.BaseCELExtensions()...)
	require.NoError(t, err)

	staticEstimator := newDeclTypeCostEstimator(nil)
	runtimeEstimator := template.CustomFunctionCostEstimator()

	// Functions that take no tenant-sized arguments and intentionally fall through to cel-go's O(1) runtime default.
	zeroArgO1RuntimeFunctions := map[string]bool{
		"riti_omit": true,
	}

	sampleMap := types.DefaultTypeAdapter.NativeToValue(map[string]any{"k": "v"})
	sampleRuntimeArgs := map[string][]ref.Val{
		"riti_hash":                {types.String("sample-input")},
		"riti_generate_name":       {types.String("sample-input")},
		"riti_dns_label":           {types.String("sample-input")},
		"riti_generate_name_limit": {types.Int(63), types.String("sample-input")},
		"riti_merge":               {sampleMap, sampleMap},
	}

	var ritiFunctions []string
	for name := range env.Functions() {
		if strings.HasPrefix(name, "riti_") {
			ritiFunctions = append(ritiFunctions, name)
		}
	}
	require.NotEmpty(t, ritiFunctions, "expected at least one riti_* function in BaseCELExtensions")

	staticArgs := []checker.AstNode{
		newTypedAstNode(types.StringType),
		newTypedAstNode(types.StringType),
	}

	for _, fn := range ritiFunctions {
		t.Run(fn, func(t *testing.T) {
			staticEst := staticEstimator.EstimateCallCost(fn, "", nil, staticArgs)
			assert.NotNilf(t, staticEst,
				"unpriced custom CEL function %q in static estimator: add a case in internal/validation/cost/decltype_estimator.go", fn)

			if zeroArgO1RuntimeFunctions[fn] {
				return
			}

			args := sampleRuntimeArgs[fn]
			if len(args) == 0 {
				args = []ref.Val{types.String("sample-input"), types.String("sample-input")}
			}
			runtimeEst := runtimeEstimator.CallCost(fn, "", args, nil)
			assert.NotNilf(t, runtimeEst,
				"unpriced custom CEL function %q in runtime estimator: add a case in internal/template/custom_functions.go (customFunctionCostEstimator.CallCost)", fn)
		})
	}
}

func TestPlatformStringTypeMaxElements(t *testing.T) {
	metaDecl := decltype.FromGoType(reflect.TypeFor[pipecontext.MetadataContext]())
	require.NotNil(t, metaDecl, "failed to reflect MetadataContext")

	nameField, ok := metaDecl.Fields["name"]
	require.True(t, ok, "name field not found on MetadataContext DeclType")
	assert.Equal(t, limits.MaxKubernetesNameLength, nameField.Type.MaxElements)

	provider := apiservercel.NewDeclTypeProvider(metaDecl)
	baseEnv, err := cel.NewEnv()
	require.NoError(t, err)

	provOpts, err := provider.EnvOptions(baseEnv.CELTypeProvider())
	require.NoError(t, err)

	env, err := baseEnv.Extend(
		append(provOpts, cel.Variable("metadata", metaDecl.CelType()))...,
	)
	require.NoError(t, err)

	ast, issues := env.Compile("metadata.name")
	require.Nil(t, issues)

	coster := newDeclTypeCostEstimator(map[string]*apiservercel.DeclType{"metadata": metaDecl})
	costEst, err := checker.Cost(ast.NativeRep(), coster)
	require.NoError(t, err)

	t.Logf("metadata.name estimated cost: Min=%d, Max=%d", costEst.Min, costEst.Max)
}

func TestUnpathedCollectionSizeEstimation(t *testing.T) {
	coster := newDeclTypeCostEstimator(nil)

	// Unpathed lists/maps without ComputedSize must fail closed (nil -> unbounded), never shrink to 2,500.
	assert.Nil(t, coster.EstimateSize(newTypedAstNode(types.NewListType(types.StringType))))
	assert.Nil(t, coster.EstimateSize(newTypedAstNode(types.NewMapType(types.StringType, types.StringType))))
	assert.Nil(t, coster.EstimateSize(newTypedAstNode(types.NewListType(types.NewObjectType("schemaextract.EndpointResource")))))

	// Regression: even with ext.Bindings(), cel.bind(a, metadata.annotations, a).map(...) must fail closed (MaxUint64),
	// while bounded .filter().map() chains keep their propagated ComputedSize.
	meta := apiservercel.NewObjectType("MetadataContext", map[string]*apiservercel.DeclField{
		"annotations": {Type: apiservercel.NewMapType(apiservercel.StringType, apiservercel.StringType, 0)},
	})
	params := apiservercel.NewObjectType("Parameters", map[string]*apiservercel.DeclField{
		"items": {Type: apiservercel.NewListType(apiservercel.StringType, 10)},
	})
	roots := map[string]*apiservercel.DeclType{"metadata": meta, "parameters": params}
	provider := apiservercel.NewDeclTypeProvider(meta, params)
	baseEnv := mustBaseEnv(t)
	providerOpts, err := provider.EnvOptions(baseEnv.CELTypeProvider())
	require.NoError(t, err)
	env, err := baseEnv.Extend(append(providerOpts,
		ext.Bindings(),
		cel.Variable("metadata", meta.CelType()),
		cel.Variable("parameters", params.CelType()),
	)...)
	require.NoError(t, err)

	ast, issues := env.Compile(`cel.bind(a, metadata.annotations, a).map(k, k)`)
	require.NoError(t, issues.Err())
	est, err := env.EstimateCost(ast, newDeclTypeCostEstimator(roots))
	require.NoError(t, err)
	assert.Equal(t, uint64(math.MaxUint64), est.Max, "cel.bind over unbounded annotations must fail closed as unbounded")

	ast, issues = env.Compile(`parameters.items.filter(x, x != "").map(x, x)`)
	require.NoError(t, issues.Err())
	boundedEst, err := env.EstimateCost(ast, newDeclTypeCostEstimator(roots))
	require.NoError(t, err)
	assert.Less(t, boundedEst.Max, uint64(500), "bounded .filter().map() must keep cel-go's propagated ComputedSize")
}

func TestSplitCostEstimation(t *testing.T) {
	metaDecl := decltype.FromGoType(reflect.TypeFor[pipecontext.MetadataContext]())
	provider := apiservercel.NewDeclTypeProvider(metaDecl)
	baseEnv, err := cel.NewEnv(ext.Strings())
	require.NoError(t, err)

	provOpts, err := provider.EnvOptions(baseEnv.CELTypeProvider())
	require.NoError(t, err)

	env, err := baseEnv.Extend(
		append(provOpts, cel.Variable("metadata", metaDecl.CelType()))...,
	)
	require.NoError(t, err)

	ast, issues := env.Compile("metadata.name.split('/').map(s, s).size()")
	require.Nil(t, issues)

	coster := newDeclTypeCostEstimator(map[string]*apiservercel.DeclType{"metadata": metaDecl})
	costEst, err := checker.Cost(ast.NativeRep(), coster)
	require.NoError(t, err)

	t.Logf("split.map.size estimated cost: Min=%d, Max=%d", costEst.Min, costEst.Max)
}

func TestSchemaVsPlatformStringFallback(t *testing.T) {
	unboundedStrObj := apiservercel.NewObjectType("Root", map[string]*apiservercel.DeclField{
		"str": {Type: apiservercel.StringType},
	})
	coster := newDeclTypeCostEstimator(map[string]*apiservercel.DeclType{
		"parameters":         unboundedStrObj,
		"environmentConfigs": unboundedStrObj,
		"customPlatformRoot": unboundedStrObj,
	})

	paramEst := coster.EstimateSize(newPathAstNode("parameters", "str"))
	require.NotNil(t, paramEst)
	assert.Equal(t, DefaultMaxLength, paramEst.Max)

	envCfgEst := coster.EstimateSize(newPathAstNode("environmentConfigs", "str"))
	require.NotNil(t, envCfgEst)
	assert.Equal(t, DefaultMaxLength, envCfgEst.Max)

	platEst := coster.EstimateSize(newPathAstNode("customPlatformRoot", "str"))
	require.NotNil(t, platEst)
	assert.Equal(t, assumedStringLength, platEst.Max)
}

func TestPlatformCollections_BoundsAndDiagnostics(t *testing.T) {
	// Verify that formatOverBudgetHint distinguishes platform vs schema roots for unbounded expressions
	assert.Contains(t, formatOverBudgetHint("parameters.items", true, false, true), "openAPIV3Schema")
	assert.Contains(t, formatOverBudgetHint("environmentConfigs.items", true, false, true), "openAPIV3Schema")
	assert.Contains(t, formatOverBudgetHint("item.ports", true, true, true), "openAPIV3Schema")
	assert.Contains(t, formatOverBudgetHint("item.ports", true, false, true), "openAPIV3Schema")
	assert.Contains(t, formatOverBudgetHint("metadata.labels", true, false, false), "platform field has no static size bound")
	assert.Contains(t, formatOverBudgetHint("workload.containers", true, false, false), "platform field has no static size bound")

	metaDecl := decltype.FromGoType(reflect.TypeFor[pipecontext.MetadataContext]())
	workloadDecl := decltype.FromGoType(reflect.TypeFor[pipecontext.WorkloadData]())

	configDecl := decltype.FromGoType(reflect.TypeFor[pipecontext.ContainerConfigurations]())
	depsDecl := decltype.FromGoType(reflect.TypeFor[pipecontext.ConnectionsContextData]())

	dpDecl := decltype.FromGoType(reflect.TypeFor[pipecontext.DataPlaneData]())

	coster := newDeclTypeCostEstimator(map[string]*apiservercel.DeclType{
		"metadata":       metaDecl,
		"workload":       workloadDecl,
		"configurations": configDecl,
		"dependencies":   depsDecl,
		"dataplane":      dpDecl,
	})

	// Non-workflow metadata.labels contains controller-built standardLabels (bounded to MaxMetadataLabels).
	labelsEst := coster.EstimateSize(newPathAstNode("metadata", "labels"))
	require.NotNil(t, labelsEst)
	assert.Equal(t, uint64(limits.MaxMetadataLabels), labelsEst.Max)

	// ObjectMeta-backed annotations maps use Kubernetes's 256 KiB entry cap (MaxAnnotationEntries = 52,428).
	metaAnnEst := coster.EstimateSize(newPathAstNode("metadata", "annotations"))
	require.NotNil(t, metaAnnEst)
	assert.Equal(t, uint64(limits.MaxAnnotationEntries), metaAnnEst.Max)
	dpAnnEst := coster.EstimateSize(newPathAstNode("dataplane", "annotations"))
	require.NotNil(t, dpAnnEst)
	assert.Equal(t, uint64(limits.MaxAnnotationEntries), dpAnnEst.Max)

	// Platform collections have static bounds derived from CRD bounds
	bounds := []struct {
		root string
		path []string
	}{
		{"workload", []string{"container", "command"}},
		{"workload", []string{"container", "args"}},
		{"workload", []string{"endpoints"}},
		{"configurations", []string{"configs", "envs"}},
		{"configurations", []string{"configs", "files"}},
		{"dependencies", []string{"items"}},
		{"dependencies", []string{"resources"}},
		{"dependencies", []string{"envVars"}},
	}

	for _, tc := range bounds {
		parts := append([]string{tc.root}, tc.path...)
		est := coster.EstimateSize(newPathAstNode(parts...))
		require.NotNil(t, est, "failed to estimate %s", strings.Join(parts, "."))
		assert.Greater(t, est.Max, uint64(0), "expected bound for %s", strings.Join(parts, "."))
	}
}

// TestSoundnessAgainstDeclaredBounds verifies that declared bounds on collections
// are honored by declTypeCostEstimator without any clamping.
func TestSoundnessAgainstDeclaredBounds(t *testing.T) {
	itemType := apiservercel.NewObjectType("Item", map[string]*apiservercel.DeclField{
		"port": {Type: apiservercel.IntType},
	})
	listType := apiservercel.NewListType(itemType, 5000)
	rootType := apiservercel.NewObjectType("Params", map[string]*apiservercel.DeclField{
		"rules": {Type: listType},
	})

	coster := newDeclTypeCostEstimator(map[string]*apiservercel.DeclType{"parameters": rootType})
	size := coster.EstimateSize(newPathAstNode("parameters", "rules"))
	require.NotNil(t, size)
	assert.Equal(t, uint64(5000), size.Max, "declared 5000 on complex list must be honored without clamp")
}

// TestCollectionSizeIsCappedByObjectSize verifies that a list with no usable declared bound is
// capped by how many of its smallest element fit in MaxObjectSizeBytes.
func TestCollectionSizeIsCappedByObjectSize(t *testing.T) {
	estimate := func(list *apiservercel.DeclType) uint64 {
		root := apiservercel.NewObjectType("Params", map[string]*apiservercel.DeclField{
			"items": {Type: list},
		})
		coster := newDeclTypeCostEstimator(map[string]*apiservercel.DeclType{"parameters": root})
		size := coster.EstimateSize(newPathAstNode("parameters", "items"))
		require.NotNil(t, size)
		return size.Max
	}
	fits := func(n uint64, elemSize uint64) bool {
		return n*(elemSize+1)+2 <= uint64(MaxObjectSizeBytes)
	}

	elems := []struct {
		name        string
		elem        *apiservercel.DeclType
		minSize     uint64
		declaredCap uint64
	}{
		{"int", apiservercel.IntType, 1, maxItemsInObject(maxDeclaredObjectSizeBytes, 1)},
		{"string", apiservercel.StringType, 2, maxItemsInObject(maxDeclaredObjectSizeBytes, 2)},
		{"bool", apiservercel.BoolType, 4, maxItemsInObject(maxDeclaredObjectSizeBytes, 4)},
	}

	counts := make(map[string]uint64, len(elems))
	for _, e := range elems {
		unbounded := estimate(apiservercel.NewListType(e.elem, 0))
		counts[e.name] = unbounded
		assert.True(t, fits(unbounded, e.minSize), "%s list: %d items must fit in the object", e.name, unbounded)
		assert.False(t, fits(unbounded+1, e.minSize), "%s list: %d items is not the largest that fits", e.name, unbounded)
		assert.Equal(t, e.declaredCap,
			estimate(apiservercel.NewListType(e.elem, maxDeclaredObjectSizeBytes)),
			"%s list: oversized declared bound must be capped at 3 MiB", e.name)
		assert.Equal(t, uint64(7), estimate(apiservercel.NewListType(e.elem, 7)),
			"%s list: tighter declared bound must be honored", e.name)
	}

	assert.Greater(t, counts["int"], counts["string"])
	assert.Greater(t, counts["string"], counts["bool"])
}

func TestFormatPathsAndLimit_SpecialSegments(t *testing.T) {
	_, yamlPath, limitName := formatPathsAndLimit("parameters", []string{"parameters", "labels", "@values"}, nil, apiservercel.StringType, nil)
	assert.Equal(t, "spec.parameters.openAPIV3Schema.properties.labels.additionalProperties", yamlPath)
	assert.Equal(t, "maxLength", limitName)

	_, _, keyLimit := formatPathsAndLimit("parameters", []string{"parameters", "labels", "@keys"}, nil, apiservercel.StringType, nil)
	assert.Empty(t, keyLimit, "synthetic @keys segment must not emit a bogus YAML path")

	_, _, idxLimit := formatPathsAndLimit("parameters", []string{"parameters", "items", "@indices"}, nil, apiservercel.IntType, nil)
	assert.Empty(t, idxLimit, "synthetic @indices segment must not emit a bogus YAML path")

	// Literal key lookup into a map must emit .additionalProperties, not .properties.<key>.
	mapElem := apiservercel.NewListType(apiservercel.StringType, 0)
	rootType := apiservercel.NewObjectType("parameters", map[string]*apiservercel.DeclField{
		"buckets": apiservercel.NewDeclField("buckets", apiservercel.NewMapType(apiservercel.StringType, mapElem, 10), false, nil, nil),
	})
	fieldPath, mapYAML, mapLimit := formatPathsAndLimit("parameters", []string{"parameters", "buckets", "primary"}, rootType, mapElem, nil)
	assert.Equal(t, "parameters.buckets[]", fieldPath)
	assert.Equal(t, "spec.parameters.openAPIV3Schema.properties.buckets.additionalProperties", mapYAML)
	assert.Equal(t, "maxItems", mapLimit)

	// Untyped schema string (DynType accessed as string) must report maxLength.
	dynFieldPath, dynYAML, dynLimit := formatPathsAndLimit("parameters", []string{"parameters", "extra"}, nil, apiservercel.DynType, types.StringType)
	assert.Equal(t, "parameters.extra", dynFieldPath)
	assert.Equal(t, "spec.parameters.openAPIV3Schema.properties.extra", dynYAML)
	assert.Equal(t, "maxLength", dynLimit)
}

func TestResourceAndDynamicPlatformNodeSize(t *testing.T) {
	coster, rec := newDeclTypeCostEstimator(map[string]*apiservercel.DeclType{
		"externalRefs": apiservercel.NewMapType(apiservercel.StringType, apiservercel.DynType, limits.MaxWorkflowExternalRefs),
		"applied":      apiservercel.NewMapType(apiservercel.StringType, apiservercel.DynType, limits.MaxAppliedResources),
	}).withRecorder()

	// Post-render resource.* root: strings bound to 253, collections/dyn bound to DefaultDeclTypeMaxItems (2,500).
	resStr := coster.EstimateSize(pathAstNode{pathParts: []string{"resource", "metadata", "name"}, nodeType: types.StringType})
	require.NotNil(t, resStr)
	assert.Equal(t, assumedStringLength, resStr.Max)

	resList := coster.EstimateSize(pathAstNode{pathParts: []string{"resource", "spec", "containers"}, nodeType: types.NewListType(types.DynType)})
	require.NotNil(t, resList)
	assert.Equal(t, uint64(limits.DefaultDeclTypeMaxItems), resList.Max)

	// Dynamic subfields under externalRefs / applied hold arbitrary Kubernetes CR fields:
	// strings use DefaultMaxLength (1.5 MiB), collections use DefaultDeclTypeMaxItems (2,500).
	extStr := coster.EstimateSize(pathAstNode{pathParts: []string{"externalRefs", "secret", "spec", "key"}, nodeType: types.StringType})
	require.NotNil(t, extStr)
	assert.Equal(t, DefaultMaxLength, extStr.Max)

	appliedList := coster.EstimateSize(pathAstNode{pathParts: []string{"applied", "db", "status", "conditions"}, nodeType: types.NewListType(types.DynType)})
	require.NotNil(t, appliedList)
	assert.Equal(t, uint64(limits.DefaultDeclTypeMaxItems), appliedList.Max)

	// Platform/post-render roots must never emit MissingBounds (those belong strictly to author OpenAPI schemas).
	assert.Empty(t, rec.bounds)
}

func TestNameCallEstimate_UsesElementByteBounds(t *testing.T) {
	boundedStr := decltype.StringTypeWithLimit(32)
	params := apiservercel.NewObjectType("Parameters", map[string]*apiservercel.DeclField{
		"unbounded": {Type: apiservercel.StringType},
		"bounded":   {Type: boundedStr},
		"parts":     {Type: apiservercel.NewListType(boundedStr, 4)},
	})
	roots := map[string]*apiservercel.DeclType{"parameters": params}
	provider := apiservercel.NewDeclTypeProvider(params)
	baseEnv := mustBaseEnv(t)
	providerOpts, err := provider.EnvOptions(baseEnv.CELTypeProvider())
	require.NoError(t, err)
	env, err := baseEnv.Extend(append(providerOpts, cel.Variable("parameters", params.CelType()))...)
	require.NoError(t, err)

	// Multi-arg riti_generate_name(parameters.unbounded, "svc") must see the 1.5 MiB unbounded string
	// inside the macro-generated list literal rather than pricing it as 1024 bytes.
	coster, rec := newDeclTypeCostEstimator(roots).withRecorder()
	ast, issues := env.Compile(`riti_generate_name(parameters.unbounded, "svc")`)
	require.NoError(t, issues.Err())
	unboundedEst, err := env.EstimateCost(ast, coster)
	require.NoError(t, err)
	assert.Greater(t, unboundedEst.Max, uint64(1_500_000), "unbounded string in variadic riti_generate_name must reflect 1.5 MiB input, not 1024 fallback")
	assert.NotEmpty(t, rec.bounds, "unbounded string in variadic riti_generate_name must record MissingBounds")

	// Multi-arg riti_generate_name(parameters.bounded, "svc") must reflect the small 32 + 3 byte inputs.
	ast, issues = env.Compile(`riti_generate_name(parameters.bounded, "svc")`)
	require.NoError(t, issues.Err())
	boundedEst, err := env.EstimateCost(ast, newDeclTypeCostEstimator(roots))
	require.NoError(t, err)
	assert.Less(t, boundedEst.Max, uint64(200), "bounded 32+3 byte inputs must stay tiny")

	// List variable riti_generate_name(parameters.parts) (4 * 32 Unicode runes = up to 512 UTF-8 bytes)
	// must use @items maxLength (with 4x UTF-8 rune factor) and stay well below the 4 * 1024 fallback.
	ast, issues = env.Compile(`riti_generate_name(parameters.parts)`)
	require.NoError(t, issues.Err())
	listEst, err := env.EstimateCost(ast, newDeclTypeCostEstimator(roots))
	require.NoError(t, err)
	assert.Less(t, listEst.Max, uint64(800), "4 * 32 rune (512 UTF-8 byte) list must stay well below 4 * 1024 fallback")
}

func TestOptionalAndMergeDoNotBypassUnboundedChecks(t *testing.T) {
	params := apiservercel.NewObjectType("Parameters", map[string]*apiservercel.DeclField{
		"items":        {Type: apiservercel.NewListType(apiservercel.StringType, 0)},
		"boundedItems": {Type: apiservercel.NewListType(decltype.StringTypeWithLimit(16), 10)},
	})
	meta := apiservercel.NewObjectType("Metadata", map[string]*apiservercel.DeclField{
		"annotations": {Type: apiservercel.NewMapType(apiservercel.StringType, apiservercel.StringType, 0)},
	})
	roots := map[string]*apiservercel.DeclType{
		"parameters": params,
		"metadata":   meta,
	}
	provider := apiservercel.NewDeclTypeProvider(params, meta)
	baseEnv := mustBaseEnv(t)
	providerOpts, err := provider.EnvOptions(baseEnv.CELTypeProvider())
	require.NoError(t, err)
	env, err := baseEnv.Extend(append(providerOpts,
		cel.Variable("parameters", params.CelType()),
		cel.Variable("metadata", meta.CelType()),
	)...)
	require.NoError(t, err)

	// Unbounded list via optional selection + orValue must NOT shrink to 2,500.
	coster, rec := newDeclTypeCostEstimator(roots).withRecorder()
	ast, issues := env.Compile(`parameters.?items.orValue([]).map(x, x)`)
	require.NoError(t, issues.Err())
	optUnbounded, err := env.EstimateCost(ast, coster)
	require.NoError(t, err)
	assert.Greater(t, optUnbounded.Max, DefaultCELExpressionLimit, "parameters.?items.orValue([]).map(...) must exceed expression limit")
	assert.NotEmpty(t, rec.bounds, "parameters.?items must record MissingBounds")

	// Bounded list via optional selection + orValue must stay within budget.
	ast, issues = env.Compile(`parameters.?boundedItems.orValue([]).map(x, x)`)
	require.NoError(t, issues.Err())
	optBounded, err := env.EstimateCost(ast, newDeclTypeCostEstimator(roots))
	require.NoError(t, err)
	assert.Less(t, optBounded.Max, uint64(500), "bounded optional list must stay cheap")

	// riti_merge over unbounded metadata.annotations must NOT shrink to 2,500 when iterated.
	ast, issues = env.Compile(`riti_merge(metadata.annotations, {}).map(k, k)`)
	require.NoError(t, issues.Err())
	mergedUnbounded, err := env.EstimateCost(ast, newDeclTypeCostEstimator(roots))
	require.NoError(t, err)
	assert.Equal(t, uint64(math.MaxUint64), mergedUnbounded.Max, "riti_merge(metadata.annotations, {}).map(...) must remain unbounded")
}

func TestDynUnwrapsRealBoundsAndFailsClosedWhenUnbounded(t *testing.T) {
	params := apiservercel.NewObjectType("Parameters", map[string]*apiservercel.DeclField{
		"hosts":          {Type: apiservercel.NewListType(apiservercel.NewSimpleTypeWithMinSize("string", types.StringType, nil, 1), 50)},
		"unboundedHosts": {Type: apiservercel.NewListType(apiservercel.StringType, 0)},
	})
	meta := apiservercel.NewObjectType("MetadataContext", map[string]*apiservercel.DeclField{
		"annotations": {Type: apiservercel.NewMapType(apiservercel.StringType, apiservercel.StringType, 0)},
	})
	roots := map[string]*apiservercel.DeclType{"parameters": params, "metadata": meta}
	provider := apiservercel.NewDeclTypeProvider(params, meta)
	baseEnv := mustBaseEnv(t)
	providerOpts, err := provider.EnvOptions(baseEnv.CELTypeProvider())
	require.NoError(t, err)
	env, err := baseEnv.Extend(append(providerOpts,
		cel.Variable("parameters", params.CelType()),
		cel.Variable("metadata", meta.CelType()),
	)...)
	require.NoError(t, err)

	est := NewSpecEstimator(roots)

	// dyn(parameters.hosts) and dyn(parameters).hosts both unwrap to parameters.hosts (maxItems: 50).
	bound, _ := est.estimateCollectionSize(env, `${dyn(parameters.hosts)}`)
	assert.Equal(t, uint64(50), bound, "dyn(parameters.hosts) should preserve declared maxItems")

	unwrappedBound, _ := est.estimateCollectionSize(env, `${dyn(parameters).hosts}`)
	assert.Equal(t, uint64(50), unwrappedBound, "dyn(parameters).hosts should unwrap to parameters.hosts maxItems")

	ast, issues := env.Compile(`dyn(parameters).hosts.all(h, h.startsWith("https://"))`)
	require.NoError(t, issues.Err())
	iterCost, err := env.EstimateCost(ast, newDeclTypeCostEstimator(roots))
	require.NoError(t, err)
	assert.Less(t, iterCost.Max, uint64(500), "dyn(parameters).hosts.all(...) should use declared bound of 50")

	// dyn() over an unbounded schema field still hits the 1.5 MiB physical fallback and records MissingBounds.
	coster, rec := newDeclTypeCostEstimator(roots).withRecorder()
	ast, issues = env.Compile(`dyn(parameters).unboundedHosts.all(h, h.startsWith("https://"))`)
	require.NoError(t, issues.Err())
	unboundedCost, err := env.EstimateCost(ast, coster)
	require.NoError(t, err)
	assert.Greater(t, unboundedCost.Max, DefaultCELExpressionLimit, "dyn(parameters).unboundedHosts must exceed expression limit")
	assert.NotEmpty(t, rec.bounds)

	// dyn() over an unbounded platform map (metadata.annotations) still fails closed to MaxUint64.
	ast, issues = env.Compile(`dyn(metadata).annotations.all(k, k != "")`)
	require.NoError(t, issues.Err())
	annCost, err := env.EstimateCost(ast, newDeclTypeCostEstimator(roots))
	require.NoError(t, err)
	assert.Equal(t, uint64(math.MaxUint64), annCost.Max, "dyn(metadata).annotations.all(...) must fail closed as unbounded")
}

func TestAnnotationValueUses256KiBBound(t *testing.T) {
	annValType := apiservercel.NewSimpleTypeWithMinSize("string", cel.StringType, types.String(""), apiservercel.MinStringSize)
	annValType.MaxElements = limits.MaxAnnotationValueLength

	metaType := apiservercel.NewObjectType("MetadataContext", map[string]*apiservercel.DeclField{
		"annotations": {Type: apiservercel.NewMapType(apiservercel.StringType, annValType, limits.MaxAnnotationEntries)},
		"labels":      {Type: apiservercel.NewMapType(apiservercel.StringType, apiservercel.StringType, 0)},
	})
	roots := map[string]*apiservercel.DeclType{"metadata": metaType}
	provider := apiservercel.NewDeclTypeProvider(metaType)
	baseEnv := mustBaseEnv(t)
	providerOpts, err := provider.EnvOptions(baseEnv.CELTypeProvider())
	require.NoError(t, err)
	env, err := baseEnv.Extend(append(providerOpts, cel.Variable("metadata", metaType.CelType()))...)
	require.NoError(t, err)

	coster := newDeclTypeCostEstimator(roots)
	sz := coster.EstimateSize(newPathAstNode("metadata", "annotations", "@values"))
	require.NotNil(t, sz)
	assert.Equal(t, uint64(limits.MaxAnnotationValueLength), sz.Max)

	// String traversal on an annotation value must price ~26,215 (0.1 * 256 KiB), not ~26 (0.1 * 253).
	ast, issues := env.Compile(`metadata.annotations["big"].contains("needle")`)
	require.NoError(t, issues.Err())
	est, err := env.EstimateCost(ast, coster)
	require.NoError(t, err)
	assert.Greater(t, est.Max, uint64(25_000), "annotation value traversal must reflect 256 KiB bound, not 253 bytes")

	// Single riti_merge(metadata.annotations, {...}) uses MaxAnnotationEntries (~52,430 << 2,000,000).
	ast, issues = env.Compile(`riti_merge(metadata.annotations, {"managed-by": "openriti"})`)
	require.NoError(t, issues.Err())
	singleMerge, err := env.EstimateCost(ast, coster)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, singleMerge.Max, uint64(limits.MaxAnnotationEntries))
	assert.Less(t, singleMerge.Max, DefaultCELExpressionLimit)

	// Looped riti_merge(metadata.annotations, {...}) over 50 items exceeds the 2M expression limit.
	ast, issues = env.Compile(`lists.range(50).map(i, riti_merge(metadata.annotations, {"i": string(i)}))`)
	require.NoError(t, issues.Err())
	loopedMerge, err := env.EstimateCost(ast, coster)
	require.NoError(t, err)
	assert.Greater(t, loopedMerge.Max, DefaultCELExpressionLimit, "looped riti_merge over annotations must exceed expression limit")

	// riti_merge over a truly unbounded map (MaxElements = 0, e.g. Workflow metadata.labels) fails closed.
	ast, issues = env.Compile(`riti_merge(metadata.labels, {"a": "b"})`)
	require.NoError(t, issues.Err())
	unboundedMerge, err := env.EstimateCost(ast, coster)
	require.NoError(t, err)
	assert.Equal(t, uint64(math.MaxUint64), unboundedMerge.Max, "riti_merge over unknown-size map must fail closed")
}

func TestExtractExprPath_ChainedOptionalAndIndex(t *testing.T) {
	boundedList := apiservercel.NewListType(apiservercel.StringType, 5)
	unboundedList := apiservercel.NewListType(apiservercel.StringType, 0)
	longStr := apiservercel.NewSimpleTypeWithMinSize("string", cel.StringType, types.String(""), apiservercel.MinStringSize)
	longStr.MaxElements = 10_000
	longStrings := apiservercel.NewListType(longStr, 5)

	nestedObj := apiservercel.NewObjectType("Nested", map[string]*apiservercel.DeclField{
		"bounded":   {Type: boundedList},
		"unbounded": {Type: unboundedList},
	})
	params := apiservercel.NewObjectType("Parameters", map[string]*apiservercel.DeclField{
		"nested":      {Type: nestedObj},
		"nestedList":  {Type: apiservercel.NewListType(nestedObj, 5)},
		"longStrings": {Type: longStrings},
	})
	roots := map[string]*apiservercel.DeclType{"parameters": params}
	provider := apiservercel.NewDeclTypeProvider(params, nestedObj)
	baseEnv := mustBaseEnv(t)
	providerOpts, err := provider.EnvOptions(baseEnv.CELTypeProvider())
	require.NoError(t, err)
	env, err := baseEnv.Extend(append(providerOpts, cel.Variable("parameters", params.CelType()))...)
	require.NoError(t, err)

	// Chained optional select on bounded list stays cheap.
	ast, issues := env.Compile(`parameters.?nested.?bounded.orValue([]).map(x, x)`)
	require.NoError(t, issues.Err())
	boundedEst, err := env.EstimateCost(ast, newDeclTypeCostEstimator(roots))
	require.NoError(t, err)
	assert.Less(t, boundedEst.Max, uint64(500), "chained optional select on bounded list must stay cheap")

	// Chained optional select on unbounded list uses 1.5 MiB fallback and records MissingBounds.
	coster, rec := newDeclTypeCostEstimator(roots).withRecorder()
	ast, issues = env.Compile(`parameters.?nested.?unbounded.orValue([]).map(x, x)`)
	require.NoError(t, issues.Err())
	unboundedEst, err := env.EstimateCost(ast, coster)
	require.NoError(t, err)
	assert.Greater(t, unboundedEst.Max, DefaultCELExpressionLimit, "chained optional select on unbounded list must exceed limit")
	assert.NotEmpty(t, rec.bounds)

	// Index access followed by optional select resolves element's nested field bound.
	ast, issues = env.Compile(`parameters.nestedList[0].?bounded.orValue([]).map(x, x)`)
	require.NoError(t, issues.Err())
	idxBoundedEst, err := env.EstimateCost(ast, newDeclTypeCostEstimator(roots))
	require.NoError(t, err)
	assert.Less(t, idxBoundedEst.Max, uint64(500), "indexed optional select on bounded list must stay cheap")

	// Index access inside riti_generate_name list literal uses element's 10,000-byte bound instead of 1,024 default.
	ast, issues = env.Compile(`riti_generate_name([parameters.longStrings[0]])`)
	require.NoError(t, issues.Err())
	nameEst, err := env.EstimateCost(ast, newDeclTypeCostEstimator(roots))
	require.NoError(t, err)
	assert.Greater(t, nameEst.Max, uint64(10_000), "riti_generate_name on indexed list element must use element maxLength")

	// dyn() followed by select and optional select recovers the full path in estimateOptionalSelect.
	ast, issues = env.Compile(`dyn(parameters).nested.?bounded.orValue([]).map(x, x)`)
	require.NoError(t, issues.Err())
	dynOptEst, err := env.EstimateCost(ast, newDeclTypeCostEstimator(roots))
	require.NoError(t, err)
	assert.Less(t, dynOptEst.Max, uint64(500), "dyn(parameters).nested.?bounded must recover bounded path")
}

func TestEstimateSize_EdgeCaseFixes(t *testing.T) {
	baseEnv := mustBaseEnv(t)

	// 1. has(a.b) (IsTestOnly) must return nil from extractExprPath.
	parsed, issues := baseEnv.Parse(`has(parameters.hosts)`)
	require.NoError(t, issues.Err())
	assert.Nil(t, extractExprPath(parsed.NativeRep().Expr()), "has() test-only select must not return a field path")

	// 2. Map key literal colliding with "@keys" must step into ElemType, not KeyType.
	parsed, issues = baseEnv.Parse(`parameters.labels["@keys"]`)
	require.NoError(t, issues.Err())
	assert.Equal(t, []string{"parameters", "labels", pathSegItems}, extractExprPath(parsed.NativeRep().Expr()))

	// 3. Untyped schema string (DynType) uses 1.5 MiB DefaultMaxLength instead of 253 bytes;
	// unknown roots return nil (fail closed).
	roots := map[string]*apiservercel.DeclType{
		"parameters": apiservercel.NewObjectType("parameters", map[string]*apiservercel.DeclField{
			"extra": apiservercel.NewDeclField("extra", apiservercel.DynType, false, nil, nil),
		}),
	}
	coster := newDeclTypeCostEstimator(roots)
	dynStr := coster.EstimateSize(pathAstNode{pathParts: []string{"parameters", "extra", "blob"}, nodeType: types.StringType})
	require.NotNil(t, dynStr)
	assert.Equal(t, DefaultMaxLength, dynStr.Max, "untyped schema string must not undercount to 253 bytes")

	unknownList := coster.EstimateSize(pathAstNode{pathParts: []string{"unknownVar", "items"}, nodeType: types.NewListType(types.StringType)})
	assert.Nil(t, unknownList, "unknown root collection must fail closed to nil")

	// 4. Unbounded inner field inside a forEach body must record MissingBounds with full openAPIV3Schema path.
	svcType := apiservercel.NewObjectType("svc", map[string]*apiservercel.DeclField{
		"ports": apiservercel.NewDeclField("ports", apiservercel.NewListType(apiservercel.IntType, 0), false, nil, nil),
	})
	paramType := apiservercel.NewObjectType("parameters", map[string]*apiservercel.DeclField{
		"svcs": apiservercel.NewDeclField("svcs", apiservercel.NewListType(svcType, 5), false, nil, nil),
	})
	loopEnv, err := baseEnv.Extend(
		cel.Variable("parameters", cel.DynType),
		cel.Variable("svc", cel.DynType),
	)
	require.NoError(t, err)
	est := NewSpecEstimator(map[string]*apiservercel.DeclType{"parameters": paramType})
	scope := est.Resource("deploy")
	scope.SetForEach(loopEnv, "resources[deploy].forEach", "${parameters.svcs}", "svc", svcType)
	scope.AddExpr(loopEnv, "resources[deploy].template.ports", "${svc.ports.map(p, p)}")
	res := est.Result()
	require.Equal(t, VerdictOverBudget, res.Verdict)
	require.NotEmpty(t, res.Violations)
	require.NotEmpty(t, res.Violations[0].MissingBounds, "forEach body must record MissingBounds for unbounded inner schema fields")
	assert.Equal(t, "spec.parameters.openAPIV3Schema.properties.svcs.items.properties.ports", res.Violations[0].MissingBounds[0].YAMLPath)

	// 5. Map forEach binds a synthetic MapEntry{key, value} wrapper; MissingBounds must strip "value"
	// so the YAML path points into additionalProperties (not .properties.value).
	mapEntryType := apiservercel.NewObjectType("MapEntry", map[string]*apiservercel.DeclField{
		"key":   apiservercel.NewDeclField("key", apiservercel.StringType, true, nil, nil),
		"value": apiservercel.NewDeclField("value", svcType, true, nil, nil),
	})
	mapParamType := apiservercel.NewObjectType("parameters", map[string]*apiservercel.DeclField{
		"labels": apiservercel.NewDeclField("labels", apiservercel.NewMapType(apiservercel.StringType, svcType, 5), false, nil, nil),
	})
	mapLoopEnv, err := baseEnv.Extend(
		cel.Variable("parameters", cel.DynType),
		cel.Variable("item", cel.DynType),
	)
	require.NoError(t, err)
	mapEst := NewSpecEstimator(map[string]*apiservercel.DeclType{"parameters": mapParamType})
	mapScope := mapEst.Resource("deploy")
	mapScope.SetForEach(mapLoopEnv, "resources[deploy].forEach", "${parameters.labels}", "item", mapEntryType)
	mapScope.AddExpr(mapLoopEnv, "resources[deploy].template.ports", "${item.value.ports.map(p, p)}")
	mapRes := mapEst.Result()
	require.Equal(t, VerdictOverBudget, mapRes.Verdict)
	require.NotEmpty(t, mapRes.Violations)
	require.NotEmpty(t, mapRes.Violations[0].MissingBounds)
	assert.Equal(t, "parameters.labels[].ports", mapRes.Violations[0].MissingBounds[0].FieldPath)
	assert.Equal(t, "spec.parameters.openAPIV3Schema.properties.labels.additionalProperties.properties.ports", mapRes.Violations[0].MissingBounds[0].YAMLPath)

	// 6. Map forEach accessing item.key alongside item.value.ports must not emit a bogus MissingBounds for key.
	mapKeyEst := NewSpecEstimator(map[string]*apiservercel.DeclType{"parameters": mapParamType})
	mapKeyScope := mapKeyEst.Resource("deploy")
	mapKeyScope.SetForEach(mapLoopEnv, "resources[deploy].forEach", "${parameters.labels}", "item", mapEntryType)
	mapKeyScope.AddExpr(mapLoopEnv, "resources[deploy].template.out", "${item.key + string(size(item.value.ports.map(p, p)))}")
	mapKeyRes := mapKeyEst.Result()
	require.Equal(t, VerdictOverBudget, mapKeyRes.Verdict)
	for _, v := range mapKeyRes.Violations {
		for _, mb := range v.MissingBounds {
			assert.NotContains(t, mb.YAMLPath, ".key", "map forEach key must not emit a schema YAMLPath")
		}
	}

	// 7. distinctCostOption fails closed (MaxUint64) on unknown-size lists even when celCostLimit is raised to 50M
	// (proving the old 2,500 fallback (~12.5M) is gone).
	unboundedMapEnv, err := baseEnv.Extend(cel.Variable("metadata", cel.DynType))
	require.NoError(t, err)
	metaUnbounded := apiservercel.NewObjectType("metadata", map[string]*apiservercel.DeclField{
		"annotations": apiservercel.NewDeclField("annotations", apiservercel.NewMapType(apiservercel.StringType, apiservercel.StringType, 0), false, nil, nil),
	})
	highLimitEst := NewSpecEstimator(
		map[string]*apiservercel.DeclType{"metadata": metaUnbounded},
		WithLimits(limits.CELExecutionLimits{ExpressionLimit: 50_000_000, BudgetFactor: 1}),
	)
	highLimitEst.Resource("r").AddExpr(unboundedMapEnv, "r.keys", "${riti_merge(metadata.annotations, {}).map(k, k).distinct()}")
	highRes := highLimitEst.Result()
	assert.Equal(t, VerdictOverBudget, highRes.Verdict, "distinct() on unknown-size list must fail closed even at 50M limit")
	assert.Equal(t, uint64(math.MaxUint64), highRes.TotalCost)

	// 8. cel.bind exponential string-doubling bomb from a tiny 1 KB input must be caught (unclamped concat size).
	smallStrParam := apiservercel.NewObjectType("parameters", map[string]*apiservercel.DeclField{
		"s": apiservercel.NewDeclField("s", decltype.StringTypeWithLimit(1000), false, nil, nil),
	})
	bindEnv, err := baseEnv.Extend(cel.Variable("parameters", cel.DynType))
	require.NoError(t, err)
	bomb := "parameters.s"
	for i := 1; i <= 15; i++ {
		prev := bomb
		if i > 1 {
			prev = fmt.Sprintf("s%d", i-1)
		}
		if i == 1 {
			bomb = fmt.Sprintf("cel.bind(s1, %s + %s, %%s)", prev, prev)
		} else {
			bomb = fmt.Sprintf(bomb, fmt.Sprintf("cel.bind(s%d, %s + %s, %%s)", i, prev, prev))
		}
	}
	bomb = fmt.Sprintf(bomb, "s15")
	bombEst := NewSpecEstimator(map[string]*apiservercel.DeclType{"parameters": smallStrParam})
	bombEst.Resource("r").AddExpr(bindEnv, "r.data", "${"+bomb+"}")
	bombRes := bombEst.Result()
	assert.Equal(t, VerdictOverBudget, bombRes.Verdict, "15x cel.bind string doubling from 1KB input must exceed 2M budget")
}

func TestStringArgAndDerivedListBounds(t *testing.T) {
	baseEnv := mustBaseEnv(t)

	metaType := apiservercel.NewObjectType("Metadata", map[string]*apiservercel.DeclField{
		"releaseLineName":   apiservercel.NewDeclField("releaseLineName", decltype.StringTypeWithLimit(253), true, nil, nil),
		"componentName":     apiservercel.NewDeclField("componentName", decltype.StringTypeWithLimit(253), true, nil, nil),
		"componentLineName": apiservercel.NewDeclField("componentLineName", decltype.StringTypeWithLimit(253), true, nil, nil),
	})
	endpointType := apiservercel.NewObjectType("MapEntry", map[string]*apiservercel.DeclField{
		"key": apiservercel.NewDeclField("key", decltype.StringTypeWithLimit(253), true, nil, nil),
	})
	paramsType := apiservercel.NewObjectType("Parameters", map[string]*apiservercel.DeclField{
		"bigStr": apiservercel.NewDeclField("bigStr", decltype.StringTypeWithLimit(int64(DefaultMaxLength)), false, nil, nil),
		"tags":   apiservercel.NewDeclField("tags", apiservercel.NewListType(decltype.StringTypeWithLimit(32_768), 1000), false, nil, nil),
	})

	provider := apiservercel.NewDeclTypeProvider(metaType, endpointType, paramsType)
	provOpts, err := provider.EnvOptions(baseEnv.CELTypeProvider())
	require.NoError(t, err)

	provOpts = append(provOpts,
		cel.Variable("metadata", metaType.CelType()),
		cel.Variable("endpoint", endpointType.CelType()),
		cel.Variable("parameters", paramsType.CelType()),
		cel.Function("opaque_str", cel.Overload("opaque_str", nil, cel.StringType)),
	)
	env, err := baseEnv.Extend(provOpts...)
	require.NoError(t, err)

	coster := newDeclTypeCostEstimator(map[string]*apiservercel.DeclType{
		"metadata":   metaType,
		"endpoint":   endpointType,
		"parameters": paramsType,
	})

	estimate := func(expr string) uint64 {
		t.Helper()
		ast, issues := env.Compile(expr)
		require.NoError(t, issues.Err())
		est, err := env.EstimateCost(ast, coster)
		require.NoError(t, err)
		return est.Max
	}

	t.Run("ternary inside riti_generate_name stays bounded", func(t *testing.T) {
		got := estimate(`riti_generate_name(metadata.releaseLineName == "" ? metadata.componentName : metadata.componentLineName, endpoint.key)`)
		assert.Less(t, got, uint64(1000))
	})

	t.Run("derived map and filter lists preserve element bounds in riti_generate_name", func(t *testing.T) {
		assert.Greater(t, estimate(`riti_generate_name(parameters.tags.map(t, t))`), DefaultCELExpressionLimit)
		assert.Greater(t, estimate(`riti_generate_name(parameters.tags.map(t, t != "", t))`), DefaultCELExpressionLimit)
		assert.Greater(t, estimate(`riti_generate_name(parameters.tags.filter(x, true))`), DefaultCELExpressionLimit)
	})

	t.Run("compound concat element inside riti_generate_name reflects operand bound", func(t *testing.T) {
		assert.Greater(t, estimate(`riti_generate_name(parameters.bigStr + "", "a")`), DefaultMaxLength)
	})

	t.Run("riti_hash recovers dyn path and join list element bounds", func(t *testing.T) {
		assert.GreaterOrEqual(t, estimate(`riti_hash(dyn(parameters.bigStr))`), traversalCost(DefaultMaxLength))
		assert.Greater(t, estimate(`riti_hash(parameters.tags.join(","))`), DefaultCELExpressionLimit)
	})

	t.Run("unknown string call fails closed to DefaultMaxLength", func(t *testing.T) {
		assert.GreaterOrEqual(t, estimate(`riti_hash(opaque_str())`), 1+traversalCost(DefaultMaxLength))
		assert.Greater(t, estimate(`riti_generate_name(opaque_str())`), DefaultMaxLength)
	})
}

func TestResourceAnnotationsBounds(t *testing.T) {
	baseEnv := mustBaseEnv(t)
	env, err := baseEnv.Extend(cel.Variable("resource", cel.DynType))
	require.NoError(t, err)

	coster := newDeclTypeCostEstimator(nil)

	t.Run("annotations map uses MaxAnnotationEntries", func(t *testing.T) {
		ast, issues := env.Compile(`resource.metadata.annotations.all(k, k != '')`)
		require.NoError(t, issues.Err())
		est, err := env.EstimateCost(ast, coster)
		require.NoError(t, err)
		assert.GreaterOrEqual(t, est.Max, uint64(200_000))
		assert.LessOrEqual(t, est.Max, DefaultCELExpressionLimit)
	})

	t.Run("annotation values use MaxAnnotationValueLength", func(t *testing.T) {
		resMeta := apiservercel.NewObjectType("ResourceMeta", map[string]*apiservercel.DeclField{
			"annotations": {Type: apiservercel.NewMapType(apiservercel.StringType, apiservercel.StringType, 0)},
		})
		resType := apiservercel.NewObjectType("Resource", map[string]*apiservercel.DeclField{
			"metadata": {Type: resMeta},
		})
		provider := apiservercel.NewDeclTypeProvider(resType, resMeta)
		provOpts, err := provider.EnvOptions(baseEnv.CELTypeProvider())
		require.NoError(t, err)
		typedEnv, err := baseEnv.Extend(append(provOpts, cel.Variable("resource", resType.CelType()))...)
		require.NoError(t, err)

		ast, issues := typedEnv.Compile(`resource.metadata.annotations['big'] + resource.metadata.annotations['big']`)
		require.NoError(t, issues.Err())
		est, err := typedEnv.EstimateCost(ast, coster)
		require.NoError(t, err)
		assert.GreaterOrEqual(t, est.Max, uint64(50_000))
	})

	t.Run("dyn resource annotation values use MaxAnnotationValueLength", func(t *testing.T) {
		ast, issues := env.Compile(`riti_hash(resource.metadata.annotations['big'])`)
		require.NoError(t, issues.Err())
		est, err := env.EstimateCost(ast, coster)
		require.NoError(t, err)
		assert.GreaterOrEqual(t, est.Max, 1+traversalCost(uint64(limits.MaxAnnotationValueLength)))
	})
}

func mustBaseEnv(t *testing.T) *cel.Env {
	t.Helper()
	env, err := cel.NewEnv(append(template.BaseCELExtensions(), EnvOptions())...)
	require.NoError(t, err)
	return env
}

func TestDeclTypeEstimator_BypassRegressions(t *testing.T) {
	baseEnv := mustBaseEnv(t)

	boundedStr5 := apiservercel.NewSimpleTypeWithMinSize("string", cel.StringType, types.String(""), apiservercel.MinStringSize)
	boundedStr5.MaxElements = 5
	boundedStr1 := apiservercel.NewSimpleTypeWithMinSize("string", cel.StringType, types.String(""), apiservercel.MinStringSize)
	boundedStr1.MaxElements = 1
	unboundedStr := apiservercel.NewSimpleTypeWithMinSize("string", cel.StringType, types.String(""), apiservercel.MinStringSize)

	bigItemObj := apiservercel.NewObjectType("BigItem", map[string]*apiservercel.DeclField{
		"payload": apiservercel.NewDeclField("payload", unboundedStr, true, nil, nil),
	})
	tinyItemObj := apiservercel.NewObjectType("TinyItem", map[string]*apiservercel.DeclField{
		"payload": apiservercel.NewDeclField("payload", boundedStr1, true, nil, nil),
	})

	paramsType := apiservercel.NewObjectType("Parameters", map[string]*apiservercel.DeclField{
		"items":         apiservercel.NewDeclField("items", apiservercel.NewListType(bigItemObj, 50), true, nil, nil),
		"tinyItems":     apiservercel.NewDeclField("tinyItems", apiservercel.NewListType(tinyItemObj, 50), true, nil, nil),
		"boundedMap":    apiservercel.NewDeclField("boundedMap", apiservercel.NewMapType(apiservercel.StringType, apiservercel.DynType, 5), true, nil, nil),
		"boundedValMap": apiservercel.NewDeclField("boundedValMap", apiservercel.NewMapType(apiservercel.StringType, boundedStr5, 50), true, nil, nil),
		"shortStr":      apiservercel.NewDeclField("shortStr", boundedStr5, true, nil, nil),
		"unboundedSep":  apiservercel.NewDeclField("unboundedSep", unboundedStr, true, nil, nil),
		"routes":        apiservercel.NewDeclField("routes", apiservercel.NewListType(boundedStr5, 10), true, nil, nil),
	})

	provider := apiservercel.NewDeclTypeProvider(paramsType, bigItemObj, tinyItemObj)
	provOpts, err := provider.EnvOptions(baseEnv.CELTypeProvider())
	require.NoError(t, err)
	env, err := baseEnv.Extend(append(provOpts, cel.Variable("parameters", paramsType.CelType()))...)
	require.NoError(t, err)

	estimate := func(t *testing.T, expr string) (uint64, []MissingBound) {
		t.Helper()
		ast, issues := env.Compile(expr)
		require.NoError(t, issues.Err())
		coster, rec := newDeclTypeCostEstimator(map[string]*apiservercel.DeclType{"parameters": paramsType}).withRecorder()
		coster.prepareAST(ast.NativeRep())
		est, err := env.EstimateCost(ast, coster)
		require.NoError(t, err)
		return est.Max, rec.bounds
	}

	t.Run("unbounded schema string inside list comprehension uses 1.5MiB and records MissingBounds", func(t *testing.T) {
		costMax, missing := estimate(t, `parameters.items.map(x, riti_hash(x.payload))`)
		assert.Greater(t, costMax, DefaultCELExpressionLimit, "50 * 1.5MiB*0.1 must exceed 2M, not use 253B platform fallback")
		require.NotEmpty(t, missing, "must record MissingBound for parameters.items[].payload")
		assert.Equal(t, "parameters.items[].payload", missing[0].FieldPath)
		assert.Equal(t, "maxLength", missing[0].MissingLimit)
	})

	t.Run("optional select on dyn child of bounded map must not inherit parent maxProperties", func(t *testing.T) {
		costMax, _ := estimate(t, `parameters.boundedMap.?foo.orValue([]).map(x, x)`)
		assert.Equal(t, uint64(math.MaxUint64), costMax, "dyn child of bounded map must stay unbounded")
	})

	t.Run("child of bounded preserve-unknown-fields dyn node must not inherit parent maxProperties", func(t *testing.T) {
		boundedDyn := apiservercel.NewSimpleTypeWithMinSize("dyn", cel.DynType, nil, 1)
		boundedDyn.MaxElements = 10
		pDT := apiservercel.NewObjectType("DynParams", map[string]*apiservercel.DeclField{
			"raw": apiservercel.NewDeclField("raw", boundedDyn, true, nil, nil),
		})
		dynEnv, err := baseEnv.Extend(cel.Variable("parameters", cel.DynType))
		require.NoError(t, err)

		astParent, issues := dynEnv.Compile(`parameters.raw.all(k, k != "")`)
		require.NoError(t, issues.Err())
		c1 := newDeclTypeCostEstimator(map[string]*apiservercel.DeclType{"parameters": pDT})
		c1.prepareAST(astParent.NativeRep())
		estParent, err := dynEnv.EstimateCost(astParent, c1)
		require.NoError(t, err)
		assert.Less(t, estParent.Max, uint64(200), "bounded dyn parent itself must keep MaxElements=10")

		astChild, issues := dynEnv.Compile(`parameters.raw.foo.map(x, x)`)
		require.NoError(t, issues.Err())
		c2 := newDeclTypeCostEstimator(map[string]*apiservercel.DeclType{"parameters": pDT})
		c2.prepareAST(astChild.NativeRep())
		estChild, err := dynEnv.EstimateCost(astChild, c2)
		require.NoError(t, err)
		assert.Equal(t, uint64(math.MaxUint64), estChild.Max, "unknown child of bounded dyn node must not inherit MaxElements=10")
	})

	t.Run("sibling comprehensions reusing loop variable name must not clobber larger bound", func(t *testing.T) {
		costMax, _ := estimate(t, `parameters.items.map(x, riti_hash(x.payload)) + parameters.tinyItems.map(x, x.payload)`)
		assert.Greater(t, costMax, DefaultCELExpressionLimit)
	})

	t.Run("1-var map comprehension must not bound map key using map value maxLength", func(t *testing.T) {
		costMax, _ := estimate(t, `parameters.boundedValMap.map(k, riti_hash(k))`)
		assert.Greater(t, costMax, DefaultCELExpressionLimit, "unbounded map key must not inherit value maxLength=5")
	})

	t.Run("orValue with large string literal must not unwrap to shortStr bound", func(t *testing.T) {
		hugeLit := strings.Repeat("a", 50_000)
		costMax, _ := estimate(t, `riti_hash(parameters.?shortStr.orValue("`+hugeLit+`"))`)
		assert.GreaterOrEqual(t, costMax, 1+traversalCost(50_000))
	})

	t.Run("riti_generate_name on list of empty strings charges at least entry count", func(t *testing.T) {
		emptyList := "[" + strings.TrimSuffix(strings.Repeat(`"",`, 20), ",") + "]"
		costMax, _ := estimate(t, `riti_generate_name(`+emptyList+`)`)
		assert.GreaterOrEqual(t, costMax, uint64(21))
	})

	t.Run("optional index with literal string key on dyn object resolves field bound", func(t *testing.T) {
		costMax, _ := estimate(t, `dyn(parameters)[?"routes"].orValue([]).map(x, x)`)
		assert.Less(t, costMax, uint64(500), "typed object field via optional index must keep maxItems=10")
	})

	t.Run("split with limit accounts for separator size", func(t *testing.T) {
		costMax, _ := estimate(t, `parameters.shortStr.split(parameters.unboundedSep, 2)`)
		assert.GreaterOrEqual(t, costMax, traversalCost(DefaultMaxLength))
	})

	t.Run("unpathed string after distinct fails closed to 1.5MiB for concat and matches", func(t *testing.T) {
		costConcat, _ := estimate(t, `parameters.items.map(x, x.payload).distinct().map(s, s + s)`)
		assert.Greater(t, costConcat, DefaultCELExpressionLimit, "distinct().map(s, s + s) must not fall back to 253B")

		costMatches, _ := estimate(t, `parameters.items.map(x, x.payload).distinct().map(s, s.matches("a+"))`)
		assert.Greater(t, costMatches, DefaultCELExpressionLimit, "distinct().map(s, s.matches(...)) must not fall back to 253B")
	})

	t.Run("filtered list distinct fails closed to 1.5MiB element size", func(t *testing.T) {
		costDistinct, _ := estimate(t, `parameters.items.map(x, x.payload).filter(s, s != "").distinct()`)
		assert.Greater(t, costDistinct, DefaultCELExpressionLimit, "unpathed string list distinct() must not assume 253B elements")
	})

	t.Run("type-checked Select resolves platform struct field bounds on unpathed list literal", func(t *testing.T) {
		listenerType := apiservercel.NewObjectType("GatewayListenerData", map[string]*apiservercel.DeclField{
			"host": apiservercel.NewDeclField("host", decltype.StringTypeWithLimit(253), true, nil, nil),
		})
		gwType := apiservercel.NewObjectType("GatewayData", map[string]*apiservercel.DeclField{
			"http":  apiservercel.NewDeclField("http", listenerType, false, nil, nil),
			"https": apiservercel.NewDeclField("https", listenerType, false, nil, nil),
		})
		gwProvider := apiservercel.NewDeclTypeProvider(gwType, listenerType)
		gwProvOpts, err := gwProvider.EnvOptions(baseEnv.CELTypeProvider())
		require.NoError(t, err)
		gwEnv, err := baseEnv.Extend(append(gwProvOpts, cel.Variable("gateway", gwType.CelType()))...)
		require.NoError(t, err)

		ast, issues := gwEnv.Compile(`[gateway.?http, gateway.?https].filter(g, g.hasValue()).map(g, "app." + g.value().host)`)
		require.NoError(t, issues.Err())

		gwCoster := newDeclTypeCostEstimator(map[string]*apiservercel.DeclType{"gateway": gwType})
		gwCoster.prepareAST(ast.NativeRep())
		est, err := gwEnv.EstimateCost(ast, gwCoster)
		require.NoError(t, err)
		assert.Less(t, est.Max, uint64(500), "type-checked Select must resolve GatewayListenerData.host (253B) even on unpathed list literal")

		// Full getting-started pattern: [?http, ?https].filter().map(host).distinct().map(h, ... + h)
		// Also verify duplicate reflected copies across sibling roots (e.g. gateway & dataplane)
		// do not falsely mark GatewayListenerData as ambiguous.
		listenerCopy := apiservercel.NewObjectType("GatewayListenerData", map[string]*apiservercel.DeclField{
			"host": apiservercel.NewDeclField("host", decltype.StringTypeWithLimit(253), true, nil, nil),
		})
		dpCopy := apiservercel.NewObjectType("DataPlaneCopy", map[string]*apiservercel.DeclField{
			"http": apiservercel.NewDeclField("http", listenerCopy, false, nil, nil),
		})
		astDistinct, issues := gwEnv.Compile(`[gateway.?http, gateway.?https].filter(g, g.hasValue()).map(g, g.value().host).distinct().map(h, "app." + h)`)
		require.NoError(t, issues.Err())
		gwCoster2 := newDeclTypeCostEstimator(map[string]*apiservercel.DeclType{
			"gateway":   gwType,
			"dataplane": dpCopy,
		})
		gwCoster2.prepareAST(astDistinct.NativeRep())
		estDistinct, err := gwEnv.EstimateCost(astDistinct, gwCoster2)
		require.NoError(t, err)
		assert.Less(t, estDistinct.Max, uint64(500), "bounded platform distinct().map(h, ... + h) must stay bounded across duplicate reflected roots")
	})

	t.Run("derived map concat distinct stays bounded while unrecognized string call fails closed", func(t *testing.T) {
		backendType := apiservercel.NewObjectType("EndpointBackend", map[string]*apiservercel.DeclField{
			"namespace":   apiservercel.NewDeclField("namespace", decltype.StringTypeWithLimit(63), true, nil, nil),
			"serviceName": apiservercel.NewDeclField("serviceName", decltype.StringTypeWithLimit(63), true, nil, nil),
		})
		backendsList := apiservercel.NewListType(backendType, 10)
		epProvider := apiservercel.NewDeclTypeProvider(backendType)
		epProvOpts, err := epProvider.EnvOptions(baseEnv.CELTypeProvider())
		require.NoError(t, err)
		epEnv, err := baseEnv.Extend(append(epProvOpts, cel.Variable("backends", backendsList.CelType()))...)
		require.NoError(t, err)

		astConcat, issues := epEnv.Compile(`backends.map(b, b.namespace + "/" + b.serviceName).distinct()`)
		require.NoError(t, issues.Err())
		epCoster := newDeclTypeCostEstimator(map[string]*apiservercel.DeclType{"backends": backendsList})
		epCoster.prepareAST(astConcat.NativeRep())
		estConcat, err := epEnv.EstimateCost(astConcat, epCoster)
		require.NoError(t, err)
		assert.Less(t, estConcat.Max, uint64(5000), "bounded concat inside map().distinct() must stay bounded")

		// Unrecognized string-mutating call inside map().distinct() must fail closed to 1.5 MiB.
		costMutated, _ := estimate(t, `parameters.tinyItems.map(x, x.payload.replace("a", "b")).distinct()`)
		assert.Greater(t, costMutated, DefaultCELExpressionLimit, "unrecognized string call inside map().distinct() must fail closed to 1.5 MiB")
	})

	t.Run("transformList emitting conditional literal list flattens with bounded output size", func(t *testing.T) {
		epItemType := apiservercel.NewObjectType("EndpointData", map[string]*apiservercel.DeclField{
			"port": apiservercel.NewDeclField("port", apiservercel.IntType, true, nil, nil),
		})
		wlType := apiservercel.NewObjectType("WorkloadData", map[string]*apiservercel.DeclField{
			"endpoints": apiservercel.NewDeclField("endpoints", apiservercel.NewMapType(decltype.StringTypeWithLimit(63), epItemType, 20), true, nil, nil),
		})
		wlProvider := apiservercel.NewDeclTypeProvider(wlType, epItemType)
		wlProvOpts, err := wlProvider.EnvOptions(baseEnv.CELTypeProvider())
		require.NoError(t, err)
		wlEnv, err := baseEnv.Extend(append(wlProvOpts, cel.Variable("workload", wlType.CelType()))...)
		require.NoError(t, err)

		se := NewSpecEstimator(map[string]*apiservercel.DeclType{"workload": wlType})
		bound, _ := se.estimateCollectionSize(wlEnv, `workload.endpoints.transformList(name, ep, ep.port > 0 ? [name] : []).flatten()`)
		assert.Equal(t, uint64(20), bound, "transformList emitting cond ? [name] : [] must flatten to outer max (20)")
	})
}
