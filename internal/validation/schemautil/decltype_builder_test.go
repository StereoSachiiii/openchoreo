// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package schemautil

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiextschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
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

	union := mergeStructural(branchA, branchB, maxInt64Ptr)
	require.NotNil(t, union.ValueValidation)
	assert.Nil(t, union.ValueValidation.MaxItems, "union with an unbounded branch must not keep branch A's maxItems")

	// Under allOf (minDeclaredBound), branch A's bound still constrains the intersection.
	inter := mergeStructural(branchA, branchB, minDeclaredBound)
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
	union := mergeStructural(mapA, mapB, maxInt64Ptr)
	require.NotNil(t, union.AdditionalProperties)
	require.NotNil(t, union.AdditionalProperties.Structural)
	require.NotNil(t, union.AdditionalProperties.Structural.ValueValidation.MaxLength)
	assert.Equal(t, int64(80), *union.AdditionalProperties.Structural.ValueValidation.MaxLength)

	// allOf takes the min across branches (20).
	inter := mergeStructural(mapA, mapB, minDeclaredBound)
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
