// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package schema_test

import (
	"math"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openriti-platform/openriti/internal/limits"
	"github.com/openriti-platform/openriti/internal/schema"
)

func TestLayer2Regressions_StripVendorExtensionsPreservesXPropertiesAndDefaults(t *testing.T) {
	t.Run("x-prefixed property name preserved across Raw, JSONSchema, Structural, and ApplyDefaults", func(t *testing.T) {
		raw := map[string]any{
			"type":         "object",
			"x-custom-ext": "should-be-stripped",
			"properties": map[string]any{
				"x-api-key": map[string]any{
					"type":         "string",
					"default":      "default-key",
					"x-openriti-ui": "secret",
				},
			},
			"required": []any{"x-api-key"},
		}
		eff, err := schema.NewBoundedSchema(raw, limits.DefaultSchemaDefaults())
		require.NoError(t, err)

		st, err := eff.Structural()
		require.NoError(t, err)
		require.Contains(t, st.Properties, "x-api-key")

		values := schema.ApplyDefaults(map[string]any{}, st)
		assert.NoError(t, eff.ValidatePayload(values))
	})

	t.Run("unknown fields and negative bounds inside x-prefixed property rejected by ValidateStrictFields", func(t *testing.T) {
		raw := map[string]any{
			"type": "object",
			"properties": map[string]any{
				"x-api-key": map[string]any{
					"types":     "typo-not-a-keyword",
					"maxLength": int64(-10),
				},
			},
		}
		eff, err := schema.NewBoundedSchema(raw, limits.DefaultSchemaDefaults())
		require.NoError(t, err)
		assert.Error(t, eff.ValidateStrictFields())
	})

	t.Run("x-prefixed keys inside default object preserved in Structural", func(t *testing.T) {
		raw := map[string]any{
			"type": "object",
			"properties": map[string]any{
				"headers": map[string]any{
					"type":                 "object",
					"additionalProperties": map[string]any{"type": "string"},
					"default": map[string]any{
						"x-custom-header": "secret",
						"accept":          "application/json",
					},
				},
			},
		}
		eff, err := schema.NewBoundedSchema(raw, limits.DefaultSchemaDefaults())
		require.NoError(t, err)

		st, err := eff.Structural()
		require.NoError(t, err)
		applied := schema.ApplyDefaults(map[string]any{}, st)
		headers, ok := applied["headers"].(map[string]any)
		require.True(t, ok)
		assert.Equal(t, "secret", headers["x-custom-header"])
	})
}

func TestLayer2Regressions_ValidatePayloadPreserveUnknownAndUTF8Runes(t *testing.T) {
	cfg := limits.SchemaDefaults{
		Enabled:       true,
		MaxItems:      3,
		MaxProperties: 3,
		MaxLength:     8,
	}

	t.Run("untyped preserve-unknown-fields enforces recursive bounds on arrays", func(t *testing.T) {
		raw := map[string]any{
			"type": "object",
			"properties": map[string]any{
				"anyVal": map[string]any{"x-kubernetes-preserve-unknown-fields": true},
			},
		}
		eff, err := schema.NewBoundedSchema(raw, cfg)
		require.NoError(t, err)
		err = eff.ValidatePayload(map[string]any{
			"anyVal": []any{map[string]any{"k1": "1", "k2": "2", "k3": "3", "k4": "4"}},
		})
		assert.Error(t, err)
	})

	t.Run("preserve-unknown-fields inside allOf/oneOf/anyOf enforces recursive bounds", func(t *testing.T) {
		for _, kw := range []string{"allOf", "oneOf", "anyOf"} {
			t.Run(kw, func(t *testing.T) {
				raw := map[string]any{
					"type": "object",
					"properties": map[string]any{
						"cfg": map[string]any{
							kw: []any{map[string]any{"type": "object", "x-kubernetes-preserve-unknown-fields": true}},
						},
					},
				}
				eff, err := schema.NewBoundedSchema(raw, cfg)
				require.NoError(t, err)
				err = eff.ValidatePayload(map[string]any{
					"cfg": map[string]any{"nested": map[string]any{"k1": "1", "k2": "2", "k3": "3", "k4": "4"}},
				})
				assert.Error(t, err)
			})
		}
	})

	t.Run("preserve-unknown-fields with empty additionalProperties and tuple items enforces recursive bounds", func(t *testing.T) {
		raw := map[string]any{
			"type": "object",
			"properties": map[string]any{
				"cfg": map[string]any{
					"type":                                 "object",
					"x-kubernetes-preserve-unknown-fields": true,
					"additionalProperties":                 map[string]any{},
				},
				"tup": map[string]any{
					"type":  "array",
					"items": []any{map[string]any{"type": "object", "x-kubernetes-preserve-unknown-fields": true}},
				},
			},
		}
		eff, err := schema.NewBoundedSchema(raw, cfg)
		require.NoError(t, err)
		assert.Error(t, eff.ValidatePayload(map[string]any{
			"cfg": map[string]any{"level1": map[string]any{"level2": map[string]any{"k1": "1", "k2": "2", "k3": "3", "k4": "4"}}},
		}))
		assert.Error(t, eff.ValidatePayload(map[string]any{
			"tup": []any{map[string]any{"nested": map[string]any{"k1": "1", "k2": "2", "k3": "3", "k4": "4"}}},
		}))
	})

	t.Run("preserve-unknown string length uses UTF-8 rune count matching OpenAPI maxLength", func(t *testing.T) {
		raw := map[string]any{
			"type": "object",
			"properties": map[string]any{
				"unknownObj": map[string]any{"type": "object", "x-kubernetes-preserve-unknown-fields": true},
			},
		}
		eff, err := schema.NewBoundedSchema(raw, cfg)
		require.NoError(t, err)
		// 5 Unicode runes (10 UTF-8 bytes) must pass MaxLength=8, while 9 runes must fail.
		assert.NoError(t, eff.ValidatePayload(map[string]any{"unknownObj": map[string]any{"s": "ééééé"}}))
		assert.Error(t, eff.ValidatePayload(map[string]any{"unknownObj": map[string]any{"s": "ééééééééé"}}))
	})
}

func TestLayer2Regressions_InjectDefaultBoundsEdgeCases(t *testing.T) {
	cfg := limits.SchemaDefaults{
		Enabled:       true,
		MaxItems:      500,
		MaxProperties: 500,
		MaxLength:     32768,
	}

	t.Run("allOf wrapping oneOf preserves explicit parent maxLength", func(t *testing.T) {
		raw := map[string]any{
			"type": "object",
			"properties": map[string]any{
				"bigStr": map[string]any{
					"type":      "string",
					"maxLength": int64(100000),
					"allOf": []any{map[string]any{
						"oneOf": []any{
							map[string]any{"minLength": int64(5)},
							map[string]any{"maxLength": int64(4)},
						},
					}},
				},
			},
		}
		eff, err := schema.NewBoundedSchema(raw, cfg)
		require.NoError(t, err)
		assert.NoError(t, eff.ValidatePayload(map[string]any{"bigStr": strings.Repeat("a", 50000)}))
	})

	t.Run("nested allOf injects defaults and respects nested minItems", func(t *testing.T) {
		raw := map[string]any{
			"type": "object",
			"properties": map[string]any{
				"nestedArr": map[string]any{
					"allOf": []any{map[string]any{"allOf": []any{
						map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					}}},
				},
				"bigArr": map[string]any{
					"type":  "array",
					"items": map[string]any{"type": "string"},
					"allOf": []any{map[string]any{"allOf": []any{
						map[string]any{"minItems": int64(600)},
					}}},
				},
			},
		}
		eff, err := schema.NewBoundedSchema(raw, cfg)
		require.NoError(t, err)
		arr600 := make([]any, 600)
		for i := range arr600 {
			arr600[i] = "x"
		}
		assert.Error(t, eff.ValidatePayload(map[string]any{"nestedArr": arr600}))
		assert.NoError(t, eff.ValidatePayload(map[string]any{"bigArr": arr600}))
	})

	t.Run("explicit branch maxLength in oneOf/anyOf and allOf enum are not narrowed", func(t *testing.T) {
		smallCfg := limits.SchemaDefaults{Enabled: true, MaxItems: 5, MaxProperties: 5, MaxLength: 8}
		raw := map[string]any{
			"type": "object",
			"properties": map[string]any{
				"val": map[string]any{
					"x-kubernetes-int-or-string": true,
					"anyOf": []any{
						map[string]any{"type": "integer"},
						map[string]any{"type": "string", "maxLength": int64(100000)},
					},
				},
				"s": map[string]any{
					"type": "string",
					"oneOf": []any{
						map[string]any{"enum": []any{"auto"}},
						map[string]any{"minLength": int64(10), "maxLength": int64(100000)},
					},
				},
				"mode": map[string]any{
					"type":  "string",
					"allOf": []any{map[string]any{"enum": []any{"very-long-enum-value"}}},
				},
			},
		}
		eff, err := schema.NewBoundedSchema(raw, smallCfg)
		require.NoError(t, err)
		assert.NoError(t, eff.ValidatePayload(map[string]any{
			"val":  strings.Repeat("x", 50000),
			"s":    strings.Repeat("x", 50000),
			"mode": "very-long-enum-value",
		}))
	})

	t.Run("variadic tuple items allow more than len(items) while closed tuple clamps", func(t *testing.T) {
		raw := map[string]any{
			"type": "object",
			"properties": map[string]any{
				"args": map[string]any{
					"type":            "array",
					"items":           []any{map[string]any{"type": "string"}, map[string]any{"type": "integer"}},
					"additionalItems": map[string]any{"type": "boolean"},
				},
			},
		}
		eff, err := schema.NewBoundedSchema(raw, cfg)
		require.NoError(t, err)
		assert.NoError(t, eff.ValidatePayload(map[string]any{"args": []any{"cmd", 42, true, false}}))
	})

	t.Run("freeform object with composition, implicit preserve-unknown, implicit untyped, patternProperties, and MaxInt64 saturation", func(t *testing.T) {
		overflowCfg := limits.SchemaDefaults{Enabled: true, MaxItems: 500, MaxProperties: math.MaxInt64, MaxLength: 32768}
		effOver, err := schema.NewBoundedSchema(map[string]any{
			"type": "object",
			"properties": map[string]any{
				"hybrid": map[string]any{
					"type":                 "object",
					"properties":           map[string]any{"fixed": map[string]any{"type": "string"}},
					"additionalProperties": map[string]any{"type": "string"},
				},
			},
		}, overflowCfg)
		require.NoError(t, err)
		assert.NoError(t, effOver.ValidateNonNegativeBounds())

		raw := map[string]any{
			"type": "object",
			"properties": map[string]any{
				"cfg": map[string]any{
					"type":  "object",
					"anyOf": []any{map[string]any{"required": []any{"a"}}},
				},
				"implicitArr": map[string]any{"items": map[string]any{"type": "string"}},
				"env": map[string]any{
					"type":              "object",
					"properties":        map[string]any{"fixed": map[string]any{"type": "string"}},
					"patternProperties": map[string]any{"^APP_": map[string]any{"type": "string"}},
				},
			},
		}
		eff, err := schema.NewBoundedSchema(raw, cfg)
		require.NoError(t, err)
		assert.Error(t, eff.ValidatePayload(map[string]any{"implicitArr": strings.Repeat("x", 100000)}))
		assert.Error(t, eff.ValidatePayload(map[string]any{"env": map[string]any{"APP_HUGE": strings.Repeat("x", 100000)}}))
	})
}
