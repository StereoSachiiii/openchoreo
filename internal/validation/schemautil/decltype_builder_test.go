// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package schemautil

import (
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
