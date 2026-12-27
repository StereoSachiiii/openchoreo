// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package schemautil

import (
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiextschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	apiservercel "k8s.io/apiserver/pkg/cel"

	"github.com/openriti-platform/openriti/api/v1alpha1"
	"github.com/openriti-platform/openriti/internal/limits"
)

func int64Ptr(v int64) *int64 { return &v }

func TestMergeStructural_OneOfUnboundedBranchDropsBound(t *testing.T) {
	// Branch A has explicit maxItems=10; Branch B has nil ValueValidation (unbounded).
	// Under oneOf/anyOf (maxInt64Ptr), the union must be unbounded (nil), never 10.
	branchA := apiextschema.Structural{
		Generic:         apiextschema.Generic{Type: schemaTypeArray},
		ValueValidation: &apiextschema.ValueValidation{MaxItems: int64Ptr(10)},
	}
	branchB := apiextschema.Structural{
		Generic: apiextschema.Generic{Type: schemaTypeArray},
	}

	union := mergeStructural(branchA, branchB, mergeUnion)
	require.NotNil(t, union.ValueValidation)
	assert.Nil(t, union.ValueValidation.MaxItems, "union with an unbounded branch must not keep branch A's maxItems")

	// Under allOf (minDeclaredBound), branch A's bound still constrains the intersection.
	inter := mergeStructural(branchA, branchB, mergeIntersect)
	require.NotNil(t, inter.ValueValidation)
	require.NotNil(t, inter.ValueValidation.MaxItems)
	assert.Equal(t, int64(10), *inter.ValueValidation.MaxItems)
}

func TestMergeStructural_AdditionalPropertiesMerged(t *testing.T) {
	mapA := apiextschema.Structural{
		Generic: apiextschema.Generic{Type: schemaTypeObject},
		AdditionalProperties: &apiextschema.StructuralOrBool{
			Structural: &apiextschema.Structural{
				Generic:         apiextschema.Generic{Type: schemaTypeString},
				ValueValidation: &apiextschema.ValueValidation{MaxLength: int64Ptr(20)},
			},
		},
	}
	mapB := apiextschema.Structural{
		Generic: apiextschema.Generic{Type: schemaTypeObject},
		AdditionalProperties: &apiextschema.StructuralOrBool{
			Structural: &apiextschema.Structural{
				Generic:         apiextschema.Generic{Type: schemaTypeString},
				ValueValidation: &apiextschema.ValueValidation{MaxLength: int64Ptr(80)},
			},
		},
	}

	// oneOf/anyOf takes the max across branches (80).
	union := mergeStructural(mapA, mapB, mergeUnion)
	require.NotNil(t, union.AdditionalProperties)
	require.NotNil(t, union.AdditionalProperties.Structural)
	require.NotNil(t, union.AdditionalProperties.Structural.ValueValidation.MaxLength)
	assert.Equal(t, int64(80), *union.AdditionalProperties.Structural.ValueValidation.MaxLength)

	// allOf takes the min across branches (20).
	inter := mergeStructural(mapA, mapB, mergeIntersect)
	require.NotNil(t, inter.AdditionalProperties.Structural.ValueValidation.MaxLength)
	assert.Equal(t, int64(20), *inter.AdditionalProperties.Structural.ValueValidation.MaxLength)
}

func TestNormalizeForCEL_OneOfAndHybridObjectBounds(t *testing.T) {
	t.Run("oneOf takes max bound when all branches are bounded", func(t *testing.T) {
		s := &apiextschema.Structural{
			ValueValidation: &apiextschema.ValueValidation{
				OneOf: []apiextschema.NestedValueValidation{
					{
						ForbiddenGenerics: apiextschema.Generic{Type: schemaTypeArray},
						ValueValidation:   apiextschema.ValueValidation{MaxItems: int64Ptr(10)},
					},
					{
						ForbiddenGenerics: apiextschema.Generic{Type: schemaTypeArray},
						ValueValidation:   apiextschema.ValueValidation{MaxItems: int64Ptr(25)},
					},
				},
			},
		}
		dt := SchemaToDeclType(s, "UnionList")
		assert.Equal(t, int64(25), dt.MaxElements)
	})

	t.Run("oneOf with hybrid object missing maxProperties stays unbounded", func(t *testing.T) {
		s := &apiextschema.Structural{
			Generic: apiextschema.Generic{Type: schemaTypeObject},
			ValueValidation: &apiextschema.ValueValidation{
				OneOf: []apiextschema.NestedValueValidation{
					{
						ForbiddenGenerics: apiextschema.Generic{Type: schemaTypeObject},
						ValueValidation:   apiextschema.ValueValidation{MaxProperties: int64Ptr(10)},
					},
					{
						ForbiddenGenerics: apiextschema.Generic{Type: schemaTypeObject},
						Properties: map[string]apiextschema.NestedValueValidation{
							"fixed": {ForbiddenGenerics: apiextschema.Generic{Type: schemaTypeString}},
						},
						AdditionalProperties: &apiextschema.NestedValueValidation{
							ForbiddenGenerics: apiextschema.Generic{Type: schemaTypeString},
						},
					},
				},
			},
		}
		norm := NormalizeForCEL(s)
		assert.Nil(t, norm.ValueValidation.MaxProperties, "unbounded hybrid branch must prevent synthesizing maxProperties=10")
	})
}

func TestSchemaToDeclType_XKubernetesExtensions(t *testing.T) {
	t.Run("hybrid object with properties and preserve-unknown-fields keeps maxProperties", func(t *testing.T) {
		s := &apiextschema.Structural{
			Generic:         apiextschema.Generic{Type: schemaTypeObject},
			Extensions:      apiextschema.Extensions{XPreserveUnknownFields: true},
			ValueValidation: &apiextschema.ValueValidation{MaxProperties: int64Ptr(501)},
			Properties: map[string]apiextschema.Structural{
				"known": {Generic: apiextschema.Generic{Type: schemaTypeString}},
			},
		}
		dt := SchemaToDeclType(s, "HybridConfig")
		assert.Equal(t, int64(501), dt.MaxElements)
	})

	t.Run("untyped preserve-unknown-fields normalizes to bounded map", func(t *testing.T) {
		s := &apiextschema.Structural{
			Extensions:      apiextschema.Extensions{XPreserveUnknownFields: true},
			ValueValidation: &apiextschema.ValueValidation{MaxProperties: int64Ptr(500)},
		}
		dt := SchemaToDeclType(s, "RawMap")
		assert.True(t, dt.IsMap(), "untyped preserve-unknown-fields should normalize to a MapType")
		assert.Equal(t, int64(500), dt.MaxElements)
	})

	t.Run("embedded resource without preserve-unknown-fields normalizes to map", func(t *testing.T) {
		s := &apiextschema.Structural{
			Generic:         apiextschema.Generic{Type: schemaTypeObject},
			Extensions:      apiextschema.Extensions{XEmbeddedResource: true},
			ValueValidation: &apiextschema.ValueValidation{MaxProperties: int64Ptr(100)},
		}
		dt := SchemaToDeclType(s, "EmbeddedManifest")
		assert.True(t, dt.IsMap(), "embedded resource without properties should normalize to a MapType")
		assert.Equal(t, int64(100), dt.MaxElements)
	})

	t.Run("int-or-string with and without maxLength", func(t *testing.T) {
		bounded := &apiextschema.Structural{
			Extensions:      apiextschema.Extensions{XIntOrString: true},
			ValueValidation: &apiextschema.ValueValidation{MaxLength: int64Ptr(32)},
		}
		dtBounded := SchemaToDeclType(bounded, "BoundedPort")
		assert.Equal(t, int64(32), dtBounded.MaxElements)

		unbounded := &apiextschema.Structural{
			Extensions: apiextschema.Extensions{XIntOrString: true},
		}
		dtUnbounded := SchemaToDeclType(unbounded, "UnboundedPort")
		assert.Equal(t, int64(0), dtUnbounded.MaxElements)
	})

	t.Run("list-type and map-type preserve declared bounds", func(t *testing.T) {
		listType := "map"
		mapType := "granular"
		arr := &apiextschema.Structural{
			Generic:         apiextschema.Generic{Type: schemaTypeArray},
			Extensions:      apiextschema.Extensions{XListType: &listType, XListMapKeys: []string{"name"}},
			ValueValidation: &apiextschema.ValueValidation{MaxItems: int64Ptr(25)},
			Items: &apiextschema.Structural{
				Generic: apiextschema.Generic{Type: schemaTypeObject},
				Properties: map[string]apiextschema.Structural{
					"name": {Generic: apiextschema.Generic{Type: schemaTypeString}},
				},
			},
		}
		dtArr := SchemaToDeclType(arr, "MapList")
		assert.True(t, dtArr.IsList())
		assert.Equal(t, int64(25), dtArr.MaxElements)

		m := &apiextschema.Structural{
			Generic:         apiextschema.Generic{Type: schemaTypeObject},
			Extensions:      apiextschema.Extensions{XMapType: &mapType},
			ValueValidation: &apiextschema.ValueValidation{MaxProperties: int64Ptr(40)},
			AdditionalProperties: &apiextschema.StructuralOrBool{
				Structural: &apiextschema.Structural{Generic: apiextschema.Generic{Type: schemaTypeString}},
			},
		}
		dtMap := SchemaToDeclType(m, "GranularMap")
		assert.True(t, dtMap.IsMap())
		assert.Equal(t, int64(40), dtMap.MaxElements)
	})
}

func TestSchemaToDeclType_ConcurrentScalarAllOfNoRace(t *testing.T) {
	scalarTypes := []string{"integer", "boolean", "number", "string"}
	var wg sync.WaitGroup
	for g := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 200 {
				typ := scalarTypes[(id+i)%len(scalarTypes)]
				s := &apiextschema.Structural{
					Generic: apiextschema.Generic{Type: typ},
					ValueValidation: &apiextschema.ValueValidation{
						AllOf: []apiextschema.NestedValueValidation{{}},
					},
				}
				dt := SchemaToDeclType(s, "ScalarAllOf")
				assert.NotNil(t, dt)
			}
		}(g)
	}
	wg.Wait()
}

func TestSchemaToDeclType_CompositionAndMapKeyRegressions(t *testing.T) {
	t.Run("nested oneOf containing unbounded anyOf stays unbounded", func(t *testing.T) {
		s := &apiextschema.Structural{
			ValueValidation: &apiextschema.ValueValidation{
				OneOf: []apiextschema.NestedValueValidation{
					{
						ForbiddenGenerics: apiextschema.Generic{Type: schemaTypeString},
						ValueValidation:   apiextschema.ValueValidation{MaxLength: int64Ptr(5)},
					},
					{
						ValueValidation: apiextschema.ValueValidation{
							AnyOf: []apiextschema.NestedValueValidation{
								{
									ForbiddenGenerics: apiextschema.Generic{Type: schemaTypeArray},
									Items: &apiextschema.NestedValueValidation{
										ForbiddenGenerics: apiextschema.Generic{Type: schemaTypeString},
									},
								},
							},
						},
					},
				},
			},
		}
		dt := SchemaToDeclType(s, "NestedUnion")
		assert.Equal(t, int64(0), dt.MaxElements, "nested unbounded anyOf must not inherit sibling maxLength=5")
	})

	t.Run("anyOf with untyped catch-all branch stays unbounded", func(t *testing.T) {
		s := &apiextschema.Structural{
			ValueValidation: &apiextschema.ValueValidation{
				AnyOf: []apiextschema.NestedValueValidation{
					{
						ForbiddenGenerics: apiextschema.Generic{Type: schemaTypeString},
						ValueValidation:   apiextschema.ValueValidation{MaxLength: int64Ptr(5)},
					},
					{},
				},
			},
		}
		dt := SchemaToDeclType(s, "CatchAll")
		assert.Equal(t, int64(0), dt.MaxElements, "untyped {} branch must leave composition unbounded")
	})

	t.Run("allOf with array and irrelevant maxLength stays unbounded", func(t *testing.T) {
		s := &apiextschema.Structural{
			ValueValidation: &apiextschema.ValueValidation{
				AllOf: []apiextschema.NestedValueValidation{
					{
						ForbiddenGenerics: apiextschema.Generic{Type: schemaTypeArray},
						Items: &apiextschema.NestedValueValidation{
							ForbiddenGenerics: apiextschema.Generic{Type: schemaTypeString},
						},
					},
					{
						ValueValidation: apiextschema.ValueValidation{MaxLength: int64Ptr(5)},
					},
				},
			},
		}
		dt := SchemaToDeclType(s, "AllOfIrrelevantBound")
		assert.Equal(t, int64(0), dt.MaxElements, "maxLength does not bound an array in allOf")
	})

	t.Run("schema map KeyType stays unbounded (not capped at 253 bytes)", func(t *testing.T) {
		s := &apiextschema.Structural{
			Generic:         apiextschema.Generic{Type: schemaTypeObject},
			ValueValidation: &apiextschema.ValueValidation{MaxProperties: int64Ptr(10)},
			AdditionalProperties: &apiextschema.StructuralOrBool{
				Structural: &apiextschema.Structural{
					Generic:         apiextschema.Generic{Type: schemaTypeString},
					ValueValidation: &apiextschema.ValueValidation{MaxLength: int64Ptr(10)},
				},
			},
		}
		dt := SchemaToDeclType(s, "FreeKeyMap")
		require.True(t, dt.IsMap())
		assert.Equal(t, int64(10), dt.MaxElements)
		assert.Equal(t, int64(0), dt.KeyType.MaxElements, "JSON map keys are not limited to 253 bytes")
	})

	t.Run("negative schema bounds are rejected", func(t *testing.T) {
		sec := &v1alpha1.SchemaSection{
			OpenAPIV3Schema: &runtime.RawExtension{
				Raw: []byte(`{"type":"object","properties":{"tags":{"type":"array","maxItems":-1,"items":{"type":"string"}}}}`),
			},
		}
		errs := ValidateOpenAPIV3SchemaFields(sec, field.NewPath("spec", "parameters"))
		require.NotEmpty(t, errs)
		assert.Contains(t, errs.ToAggregate().Error(), "maxItems must be non-negative")
	})
}

func TestSchemaToDeclType_EscapedPropertiesAndSingletons(t *testing.T) {
	t.Run("escaped property names receive structural bounds", func(t *testing.T) {
		sec := &v1alpha1.SchemaSection{
			OpenAPIV3Schema: &runtime.RawExtension{
				Raw: []byte(`{
					"type": "object",
					"properties": {
						"namespace": {"type": "string", "maxLength": 10},
						"app-name": {"type": "string"},
						"my.list": {"type": "array", "items": {"type": "string"}},
						"my-obj": {
							"type": "object",
							"properties": {
								"tags": {"type": "array", "items": {"type": "string"}},
								"label": {"type": "string", "maxLength": 20}
							}
						}
					}
				}`),
			},
		}
		st, _, _, errs := ExtractAndValidateSchemas(sec, nil, field.NewPath("spec"), limits.DefaultSchemaDefaults())
		require.Empty(t, errs)
		dt := SchemaToDeclType(st, "Parameters")

		assert.Equal(t, int64(10), dt.Fields["__namespace__"].Type.MaxElements)
		assert.Equal(t, int64(0), dt.Fields["app__dash__name"].Type.MaxElements)
		assert.Equal(t, int64(0), dt.Fields["my__dot__list"].Type.MaxElements)
		assert.Equal(t, int64(0), dt.Fields["my__dash__obj"].Type.Fields["tags"].Type.MaxElements)
		assert.Equal(t, int64(20), dt.Fields["my__dash__obj"].Type.Fields["label"].Type.MaxElements)
	})

	t.Run("shared apiservercel singletons are never mutated", func(t *testing.T) {
		origList := apiservercel.ListType.MaxElements
		origMap := apiservercel.MapType.MaxElements
		origDate := apiservercel.DateType.MaxElements
		origQty := apiservercel.QuantityDeclType.MaxElements

		PropagateStructuralBounds(&apiextschema.Structural{
			Generic:         apiextschema.Generic{Type: schemaTypeArray},
			ValueValidation: &apiextschema.ValueValidation{MaxItems: int64Ptr(7)},
		}, apiservercel.ListType)
		PropagateStructuralBounds(&apiextschema.Structural{
			Generic:         apiextschema.Generic{Type: schemaTypeObject},
			ValueValidation: &apiextschema.ValueValidation{MaxProperties: int64Ptr(9)},
		}, apiservercel.MapType)
		PropagateStructuralBounds(&apiextschema.Structural{
			Generic:         apiextschema.Generic{Type: schemaTypeString},
			ValueValidation: &apiextschema.ValueValidation{MaxLength: int64Ptr(5)},
		}, apiservercel.DateType)
		PropagateStructuralBounds(&apiextschema.Structural{
			Generic:         apiextschema.Generic{Type: schemaTypeString},
			ValueValidation: &apiextschema.ValueValidation{MaxLength: int64Ptr(5)},
		}, apiservercel.QuantityDeclType)

		assert.Equal(t, origList, apiservercel.ListType.MaxElements)
		assert.Equal(t, origMap, apiservercel.MapType.MaxElements)
		assert.Equal(t, origDate, apiservercel.DateType.MaxElements)
		assert.Equal(t, origQty, apiservercel.QuantityDeclType.MaxElements)
	})

	t.Run("negative bounds clamp to zero in SchemaToDeclType", func(t *testing.T) {
		s := &apiextschema.Structural{
			Generic: apiextschema.Generic{Type: schemaTypeObject},
			Properties: map[string]apiextschema.Structural{
				"tags": {
					Generic:         apiextschema.Generic{Type: schemaTypeArray},
					ValueValidation: &apiextschema.ValueValidation{MaxItems: int64Ptr(-5)},
					Items: &apiextschema.Structural{
						Generic:         apiextschema.Generic{Type: schemaTypeString},
						ValueValidation: &apiextschema.ValueValidation{MaxLength: int64Ptr(-10)},
					},
				},
			},
		}
		dt := SchemaToDeclType(s, "Parameters")
		assert.Equal(t, int64(0), dt.Fields["tags"].Type.MaxElements)
		assert.Equal(t, int64(0), dt.Fields["tags"].Type.ElemType.MaxElements)
	})

	t.Run("explicit zero bounds encode to ExplicitZeroBound while omitted and negative stay unbounded", func(t *testing.T) {
		sec := &v1alpha1.SchemaSection{
			OpenAPIV3Schema: &runtime.RawExtension{
				Raw: []byte(`{
					"type": "object",
					"properties": {
						"emptyArr": {"type": "array", "maxItems": 0, "items": {"type": "string", "maxLength": 0}},
						"emptyMap": {"type": "object", "maxProperties": 0, "additionalProperties": {"type": "string", "maxLength": 0}},
						"emptyUnion": {"type": "array", "oneOf": [{"maxItems": 0}, {"maxItems": 0}], "items": {"type": "string", "maxLength": 5}},
						"zeroOrTen": {"type": "array", "oneOf": [{"maxItems": 0}, {"maxItems": 10}], "items": {"type": "string", "maxLength": 5}},
						"zeroAllOfTen": {"type": "array", "allOf": [{"maxItems": 0}, {"maxItems": 10}], "items": {"type": "string", "maxLength": 5}},
						"unboundedArr": {"type": "array", "items": {"type": "string"}}
					}
				}`),
			},
		}
		st, _, _, errs := ExtractAndValidateSchemas(sec, nil, field.NewPath("spec"), limits.DefaultSchemaDefaults())
		require.Empty(t, errs)
		dt := SchemaToDeclType(st, "Parameters")

		assert.Equal(t, limits.ExplicitZeroBound, dt.Fields["emptyArr"].Type.MaxElements)
		assert.Equal(t, limits.ExplicitZeroBound, dt.Fields["emptyArr"].Type.ElemType.MaxElements)
		assert.Equal(t, limits.ExplicitZeroBound, dt.Fields["emptyMap"].Type.MaxElements)
		assert.Equal(t, limits.ExplicitZeroBound, dt.Fields["emptyMap"].Type.ElemType.MaxElements)
		assert.Equal(t, limits.ExplicitZeroBound, dt.Fields["emptyUnion"].Type.MaxElements)
		assert.Equal(t, int64(10), dt.Fields["zeroOrTen"].Type.MaxElements)
		assert.Equal(t, limits.ExplicitZeroBound, dt.Fields["zeroAllOfTen"].Type.MaxElements)
		assert.Equal(t, int64(0), dt.Fields["unboundedArr"].Type.MaxElements)
		assert.Equal(t, int64(0), dt.Fields["unboundedArr"].Type.ElemType.MaxElements)
	})
}

func TestSchemaToDeclType_CompositionSoundnessAndTypeSafety(t *testing.T) {
	mustExtract := func(t *testing.T, raw string) *apiextschema.Structural {
		t.Helper()
		sec := &v1alpha1.SchemaSection{OpenAPIV3Schema: &runtime.RawExtension{Raw: []byte(raw)}}
		st, _, _, errs := ExtractAndValidateSchemas(sec, nil, field.NewPath("spec"), limits.DefaultSchemaDefaults())
		require.Empty(t, errs)
		return st
	}

	t.Run("map with oneOf properties preserves IsMap and compiles map indexing", func(t *testing.T) {
		st := mustExtract(t, `{
			"type": "object",
			"additionalProperties": {
				"type": "object",
				"properties": {"port": {"type": "integer"}}
			},
			"oneOf": [
				{"properties": {"primary": {"type": "object", "properties": {"port": {"type": "integer"}}}}},
				{"properties": {"fallback": {"type": "object", "properties": {"port": {"type": "integer"}}}}}
			]
		}`)
		dt := SchemaToDeclType(st, "Parameters")
		assert.True(t, dt.IsMap(), "map with oneOf properties must keep IsMap()==true")
		assert.Empty(t, dt.Fields)

		baseEnv, err := BaseCELEnv(0)
		require.NoError(t, err)
		env, _, _, err := BuildCELEnv(EnvSpec{
			BaseEnv: baseEnv,
			Schemas: []NamedSchema{{Name: "parameters", Schema: st, TypeName: "Parameters"}},
		})
		require.NoError(t, err)
		_, issues := env.Compile(`parameters["svc"].port > 0`)
		assert.NoError(t, issues.Err())
	})

	t.Run("untyped oneOf object branches qualify nested type names without collisions", func(t *testing.T) {
		pSt := mustExtract(t, `{
			"oneOf": [
				{"type": "object", "properties": {
					"cfg": {"type": "object", "properties": {"paramOnly": {"type": "integer"}}},
					"string": {"type": "object", "properties": {"bogus": {"type": "integer"}}},
					"AppliedEntry": {"type": "object", "properties": {"host": {"type": "string"}}}
				}},
				{"type": "object", "properties": {"other": {"type": "string"}}}
			]
		}`)
		eSt := mustExtract(t, `{
			"oneOf": [
				{"type": "object", "properties": {
					"cfg": {"type": "object", "properties": {"envOnly": {"type": "string"}}},
					"Parameters": {"type": "object", "properties": {"spoofed": {"type": "string"}}}
				}},
				{"type": "object", "properties": {"extra": {"type": "integer"}}}
			]
		}`)
		baseEnv, err := BaseCELEnv(0)
		require.NoError(t, err)
		env, prov, _, err := BuildCELEnv(EnvSpec{
			BaseEnv: baseEnv,
			Schemas: []NamedSchema{
				{Name: "parameters", Schema: pSt, TypeName: "Parameters"},
				{Name: "environmentConfigs", Schema: eSt, TypeName: "EnvironmentConfigs"},
			},
		})
		require.NoError(t, err)

		_, dynRegistered := prov.FindDeclType("dyn")
		assert.False(t, dynRegistered, "dyn must not be registered as an object in DeclTypeProvider")

		strDT, ok := prov.FindDeclType("string")
		require.True(t, ok)
		assert.False(t, strDT.IsObject(), "builtin scalar string must not be shadowed")

		_, iss1 := env.Compile("parameters.cfg.paramOnly")
		assert.NoError(t, iss1.Err())
		_, iss2 := env.Compile("environmentConfigs.cfg.envOnly")
		assert.NoError(t, iss2.Err())
		_, issSpoof := env.Compile("parameters.spoofed")
		assert.Error(t, issSpoof.Err(), "environmentConfigs nested Parameters must not hijack root Parameters")
	})

	t.Run("oneOf untyped properties branch stays unbounded", func(t *testing.T) {
		st := mustExtract(t, `{
			"type": "object",
			"oneOf": [
				{"properties": {"a": {"type": "string"}}, "maxProperties": 5},
				{"properties": {"b": {"type": "string"}}}
			]
		}`)
		assert.Equal(t, int64(0), SchemaToDeclType(st, "Parameters").MaxElements)

		untyped := mustExtract(t, `{
			"oneOf": [
				{"type": "array", "maxItems": 5, "items": {"type": "string"}},
				{"properties": {"a": {"type": "string"}}}
			]
		}`)
		assert.Equal(t, int64(0), SchemaToDeclType(untyped, "Parameters").MaxElements)
	})

	t.Run("oneOf enum branch accounts for enum string length", func(t *testing.T) {
		longStr := strings.Repeat("a", 500)
		st := mustExtract(t, `{
			"type": "object",
			"properties": {
				"s": {"type": "string", "oneOf": [{"maxLength": 5}, {"enum": ["`+longStr+`"]}]}
			}
		}`)
		assert.Equal(t, int64(500), SchemaToDeclType(st, "Parameters").Fields["s"].Type.MaxElements)
	})

	t.Run("allOf untyped properties plus maxLength stays unbounded", func(t *testing.T) {
		st := mustExtract(t, `{
			"type": "object",
			"properties": {
				"val": {"allOf": [{"properties": {"a": {"type": "string"}}}, {"maxLength": 5}]}
			}
		}`)
		assert.Equal(t, int64(0), SchemaToDeclType(st, "Parameters").Fields["val"].Type.MaxElements)
	})

	t.Run("oneOf union does not leak enum, format, allOf, scalar types, or disjoint property bounds", func(t *testing.T) {
		st := mustExtract(t, `{
			"type": "object",
			"oneOf": [
				{"properties": {
					"mode": {"type": "string", "enum": ["a"]},
					"when": {"type": "string", "format": "date"},
					"x": {"type": "string", "allOf": [{"maxLength": 5}]},
					"v": {"type": "integer"},
					"m": {"type": "object", "additionalProperties": {"type": "integer"}},
					"onlyA": {"type": "string", "maxLength": 5}
				}},
				{"properties": {
					"mode": {"type": "string"},
					"when": {"type": "string"},
					"x": {"type": "string"},
					"v": {"type": "array", "items": {"type": "string"}},
					"m": {"type": "object", "additionalProperties": true},
					"onlyB": {"type": "string"}
				}}
			]
		}`)
		dt := SchemaToDeclType(st, "Parameters")
		assert.Equal(t, int64(0), dt.Fields["mode"].Type.MaxElements)
		assert.Equal(t, int64(0), dt.Fields["when"].Type.MaxElements)
		assert.NotEqual(t, "timestamp", dt.Fields["when"].Type.TypeName())
		assert.Equal(t, int64(0), dt.Fields["x"].Type.MaxElements)
		assert.Equal(t, "dyn", dt.Fields["v"].Type.TypeName())
		assert.Equal(t, "dyn", dt.Fields["m"].Type.ElemType.TypeName())
		assert.Equal(t, int64(0), dt.Fields["onlyA"].Type.MaxElements)
	})

	t.Run("author bounds preserved across parent+oneOf, int-or-string+oneOf, hybrid object, bare array, nested compositions", func(t *testing.T) {
		parentOneOf := mustExtract(t, `{
			"type": "object",
			"properties": {"tags": {"type": "array", "maxItems": 20, "items": {"type": "string", "maxLength": 50}}},
			"oneOf": [{"properties": {"tags": {"minItems": 1}}}, {"properties": {"other": {"type": "string"}}}]
		}`)
		assert.Equal(t, int64(20), SchemaToDeclType(parentOneOf, "Parameters").Fields["tags"].Type.MaxElements)

		intOrStr := mustExtract(t, `{
			"type": "object",
			"properties": {
				"port": {"x-kubernetes-int-or-string": true, "maxLength": 32, "oneOf": [{"type": "integer"}, {"type": "string"}]}
			}
		}`)
		assert.Equal(t, int64(32), SchemaToDeclType(intOrStr, "Parameters").Fields["port"].Type.MaxElements)

		hybrid := mustExtract(t, `{
			"type": "object",
			"properties": {"tags": {"type": "array", "maxItems": 10, "items": {"type": "string", "maxLength": 32}}},
			"additionalProperties": true
		}`)
		hdt := SchemaToDeclType(hybrid, "Parameters")
		require.Contains(t, hdt.Fields, "tags")
		assert.Equal(t, int64(10), hdt.Fields["tags"].Type.MaxElements)

		bareArr := mustExtract(t, `{"type": "object", "properties": {"arr": {"type": "array", "maxItems": 10}}}`)
		adt := SchemaToDeclType(bareArr, "Parameters")
		require.Contains(t, adt.Fields, "arr")
		assert.True(t, adt.Fields["arr"].Type.IsList())
		assert.Equal(t, int64(10), adt.Fields["arr"].Type.MaxElements)

		nestedComp := mustExtract(t, `{
			"type": "object",
			"allOf": [{"oneOf": [{"properties": {"a": {"type": "string"}}}, {"properties": {"b": {"type": "integer"}}}]}]
		}`)
		ndt := SchemaToDeclType(nestedComp, "Parameters")
		assert.Contains(t, ndt.Fields, "a")
		assert.Contains(t, ndt.Fields, "b")

		allOfArr := mustExtract(t, `{"type": "array", "allOf": [{"items": {"type": "string", "maxLength": 10}, "maxItems": 5}]}`)
		listDT := SchemaToDeclType(allOfArr, "ItemsList")
		assert.True(t, listDT.IsList())
		assert.Equal(t, int64(5), listDT.MaxElements)
		assert.Equal(t, int64(10), listDT.ElemType.MaxElements)
	})
}

func TestBuildCELEnv_RejectsDuplicateVariables(t *testing.T) {
	baseEnv, err := BaseCELEnv(0)
	require.NoError(t, err)
	s := &apiextschema.Structural{Generic: apiextschema.Generic{Type: schemaTypeObject}}
	_, _, _, err = BuildCELEnv(EnvSpec{
		BaseEnv: baseEnv,
		Schemas: []NamedSchema{
			{Name: "dup", Schema: s, TypeName: "Dup1"},
			{Name: "dup", Schema: s, TypeName: "Dup2"},
		},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "duplicate CEL variable")
}
