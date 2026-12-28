// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package template

import (
	"fmt"
	"testing"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/ast"
	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/common/types/ref"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openriti-platform/openriti/internal/limits"
)

func TestOmitCELValue(t *testing.T) {
	t.Parallel()

	val := omitCEL

	// ConvertToNative returns omitSentinel
	native, err := val.ConvertToNative(nil)
	require.NoError(t, err)
	assert.Equal(t, omitSentinel, native)

	// ConvertToType returns self
	assert.Equal(t, val, val.ConvertToType(types.StringType))

	// Equal with same type returns True
	assert.Equal(t, types.True, val.Equal(omitCEL))

	// Equal with different type returns False
	assert.Equal(t, types.False, val.Equal(types.String("other")))

	// Type returns custom omit type
	assert.Equal(t, omitTypeVal, val.Type())

	// Value returns omitSentinel
	assert.Equal(t, omitSentinel, val.Value())
}

func TestMergeMapFunction_RefValMaps(t *testing.T) {
	t.Parallel()

	// Create map[ref.Val]ref.Val CEL maps
	base := types.NewDynamicMap(types.DefaultTypeAdapter, map[ref.Val]ref.Val{
		types.String("a"): types.Int(1),
		types.String("b"): types.Int(2),
	})

	override := types.NewDynamicMap(types.DefaultTypeAdapter, map[ref.Val]ref.Val{
		types.String("b"): types.Int(20),
		types.String("c"): types.Int(30),
	})

	result := mergeMapFunction(base, override)

	// Convert result to map for assertion
	resultNative := convertCELValue(result)
	resultMap, ok := resultNative.(map[string]any)
	require.True(t, ok, "expected map[string]any, got %T", resultNative)

	assert.Equal(t, int64(1), resultMap["a"])
	assert.Equal(t, int64(20), resultMap["b"])
	assert.Equal(t, int64(30), resultMap["c"])
}

func TestMergeMapFunction_MixedMapTypes(t *testing.T) {
	t.Parallel()

	// Base is a Go map (map[string]any), override is CEL map (map[ref.Val]ref.Val)
	baseNative := types.DefaultTypeAdapter.NativeToValue(map[string]any{
		"x": int64(10),
		"y": int64(20),
	})

	overrideRefVal := types.NewDynamicMap(types.DefaultTypeAdapter, map[ref.Val]ref.Val{
		types.String("y"): types.Int(200),
		types.String("z"): types.Int(300),
	})

	result := mergeMapFunction(baseNative, overrideRefVal)
	resultNative := convertCELValue(result)
	resultMap, ok := resultNative.(map[string]any)
	require.True(t, ok)

	assert.Equal(t, int64(10), resultMap["x"])
	assert.Equal(t, int64(200), resultMap["y"])
	assert.Equal(t, int64(300), resultMap["z"])
}

func TestGenerateK8sName_InputTypes(t *testing.T) {
	t.Parallel()

	t.Run("string input", func(t *testing.T) {
		t.Parallel()
		result := generateK8sName(types.String("hello-world"))
		assert.Contains(t, result.Value().(string), "hello-world")
	})

	t.Run("ref.Val list input", func(t *testing.T) {
		t.Parallel()
		// Construct a CEL list whose Value() returns []ref.Val
		refVals := []ref.Val{types.String("part1"), types.String("part2")}
		list := types.NewDynamicList(types.DefaultTypeAdapter, refVals)
		result := generateK8sName(list)
		val := result.Value().(string)
		assert.Contains(t, val, "part1")
		assert.Contains(t, val, "part2")
	})

	t.Run("any list input", func(t *testing.T) {
		t.Parallel()
		// Construct a CEL list whose Value() returns []any
		anyVals := []any{"seg1", "seg2"}
		list := types.NewDynamicList(types.DefaultTypeAdapter, anyVals)
		result := generateK8sName(list)
		val := result.Value().(string)
		assert.Contains(t, val, "seg1")
		assert.Contains(t, val, "seg2")
	})
}

func TestGenerateK8sDNSLabel_InputTypes(t *testing.T) {
	t.Parallel()

	t.Run("string input", func(t *testing.T) {
		t.Parallel()
		result := generateK8sDNSLabel(types.String("my-label"))
		val := result.Value().(string)
		assert.Contains(t, val, "my-label")
		assert.LessOrEqual(t, len(val), 63)
	})

	t.Run("ref.Val list input", func(t *testing.T) {
		t.Parallel()
		refVals := []ref.Val{types.String("label1"), types.String("label2")}
		list := types.NewDynamicList(types.DefaultTypeAdapter, refVals)
		result := generateK8sDNSLabel(list)
		val := result.Value().(string)
		assert.Contains(t, val, "label1")
		assert.LessOrEqual(t, len(val), 63)
	})

	t.Run("any list input", func(t *testing.T) {
		t.Parallel()
		anyVals := []any{"dns1", "dns2"}
		list := types.NewDynamicList(types.DefaultTypeAdapter, anyVals)
		result := generateK8sDNSLabel(list)
		val := result.Value().(string)
		assert.Contains(t, val, "dns1")
		assert.LessOrEqual(t, len(val), 63)
	})

	t.Run("long input truncated to 63 chars", func(t *testing.T) {
		t.Parallel()
		refVals := []ref.Val{
			types.String("very-long-endpoint-name"),
			types.String("very-long-component-name"),
			types.String("very-long-environment-name"),
		}
		list := types.NewDynamicList(types.DefaultTypeAdapter, refVals)
		result := generateK8sDNSLabel(list)
		val := result.Value().(string)
		assert.LessOrEqual(t, len(val), 63)
	})
}

// TestListsRangeCeiling verifies the lowered lists.range guard: a range within
// limits.DefaultCELListsRangeLimit still materializes, while a larger one is refused by cel-go
// before any allocation.
func TestListsRangeCeiling(t *testing.T) {
	t.Parallel()

	e := NewEngine()
	inputs := map[string]any{"spec": map[string]any{}}

	got, err := e.Render(t.Context(), "${lists.range(10)}", inputs)
	require.NoError(t, err)
	require.Len(t, got, 10)

	oversized := fmt.Sprintf("${lists.range(%d)}", limits.DefaultCELListsRangeLimit*2)
	_, err = e.Render(t.Context(), oversized, inputs)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "exceeds maximum allowed")
	assert.Contains(t, err.Error(), fmt.Sprintf("(%d)", limits.DefaultCELListsRangeLimit))
}

func TestCustomFunctions_EmptyNamePartsAndMergeSafety(t *testing.T) {
	t.Parallel()

	e := NewEngine()

	t.Run("riti_generate_name and riti_dns_label return CEL error instead of divide-by-zero panic on empty inputs", func(t *testing.T) {
		for _, expr := range []string{
			`${riti_generate_name()}`,
			`${riti_generate_name([])}`,
			`${riti_dns_label()}`,
			`${riti_dns_label([])}`,
		} {
			_, err := e.Render(t.Context(), expr, map[string]any{})
			require.Error(t, err, "expr %s must error cleanly", expr)
			assert.NotContains(t, err.Error(), "divide by zero")
			assert.Contains(t, err.Error(), "requires at least one name part")
		}
	})

	t.Run("riti_generate_name handles native Go []string", func(t *testing.T) {
		got, err := e.Render(t.Context(), `${riti_generate_name(parts)}`, map[string]any{
			"parts": []string{"app", "prod"},
		})
		require.NoError(t, err)
		assert.Contains(t, got.(string), "app-prod")
	})

	t.Run("riti_merge preserves Go map[string]string and rejects non-string keys without panicking", func(t *testing.T) {
		got, err := e.Render(t.Context(), `${riti_merge(labels, {"env": "prod"})}`, map[string]any{
			"labels": map[string]string{"app": "demo"},
		})
		require.NoError(t, err)
		m, ok := got.(map[string]any)
		require.True(t, ok)
		assert.Equal(t, "demo", m["app"])
		assert.Equal(t, "prod", m["env"])

		// Direct invocation with a non-string CEL map key must return an error, never panic.
		badMap := types.NewDynamicMap(types.DefaultTypeAdapter, map[ref.Val]ref.Val{
			types.Int(1): types.String("a"),
		})
		goodMap := types.NewDynamicMap(types.DefaultTypeAdapter, map[ref.Val]ref.Val{
			types.String("b"): types.String("c"),
		})
		errVal := mergeMapFunction(badMap, goodMap)
		require.True(t, types.IsError(errVal), "expected CEL error for non-string map key")
		assert.Contains(t, errVal.Value().(error).Error(), "requires string map keys")

		// Via Engine.Render with a mixed-key map literal (map<dyn, dyn>), which passes
		// overload dispatch and enters mergeMapFunction.
		_, err = e.Render(t.Context(), `${riti_merge({"a": 1, 2: "b"}, {"c": "d"})}`, map[string]any{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "requires string map keys")
	})

	t.Run("adversarial dyn non-string args return CEL error instead of panicking", func(t *testing.T) {
		badInputs := map[string]any{
			"num": 42,
			"obj": map[string]any{"k": "v"},
		}
		for _, expr := range []string{
			`${riti_hash(num)}`,
			`${riti_generate_name(num)}`,
			`${riti_generate_name(obj)}`,
			`${riti_generate_name("app", num)}`,
			`${riti_dns_label(num)}`,
			`${riti_dns_label("app", obj)}`,
			`${riti_generate_name_limit(52, num)}`,
			`${riti_generate_name_limit(52, "app", num)}`,
			`${riti_generate_name_limit("bad", "app")}`,
			`${riti_generate_name_limit("bad", "app", "two")}`,
			`${riti_generate_name("!!!")}`,
			`${riti_dns_label("!!!")}`,
		} {
			got, err := e.Render(t.Context(), expr, badInputs)
			if expr == `${riti_generate_name("!!!")}` || expr == `${riti_dns_label("!!!")}` {
				require.NoError(t, err, "punctuation-only input %s must produce hash fallback without panic", expr)
				assert.NotEmpty(t, got)
				continue
			}
			require.Error(t, err, "expr %s must error cleanly without panic", expr)
		}
	})

	t.Run("custom ListsRangeLimit via WithLimits overrides default", func(t *testing.T) {
		tight := NewEngineWithOptions(WithLimits(limits.CELExecutionLimits{ListsRangeLimit: 5}))
		got, err := tight.Render(t.Context(), `${lists.range(5)}`, map[string]any{})
		require.NoError(t, err)
		require.Len(t, got, 5)

		_, err = tight.Render(t.Context(), `${lists.range(6)}`, map[string]any{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "exceeds maximum allowed")
	})

	t.Run("direct fixed-arity overloads avoid list packing up to maxDirectNameArgs", func(t *testing.T) {
		env, err := cel.NewEnv(BaseCELExtensions()...)
		require.NoError(t, err)

		for _, tc := range []struct {
			expr     string
			wantArgs int
			listPack bool
		}{
			{`riti_generate_name("a", "b")`, 2, false},
			{`riti_dns_label("a", "b", "c")`, 3, false},
			{`riti_generate_name_limit(52, "a", "b")`, 3, false},
			{`riti_generate_name("1", "2", "3", "4", "5", "6", "7", "8", "9")`, 1, true},
		} {
			parsed, issues := env.Compile(tc.expr)
			require.NoError(t, issues.Err(), tc.expr)
			call := parsed.NativeRep().Expr().AsCall()
			require.Len(t, call.Args(), tc.wantArgs, tc.expr)
			if tc.listPack {
				assert.Equal(t, ast.ListKind, call.Args()[0].Kind(), tc.expr)
			} else {
				for _, arg := range call.Args() {
					assert.NotEqual(t, ast.ListKind, arg.Kind(), tc.expr)
				}
			}
		}
	})
}
