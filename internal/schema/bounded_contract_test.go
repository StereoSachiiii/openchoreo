// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package schema_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiextschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"

	"github.com/openriti-platform/openriti/internal/limits"
	"github.com/openriti-platform/openriti/internal/schema"
)

func TestEffective_ParityContract(t *testing.T) {
	rawComplexSchema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"unboundedArray": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "string",
				},
			},
			"unboundedMap": map[string]any{
				"type": "object",
				"additionalProperties": map[string]any{
					"type": "string",
				},
			},
			"hybridObject": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"fixed": map[string]any{"type": "string"},
				},
				"additionalProperties": map[string]any{
					"type": "string",
				},
			},
			"unboundedString": map[string]any{
				"type": "string",
			},
			"enumString": map[string]any{
				"type": "string",
				"enum": []any{"ready", "pending", "failed"},
			},
			"explicitArray": map[string]any{
				"type":     "array",
				"maxItems": int64(10),
				"items":    map[string]any{"type": "string", "maxLength": int64(50)},
			},
			"untypedNode": map[string]any{},
		},
	}

	t.Run("when Enabled is false, zero bounds injected and applied is empty", func(t *testing.T) {
		cfg := limits.SchemaDefaults{Enabled: false}
		eff, err := schema.NewBoundedSchema(rawComplexSchema, cfg)
		require.NoError(t, err)

		assert.Empty(t, eff.Applied())

		st, err := eff.Structural()
		require.NoError(t, err)
		assert.Nil(t, st.Properties["unboundedArray"].ValueValidation.MaxItems)
		assert.Nil(t, st.Properties["unboundedString"].ValueValidation.MaxLength)

		js, err := eff.JSONSchema()
		require.NoError(t, err)
		assert.Nil(t, js.Properties["unboundedArray"].MaxItems)
		assert.Nil(t, js.Properties["unboundedString"].MaxLength)
	})

	t.Run("when Enabled is true, bounds injected across all representations with exact parity", func(t *testing.T) {
		cfg := limits.SchemaDefaults{
			Enabled:       true,
			MaxItems:      100,
			MaxProperties: 50,
			MaxLength:     1024,
		}
		eff, err := schema.NewBoundedSchema(rawComplexSchema, cfg)
		require.NoError(t, err)

		applied := eff.Applied()
		assert.NotEmpty(t, applied)

		st, err := eff.Structural()
		require.NoError(t, err)

		js, err := eff.JSONSchema()
		require.NoError(t, err)

		raw := eff.Raw()
		require.NotNil(t, raw)

		// 1. Array bounds parity
		assert.Equal(t, int64(100), *st.Properties["unboundedArray"].ValueValidation.MaxItems)
		assert.Equal(t, int64(100), *js.Properties["unboundedArray"].MaxItems)

		// 2. String bounds parity
		assert.Equal(t, int64(1024), *st.Properties["unboundedString"].ValueValidation.MaxLength)
		assert.Equal(t, int64(1024), *js.Properties["unboundedString"].MaxLength)

		// 3. Enum string skipped (not overwritten)
		assert.Nil(t, st.Properties["enumString"].ValueValidation.MaxLength)
		assert.Nil(t, js.Properties["enumString"].MaxLength)

		// 4. Explicit bounds skipped (not overwritten)
		assert.Equal(t, int64(10), *st.Properties["explicitArray"].ValueValidation.MaxItems)
		assert.Equal(t, int64(10), *js.Properties["explicitArray"].MaxItems)
		assert.Equal(t, int64(50), *st.Properties["explicitArray"].Items.ValueValidation.MaxLength)

		// 5. Hybrid object maxProperties = bounds + numProps (50 + 1 = 51)
		assert.Equal(t, int64(51), *st.Properties["hybridObject"].ValueValidation.MaxProperties)
		assert.Equal(t, int64(51), *js.Properties["hybridObject"].MaxProperties)

		// 6. Runtime validation enforces injected bounds
		validPayload := map[string]any{
			"unboundedString": "hello world",
		}
		assert.NoError(t, schema.ValidateWithJSONSchema(validPayload, js))

		invalidPayload := map[string]any{
			"unboundedString": strings.Repeat("a", 1025),
		}
		assert.Error(t, schema.ValidateWithJSONSchema(invalidPayload, js))
	})
}

func TestInjectDefaultBounds_AllOfFormatsAndIntMinBounds(t *testing.T) {
	cfg := limits.SchemaDefaults{
		Enabled:       true,
		MaxItems:      100,
		MaxProperties: 50,
		MaxLength:     1024,
	}

	raw := map[string]any{
		"type": "object",
		"properties": map[string]any{
			// Untyped parent with allOf array branch and minItems > default.
			"allOfArray": map[string]any{
				"allOf": []any{
					map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					map[string]any{"minItems": 150},
				},
			},
			// Untyped parent with allOf string branch already bounded by a sibling.
			"allOfBoundedStr": map[string]any{
				"allOf": []any{
					map[string]any{"type": "string"},
					map[string]any{"maxLength": int64(64)},
				},
			},
			// Fixed-length string formats must not receive spurious maxLength defaults.
			"createdAt": map[string]any{"type": "string", "format": "date-time"},
			"birthDate": map[string]any{"type": "string", "format": "date"},
			"ttl":       map[string]any{"type": "string", "format": "duration"},
			// Plain Go int minLength > default must clamp maxLength.
			"largeText": map[string]any{"type": "string", "minLength": 2048},
		},
	}

	eff, err := schema.NewBoundedSchema(raw, cfg)
	require.NoError(t, err)
	out := eff.Raw()
	props := out["properties"].(map[string]any)

	// allOfArray gets clamped maxItems=150 on the owning node (not nil).
	assert.Equal(t, int64(150), props["allOfArray"].(map[string]any)["maxItems"])
	// allOfBoundedStr already has sibling maxLength=64, so parent stays untouched.
	assert.Nil(t, props["allOfBoundedStr"].(map[string]any)["maxLength"])
	// Fixed-length formats receive no maxLength.
	assert.Nil(t, props["createdAt"].(map[string]any)["maxLength"])
	assert.Nil(t, props["birthDate"].(map[string]any)["maxLength"])
	assert.Nil(t, props["ttl"].(map[string]any)["maxLength"])
	// Plain int minLength=2048 clamps maxLength to 2048.
	assert.Equal(t, int64(2048), props["largeText"].(map[string]any)["maxLength"])

	// WarningMessage formats comma-separated values cleanly.
	b := schema.AppliedDefaultBound{Path: "properties.largeText", Keyword: "maxLength", Value: 2048}
	assert.Equal(t, "spec.parameters.openAPIV3Schema.properties.largeText (maxLength=2,048)", b.WarningMessage("spec.parameters"))
}

func TestInjectDefaultBounds_UnionPreservesParentBoundsAndIntOrString(t *testing.T) {
	cfg := limits.SchemaDefaults{
		Enabled:       true,
		MaxItems:      500,
		MaxProperties: 500,
		MaxLength:     32768,
	}

	raw := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"bigStr": map[string]any{
				"type":      "string",
				"maxLength": int64(100000),
				"oneOf": []any{
					map[string]any{"minLength": int64(5)},
					map[string]any{"maxLength": int64(4)},
				},
			},
			"nestedUnionStr": map[string]any{
				"type":      "string",
				"maxLength": int64(100000),
				"oneOf": []any{
					map[string]any{
						"anyOf": []any{
							map[string]any{"minLength": int64(5)},
							map[string]any{"maxLength": int64(4)},
						},
					},
				},
			},
			"bigArr": map[string]any{
				"type":     "array",
				"maxItems": int64(1000),
				"items":    map[string]any{"type": "integer"},
				"oneOf": []any{
					map[string]any{"minItems": int64(5)},
					map[string]any{"maxItems": int64(4)},
				},
			},
			"bigObj": map[string]any{
				"type":          "object",
				"maxProperties": int64(800),
				"anyOf": []any{
					map[string]any{"required": []any{"a"}},
					map[string]any{"required": []any{"b"}},
				},
			},
			"port": map[string]any{
				"x-kubernetes-int-or-string": true,
				"anyOf": []any{
					map[string]any{"type": "integer"},
					map[string]any{"type": "string"},
				},
			},
		},
	}

	eff, err := schema.NewBoundedSchema(raw, cfg)
	require.NoError(t, err)

	// Validating values within the author's larger bounds must succeed.
	js, err := eff.JSONSchema()
	require.NoError(t, err)

	bigArr := make([]any, 600)
	for i := range bigArr {
		bigArr[i] = i
	}
	bigObj := map[string]any{"a": 1}
	for i := range 599 {
		bigObj[strings.Repeat("k", 1)+string(rune('a'+i%26))+string(rune('a'+(i/26)%26))+string(rune('0'+(i/676)))] = i
	}
	payload := map[string]any{
		"bigStr":         strings.Repeat("x", 50000),
		"nestedUnionStr": strings.Repeat("y", 50000),
		"bigArr":         bigArr,
		"bigObj":         bigObj,
		"port":           "http",
	}
	require.NoError(t, schema.ValidateWithJSONSchema(payload, js), "author parent bounds must not be narrowed by union branches")

	// Predicate-only union branches under typed parents must not receive spurious defaults.
	for _, a := range eff.Applied() {
		assert.NotContains(t, a.Path, "oneOf", "predicate-only oneOf branch should not receive defaults: %+v", a)
		assert.NotContains(t, a.Path, "anyOf", "predicate-only/int-or-string anyOf branch should not receive defaults: %+v", a)
	}

	// Canonical x-kubernetes-int-or-string anyOf must remain structural-valid.
	structural, err := eff.Structural()
	require.NoError(t, err)
	portStructural := structural.Properties["port"]
	assert.Empty(t, apiextschema.ValidateStructural(field.NewPath("port"), &portStructural))
}

func TestInjectDefaultBounds_UntypedEnumSkipped(t *testing.T) {
	cfg := limits.DefaultSchemaDefaults()
	cfg.Enabled = true

	raw := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"mode": map[string]any{
				"enum": []any{"fast", "safe"},
			},
		},
	}

	eff, err := schema.NewBoundedSchema(raw, cfg)
	require.NoError(t, err)
	assert.Empty(t, eff.Applied(), "untyped enum schema must not receive default bounds or warnings")

	out := eff.Raw()
	mode := out["properties"].(map[string]any)["mode"].(map[string]any)
	assert.NotContains(t, mode, "maxItems")
	assert.NotContains(t, mode, "maxProperties")
	assert.NotContains(t, mode, "maxLength")
}

func TestBoundedSchema_ValidatePayload_PreserveUnknownRecursiveBounds(t *testing.T) {
	cfg := limits.SchemaDefaults{
		Enabled:       true,
		MaxItems:      3,
		MaxProperties: 3,
		MaxLength:     8,
	}

	raw := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"gatewayValues": map[string]any{
				"type":                                 "object",
				"x-kubernetes-preserve-unknown-fields": true,
			},
			"explicitBigList": map[string]any{
				"type":     "array",
				"maxItems": 10,
				"items":    map[string]any{"type": "string", "maxLength": 20},
			},
		},
	}

	eff, err := schema.NewBoundedSchema(raw, cfg)
	require.NoError(t, err)

	t.Run("admits nested unknown subtree within bounds", func(t *testing.T) {
		payload := map[string]any{
			"gatewayValues": map[string]any{
				"gateway": map[string]any{
					"server": map[string]any{"a": "ok", "b": "fine"},
					"list":   []any{"x", "y"},
				},
			},
		}
		assert.NoError(t, eff.ValidatePayload(payload))
	})

	t.Run("rejects nested map exceeding MaxProperties under preserve-unknown-fields", func(t *testing.T) {
		payload := map[string]any{
			"gatewayValues": map[string]any{
				"gateway": map[string]any{
					"server": map[string]any{"k1": "1", "k2": "2", "k3": "3", "k4": "4"},
				},
			},
		}
		err := eff.ValidatePayload(payload)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "exceeding limit 3")
	})

	t.Run("rejects nested array exceeding MaxItems under preserve-unknown-fields", func(t *testing.T) {
		payload := map[string]any{
			"gatewayValues": map[string]any{
				"items": []any{"a", "b", "c", "d"},
			},
		}
		err := eff.ValidatePayload(payload)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "exceeding limit 3")
	})

	t.Run("rejects nested string exceeding MaxLength under preserve-unknown-fields", func(t *testing.T) {
		payload := map[string]any{
			"gatewayValues": map[string]any{
				"note": "123456789",
			},
		}
		err := eff.ValidatePayload(payload)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "exceeding limit 8")
	})

	t.Run("does not narrow author-declared explicit bounds", func(t *testing.T) {
		payload := map[string]any{
			"explicitBigList": []any{"1", "2", "3", "4", "5", "longer-than-8"},
		}
		assert.NoError(t, eff.ValidatePayload(payload))
	})

	t.Run("skips recursive defaults when disabled", func(t *testing.T) {
		disabledCfg := cfg
		disabledCfg.Enabled = false
		disabledEff, err := schema.NewBoundedSchema(raw, disabledCfg)
		require.NoError(t, err)

		payload := map[string]any{
			"gatewayValues": map[string]any{
				"nested": map[string]any{"k1": "1", "k2": "2", "k3": "3", "k4": "4"},
			},
		}
		assert.NoError(t, disabledEff.ValidatePayload(payload))
	})
}
