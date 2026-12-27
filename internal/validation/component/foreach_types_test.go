// Copyright 2025 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package component

import (
	"testing"

	"github.com/google/cel-go/cel"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiextschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	apiservercel "k8s.io/apiserver/pkg/cel"

	"github.com/openriti-platform/openriti/api/v1alpha1"
	"github.com/openriti-platform/openriti/internal/limits"
	"github.com/openriti-platform/openriti/internal/schema"
	"github.com/openriti-platform/openriti/internal/template"
	"github.com/openriti-platform/openriti/internal/validation/cost"
	"github.com/openriti-platform/openriti/internal/validation/schemautil"
)

func TestForEachType_String(t *testing.T) {
	assert.Equal(t, "list", forEachList.String())
	assert.Equal(t, "map", forEachMap.String())
	assert.Equal(t, "unknown", forEachUnknown.String())
}

func TestAnalyzeForEachExpression(t *testing.T) {
	env, _, err := buildComponentCELEnv(SchemaOptions{})
	require.NoError(t, err)

	t.Run("default varName is item", func(t *testing.T) {
		info, err := analyzeForEachExpression(`["a","b"]`, "", env)
		require.NoError(t, err)
		require.NotNil(t, info)
		assert.Equal(t, "item", info.VarName)
	})

	t.Run("custom varName preserved", func(t *testing.T) {
		info, err := analyzeForEachExpression(`["a","b"]`, "elem", env)
		require.NoError(t, err)
		require.NotNil(t, info)
		assert.Equal(t, "elem", info.VarName)
	})

	t.Run("list expression returns forEachList", func(t *testing.T) {
		info, err := analyzeForEachExpression(`["a","b","c"]`, "item", env)
		require.NoError(t, err)
		require.NotNil(t, info)
		assert.Equal(t, forEachList, info.Type)
		assert.NotNil(t, info.ElementType)
	})

	t.Run("map expression returns forEachMap", func(t *testing.T) {
		info, err := analyzeForEachExpression(`{"key1": "val1", "key2": "val2"}`, "item", env)
		require.NoError(t, err)
		require.NotNil(t, info)
		assert.Equal(t, forEachMap, info.Type)
		assert.NotNil(t, info.KeyType)
		assert.NotNil(t, info.ValueType)
	})

	t.Run("parse error returns error", func(t *testing.T) {
		_, err := analyzeForEachExpression("@@@", "item", env)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid forEach expression")
	})

	t.Run("type check error returns unknown type", func(t *testing.T) {
		// Reference an undeclared variable — type-check fails but should return unknown
		info, err := analyzeForEachExpression("undeclaredVar", "item", env)
		require.NoError(t, err)
		require.NotNil(t, info)
		assert.Equal(t, forEachUnknown, info.Type)
		assert.Equal(t, cel.DynType, info.VarType)
	})

	t.Run("workload.endpoints returns forEachMap", func(t *testing.T) {
		info, err := analyzeForEachExpression("workload.endpoints", "ep", env)
		require.NoError(t, err)
		require.NotNil(t, info)
		assert.Equal(t, forEachMap, info.Type)
	})
}

func TestExtendEnvWithForEach(t *testing.T) {
	env, _, err := buildComponentCELEnv(SchemaOptions{})
	require.NoError(t, err)
	validator, err := NewCELValidator(ComponentTypeResource, SchemaOptions{})
	require.NoError(t, err)

	t.Run("nil info returns env unchanged", func(t *testing.T) {
		result, err := extendEnvWithForEach(env, nil, validator.GetTypeProvider())
		require.NoError(t, err)
		assert.Equal(t, env, result)
	})

	t.Run("list forEach extends with variable", func(t *testing.T) {
		info := &forEachInfo{
			Type:        forEachList,
			VarName:     "item",
			VarType:     cel.StringType,
			ElementType: cel.StringType,
		}
		result, err := extendEnvWithForEach(env, info, validator.GetTypeProvider())
		require.NoError(t, err)
		// Verify the variable is available in the extended env
		_, issues := result.Compile("item")
		assert.Nil(t, issues.Err())
	})

	t.Run("unknown forEach extends with DynType", func(t *testing.T) {
		info := &forEachInfo{
			Type:    forEachUnknown,
			VarName: "item",
			VarType: cel.DynType,
		}
		result, err := extendEnvWithForEach(env, info, validator.GetTypeProvider())
		require.NoError(t, err)
		_, issues := result.Compile("item")
		assert.Nil(t, issues.Err())
	})

	t.Run("map forEach extends with MapEntry type", func(t *testing.T) {
		info := &forEachInfo{
			Type:      forEachMap,
			VarName:   "entry",
			VarType:   cel.DynType,
			KeyType:   cel.StringType,
			ValueType: cel.DynType,
		}
		result, err := extendEnvWithForEach(env, info, validator.GetTypeProvider())
		require.NoError(t, err)
		// Verify key and value fields are accessible
		_, issues := result.Compile("entry.key")
		assert.Nil(t, issues.Err())
		_, issues = result.Compile("entry.value")
		assert.Nil(t, issues.Err())
	})
}

func TestResolveValueDeclType(t *testing.T) {
	_, provider, err := buildComponentCELEnv(SchemaOptions{})
	require.NoError(t, err)

	t.Run("nil valueType returns DynType", func(t *testing.T) {
		result := resolveValueDeclType(nil, provider)
		assert.NotNil(t, result)
	})

	t.Run("nil provider returns DynType", func(t *testing.T) {
		result := resolveValueDeclType(cel.StringType, nil)
		assert.NotNil(t, result)
	})

	t.Run("non-struct kind returns matching scalar DeclType", func(t *testing.T) {
		result := resolveValueDeclType(cel.StringType, provider)
		require.NotNil(t, result)
		assert.Equal(t, "string", result.TypeName())
	})
}

func TestForEach_ExactTypesBoundsAndNoShadowing(t *testing.T) {
	rawSchema := `{
		"type": "object",
		"properties": {
			"stringMap": {
				"type": "object",
				"maxProperties": 7,
				"additionalProperties": {"type": "string", "maxLength": 32}
			},
			"listMap": {
				"type": "object",
				"maxProperties": 7,
				"additionalProperties": {"type": "array", "maxItems": 5, "items": {"type": "string", "maxLength": 16}}
			},
			"unionItems": {
				"type": "object",
				"maxProperties": 10,
				"additionalProperties": {
					"type": "object",
					"properties": {
						"cfg": {
							"oneOf": [
								{"type": "string", "maxLength": 16},
								{"type": "object", "properties": {"a": {"type": "string"}}}
							]
						}
					}
				}
			},
			"tags": {"type": "array", "maxItems": 10, "items": {"type": "string", "maxLength": 64}},
			"matrix": {
				"type": "array",
				"maxItems": 10,
				"items": {"type": "array", "maxItems": 5, "items": {"type": "string", "maxLength": 32}}
			}
		}
	}`
	sec := &v1alpha1.SchemaSection{OpenAPIV3Schema: &runtime.RawExtension{Raw: []byte(rawSchema)}}
	paramSchema, _, _, errs := schemautil.ExtractAndValidateSchemas(sec, nil, field.NewPath("spec"), limits.DefaultSchemaDefaults())
	require.Empty(t, errs)

	compEnv, compProv, _, err := BuildComponentCELEnvWithRoots(SchemaOptions{ParametersSchema: paramSchema})
	require.NoError(t, err)
	epEnv, epProv, _, err := BuildEndpointCELEnvWithRoots(SchemaOptions{})
	require.NoError(t, err)

	t.Run("map forEach preserves key and value DeclType bounds", func(t *testing.T) {
		cases := []struct {
			expr        string
			wantValType string
			wantValMax  int64
			wantKeyMax  int64
		}{
			{"metadata.annotations", "string", limits.MaxAnnotationValueLength, limits.MaxQualifiedNameLength},
			{"derived.endpointResources", "list", limits.MaxEndpointResourcesPerEp, limits.MaxKubernetesNameLength},
			{"parameters.stringMap", "string", 32, 0},
			{"parameters.listMap", "list", 5, 0},
		}
		for _, tc := range cases {
			info, err := analyzeForEachExpression(tc.expr, "item", compEnv)
			require.NoError(t, err)
			_, err = extendEnvWithForEach(compEnv, info, compProv)
			require.NoError(t, err)
			assert.Equal(t, tc.wantValType, info.VarDeclType.Fields["value"].Type.TypeName(), tc.expr)
			assert.Equal(t, tc.wantValMax, info.VarDeclType.Fields["value"].Type.MaxElements, tc.expr)
			assert.Equal(t, tc.wantKeyMax, info.VarDeclType.Fields["key"].Type.MaxElements, tc.expr)
		}
	})

	t.Run("map forEach enforces static type checking on non-struct values and non-string keys", func(t *testing.T) {
		annInfo, err := analyzeForEachExpression("metadata.annotations", "ann", compEnv)
		require.NoError(t, err)
		annExt, err := extendEnvWithForEach(compEnv, annInfo, compProv)
		require.NoError(t, err)
		_, iss := annExt.Compile("ann.value + 123")
		assert.Error(t, iss.Err(), "string map value must reject + int")

		intMapInfo, err := analyzeForEachExpression(`{1: "a", 2: "b"}`, "item", compEnv)
		require.NoError(t, err)
		intMapExt, err := extendEnvWithForEach(compEnv, intMapInfo, compProv)
		require.NoError(t, err)
		_, iss = intMapExt.Compile("item.key + 1")
		assert.NoError(t, iss.Err(), "int map key must allow + 1")
	})

	t.Run("map forEach preserves nominal equality and dyn oneOf fields", func(t *testing.T) {
		ct := &v1alpha1.ComponentType{
			Spec: v1alpha1.ComponentTypeSpec{
				Resources: []v1alpha1.ResourceTemplate{
					{
						ID:       "oneof-scalar",
						ForEach:  "${parameters.unionItems}",
						Var:      "item",
						Template: &runtime.RawExtension{Raw: []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"cm1"},"data":{"ok":"${item.value.cfg == 'foo'}"}}`)},
					},
					{
						ID:       "endpoint-eq",
						ForEach:  "${workload.endpoints}",
						Var:      "ep",
						Template: &runtime.RawExtension{Raw: []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"cm2"},"data":{"same":"${ep.value == workload.endpoints['http']}"}}`)},
					},
				},
			},
		}
		assert.Empty(t, ValidateComponentTypeResourcesWithSchema(ct, paramSchema, nil))
	})

	t.Run("list forEach preserves scalar bounds and nested list/map DeclTypes", func(t *testing.T) {
		tagsInfo, err := analyzeForEachExpression("parameters.tags", "tag", compEnv)
		require.NoError(t, err)
		_, err = extendEnvWithForEach(compEnv, tagsInfo, compProv)
		require.NoError(t, err)
		require.NotNil(t, tagsInfo.VarDeclType)
		assert.Equal(t, int64(64), tagsInfo.VarDeclType.MaxElements)

		matInfo, err := analyzeForEachExpression("parameters.matrix", "row", compEnv)
		require.NoError(t, err)
		_, err = extendEnvWithForEach(compEnv, matInfo, compProv)
		require.NoError(t, err)
		require.NotNil(t, matInfo.VarDeclType)
		assert.True(t, matInfo.VarDeclType.IsList())
		assert.Equal(t, int64(5), matInfo.VarDeclType.MaxElements)
		assert.Equal(t, int64(32), matInfo.VarDeclType.ElemType.MaxElements)

		rulesBackendsInfo, err := analyzeForEachExpression("rules.map(r, r.backends)", "bs", epEnv)
		require.NoError(t, err)
		_, err = extendEnvWithForEach(epEnv, rulesBackendsInfo, epProv)
		require.NoError(t, err)
		require.NotNil(t, rulesBackendsInfo.VarDeclType)
		assert.True(t, rulesBackendsInfo.VarDeclType.IsList())
		assert.Equal(t, limits.MaxEndpointBackendRefs, rulesBackendsInfo.VarDeclType.MaxElements)

		selectorsInfo, err := analyzeForEachExpression("backends.map(b, b.podSelectors)", "sel", epEnv)
		require.NoError(t, err)
		_, err = extendEnvWithForEach(epEnv, selectorsInfo, epProv)
		require.NoError(t, err)
		require.NotNil(t, selectorsInfo.VarDeclType)
		assert.True(t, selectorsInfo.VarDeclType.IsMap())
		assert.Equal(t, limits.MaxMetadataPodSelectors, selectorsInfo.VarDeclType.MaxElements)
	})

	t.Run("orValue, flatten(depth), transformList shadowing, and list literals preserve unbounded ceilings", func(t *testing.T) {
		sec := &v1alpha1.SchemaSection{OpenAPIV3Schema: &runtime.RawExtension{Raw: []byte(`{
			"type": "object",
			"properties": {
				"small": {"type": "array", "maxItems": 2, "items": {"type": "string", "maxLength": 4}},
				"huge": {"type": "array", "maxItems": 2, "items": {"type": "string"}},
				"hugeMap": {"type": "object", "maxProperties": 2, "additionalProperties": {"type": "string"}},
				"matrix": {"type": "array", "maxItems": 2, "items": {"type": "array", "items": {"type": "string", "maxLength": 4}}},
				"cube": {"type": "array", "maxItems": 2, "items": {"type": "array", "maxItems": 2, "items": {"type": "array", "maxItems": 2, "items": {"type": "string"}}}}
			}
		}`)}}
		schemaWithUnbounded, _, _, errs := schemautil.ExtractAndValidateSchemas(sec, nil, field.NewPath("spec"), limits.SchemaDefaults{})
		require.Empty(t, errs)
		env2, prov2, _, err := BuildComponentCELEnvWithRoots(SchemaOptions{ParametersSchema: schemaWithUnbounded})
		require.NoError(t, err)

		// orValue with unbounded fallback widens element MaxElements to 0 (unbounded).
		orInfo, err := analyzeForEachExpression("parameters.?small.orValue(parameters.huge)", "s", env2)
		require.NoError(t, err)
		_, err = extendEnvWithForEach(env2, orInfo, prov2)
		require.NoError(t, err)
		require.NotNil(t, orInfo.VarDeclType)
		assert.Equal(t, int64(0), orInfo.VarDeclType.MaxElements)

		// flatten(0) keeps inner list (MaxElements == 0), NOT inner string(4).
		flat0, err := analyzeForEachExpression("parameters.matrix.flatten(0)", "row", env2)
		require.NoError(t, err)
		_, err = extendEnvWithForEach(env2, flat0, prov2)
		require.NoError(t, err)
		require.NotNil(t, flat0.VarDeclType)
		assert.True(t, flat0.VarDeclType.IsList())
		assert.Equal(t, int64(0), flat0.VarDeclType.MaxElements)

		// flatten(2) descends two levels to leaf unbounded string (MaxElements == 0).
		flat2, err := analyzeForEachExpression("parameters.cube.flatten(2)", "s", env2)
		require.NoError(t, err)
		_, err = extendEnvWithForEach(env2, flat2, prov2)
		require.NoError(t, err)
		require.NotNil(t, flat2.VarDeclType)
		assert.False(t, flat2.VarDeclType.IsList())
		assert.Equal(t, int64(0), flat2.VarDeclType.MaxElements)

		// 2-var transformList shadows outer IterVar `v` with map value (unbounded).
		tlInfo, err := analyzeForEachExpression("parameters.small.map(v, parameters.hugeMap.transformList(k, v, v))[0]", "s", env2)
		require.NoError(t, err)
		_, err = extendEnvWithForEach(env2, tlInfo, prov2)
		require.NoError(t, err)
		require.NotNil(t, tlInfo.VarDeclType)
		assert.Equal(t, int64(0), tlInfo.VarDeclType.MaxElements)

		// List literal over platform unbounded file value preserves 1.5 MiB MaxElements.
		litInfo, err := analyzeForEachExpression("[configurations.configs.files[0].value]", "big", env2)
		require.NoError(t, err)
		_, err = extendEnvWithForEach(env2, litInfo, prov2)
		require.NoError(t, err)
		require.NotNil(t, litInfo.VarDeclType)
		assert.Equal(t, int64(limits.MaxKubernetesObjectSize), litInfo.VarDeclType.MaxElements)
	})
}

func TestResolveForEachLoop_CollectionSizePropagation(t *testing.T) {
	env, err := cel.NewEnv(
		cel.Variable("large", cel.ListType(cel.StringType)),
	)
	require.NoError(t, err)

	roots := map[string]*apiservercel.DeclType{
		"large": apiservercel.NewListType(apiservercel.StringType, 3000),
	}
	est := cost.NewSpecEstimator(roots)

	// Statically known empty collection must yield Bound = 0.
	_, bound, err := applyForEachLoop(est.Resource("empty-loop"), env, nil, "empty-loop", "${[]}", "item", "resources[empty-loop].forEach")
	require.NoError(t, err)
	assert.Equal(t, uint64(0), bound)

	// Bound > DefaultCELForEachLimit returns unclamped bound so admission rejects in ModeEnforce.
	_, bound, err = applyForEachLoop(est.Resource("large-loop"), env, nil, "large-loop", "${large}", "item", "resources[large-loop].forEach")
	require.NoError(t, err)
	assert.Equal(t, uint64(3000), bound)

	// List literals resolve to their exact element count instead of unbounded.
	_, bound, err = applyForEachLoop(est.Resource("lit-loop"), env, nil, "lit-loop", "${['a', 'b']}", "item", "resources[lit-loop].forEach")
	require.NoError(t, err)
	assert.Equal(t, uint64(2), bound)

	// SetForEach must preserve Bound == 0 (and not leave the default loopBound = 1).
	emptyEst := cost.NewSpecEstimator(nil)
	r := emptyEst.Resource("empty-loop")
	r.SetForEach(env, "resources[empty-loop].forEach", "${[]}", "item", nil)
	r.AddExpr(env, "resources[empty-loop].template.name", "'hello'")

	res := emptyEst.Result()
	require.Len(t, res.Resources, 1)
	assert.Equal(t, uint64(0), res.Resources[0].LoopBound)
	assert.Equal(t, uint64(0), res.TotalForEachExpansions)
	assert.Equal(t, cost.VerdictWithinBudget, res.Verdict)
}

func TestValidateResourcesWithSchema_MapForEachNestedObjectAndEmptyObject(t *testing.T) {
	maxProps := int64(5)
	maxItems := int64(5)
	cases := []struct {
		name string
		xs   apiextschema.Structural
	}{
		{
			name: "array of objects with string property",
			xs: apiextschema.Structural{
				Generic:         apiextschema.Generic{Type: "array"},
				ValueValidation: &apiextschema.ValueValidation{MaxItems: &maxItems},
				Items: &apiextschema.Structural{
					Generic: apiextschema.Generic{Type: "object"},
					Properties: map[string]apiextschema.Structural{
						"name": {Generic: apiextschema.Generic{Type: "string"}},
					},
				},
			},
		},
		{
			name: "empty object schema",
			xs: apiextschema.Structural{
				Generic: apiextschema.Generic{Type: "object"},
			},
		},
		{
			name: "nested map of objects",
			xs: apiextschema.Structural{
				Generic:         apiextschema.Generic{Type: "object"},
				ValueValidation: &apiextschema.ValueValidation{MaxProperties: &maxProps},
				AdditionalProperties: &apiextschema.StructuralOrBool{
					Structural: &apiextschema.Structural{
						Generic: apiextschema.Generic{Type: "object"},
						Properties: map[string]apiextschema.Structural{
							"port": {Generic: apiextschema.Generic{Type: "integer"}},
						},
					},
				},
			},
		},
		{
			name: "array of strings",
			xs: apiextschema.Structural{
				Generic:         apiextschema.Generic{Type: "array"},
				ValueValidation: &apiextschema.ValueValidation{MaxItems: &maxItems},
				Items:           &apiextschema.Structural{Generic: apiextschema.Generic{Type: "string"}},
			},
		},
		{
			name: "trivial scalar string",
			xs: apiextschema.Structural{
				Generic: apiextschema.Generic{Type: "string"},
			},
		},
	}

	resources := []v1alpha1.ResourceTemplate{
		{
			ID:      "route-cm",
			ForEach: "${parameters.routes}",
			Var:     "item",
			Template: &runtime.RawExtension{
				Raw: []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"${item.key}"}}`),
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			paramsSchema := &apiextschema.Structural{
				Generic: apiextschema.Generic{Type: "object"},
				Properties: map[string]apiextschema.Structural{
					"routes": {
						Generic:         apiextschema.Generic{Type: "object"},
						ValueValidation: &apiextschema.ValueValidation{MaxProperties: &maxProps},
						AdditionalProperties: &apiextschema.StructuralOrBool{
							Structural: &apiextschema.Structural{
								Generic: apiextschema.Generic{Type: "object"},
								Properties: map[string]apiextschema.Structural{
									"xs": tc.xs,
								},
							},
						},
					},
				},
			}
			errs := ValidateResourcesWithSchema(resources, nil, nil, nil, paramsSchema, nil, field.NewPath("spec"))
			assert.Empty(t, errs)
		})
	}
}

func TestXKubernetesExtensions_EndToEndCostEstimation(t *testing.T) {
	rawSchema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"portBounded": map[string]any{
				"x-kubernetes-int-or-string": true,
				"maxLength":                  16,
			},
			"rawBounded": map[string]any{
				"type":                                 "object",
				"x-kubernetes-preserve-unknown-fields": true,
				"maxProperties":                        10,
			},
			"rawUnbounded": map[string]any{
				"type":                                 "object",
				"x-kubernetes-preserve-unknown-fields": true,
			},
			"embeddedBounded": map[string]any{
				"type":                           "object",
				"x-kubernetes-embedded-resource": true,
				"maxProperties":                  12,
			},
			"listMapBounded": map[string]any{
				"type":                       "array",
				"x-kubernetes-list-type":     "map",
				"x-kubernetes-list-map-keys": []any{"name"},
				"maxItems":                   15,
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"name": map[string]any{"type": "string", "maxLength": 32},
					},
				},
			},
		},
	}
	structural, err := schema.OpenAPIV3ToStructural(rawSchema, limits.DefaultSchemaDefaults())
	require.NoError(t, err)
	paramDT := schemautil.SchemaToDeclType(structural, "Parameters")
	roots := map[string]*apiservercel.DeclType{"parameters": paramDT}

	env, err := cel.NewEnv(append(
		template.BaseCELExtensions(),
		cost.EnvOptions(),
		cel.Variable("parameters", cel.DynType),
	)...)
	require.NoError(t, err)

	estOK := cost.NewSpecEstimator(roots)
	r := estOK.Resource("xk")
	r.AddExpr(env, "xk.portBounded", `${riti_hash(string(parameters.portBounded))}`)
	r.AddExpr(env, "xk.rawBounded", `${parameters.rawBounded.all(k, k != "")}`)
	r.AddExpr(env, "xk.embeddedBounded", `${parameters.embeddedBounded.all(k, k != "")}`)
	r.AddExpr(env, "xk.listMap", `${parameters.listMapBounded.map(x, x.name)}`)
	assert.Equal(t, cost.VerdictWithinBudget, estOK.Result().Verdict)

	estUnb := cost.NewSpecEstimator(roots)
	estUnb.Resource("xk").AddExpr(env, "xk.rawUnb", `${parameters.rawUnbounded.all(k, k.contains("abc"))}`)
	outUnb := estUnb.Result()
	assert.Equal(t, cost.VerdictOverBudget, outUnb.Verdict)
	assert.NotEmpty(t, outUnb.Resources[0].Expressions[0].MissingBounds)

	estUnbLoop := cost.NewSpecEstimator(roots)
	estUnbLoop.Resource("xkLoop").SetForEach(env, "resources[xkLoop].forEach", "${parameters.rawUnbounded}", "item", nil)
	assert.Equal(t, cost.VerdictOverBudget, estUnbLoop.Result().Verdict)
}
