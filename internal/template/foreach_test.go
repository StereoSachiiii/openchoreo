// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package template

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strings"
	"testing"

	"github.com/openriti-platform/openriti/internal/limits"
)

const (
	defaultForEachItemLimit = int(limits.DefaultCELForEachItemLimit)
	defaultForEachLimit     = int(limits.DefaultCELForEachLimit)
)

func TestToIterableItems(t *testing.T) {
	tests := []struct {
		name    string
		input   any
		want    []any
		wantErr bool
	}{
		{
			name:  "array of strings",
			input: []any{"a", "b", "c"},
			want:  []any{"a", "b", "c"},
		},
		{
			name:  "array of maps",
			input: []any{map[string]any{"port": 80}, map[string]any{"port": 443}},
			want:  []any{map[string]any{"port": 80}, map[string]any{"port": 443}},
		},
		{
			name: "slice of map[string]any",
			input: []map[string]any{
				{"name": "http", "port": 80},
				{"name": "https", "port": 443},
			},
			want: []any{
				map[string]any{"name": "http", "port": 80},
				map[string]any{"name": "https", "port": 443},
			},
		},
		{
			name: "map with string keys sorted",
			input: map[string]any{
				"beta":  "second",
				"alpha": "first",
			},
			want: []any{
				map[string]any{"key": "alpha", "value": "first"},
				map[string]any{"key": "beta", "value": "second"},
			},
		},
		{name: "empty array", input: []any{}, want: []any{}},
		{name: "empty map", input: map[string]any{}, want: []any{}},
		{name: "nil input", input: nil, wantErr: true},
		{name: "string input", input: "not iterable", wantErr: true},
		{name: "integer input", input: 42, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ToIterableItems(t.Context(), tt.input)
			if (err != nil) != tt.wantErr {
				t.Errorf("ToIterableItems() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if !tt.wantErr && !reflect.DeepEqual(got, tt.want) {
				t.Errorf("ToIterableItems() got = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestToIterableItemsRejectsOversizedSingleLoop(t *testing.T) {
	buildSliceAny := func(n int) any {
		out := make([]any, n)
		for i := range out {
			out[i] = i
		}
		return out
	}
	buildSliceMap := func(n int) any {
		out := make([]map[string]any, n)
		for i := range out {
			out[i] = map[string]any{"index": i}
		}
		return out
	}
	buildMap := func(n int) any {
		out := make(map[string]any, n)
		for i := 0; i < n; i++ {
			out[fmt.Sprintf("k%04d", i)] = i
		}
		return out
	}

	cases := []struct {
		name  string
		build func(int) any
	}{
		{"slice-of-any", buildSliceAny},
		{"slice-of-map", buildSliceMap},
		{"map-of-any", buildMap},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ToIterableItems(t.Context(), tc.build(defaultForEachItemLimit))
			if err != nil {
				t.Fatalf("ToIterableItems() with %d items: unexpected error = %v", defaultForEachItemLimit, err)
			}
			if len(got) != defaultForEachItemLimit {
				t.Fatalf("ToIterableItems() returned %d items, want %d", len(got), defaultForEachItemLimit)
			}

			over := defaultForEachItemLimit + 1
			got, err = ToIterableItems(t.Context(), tc.build(over))
			if err == nil {
				t.Fatalf("ToIterableItems() with %d items: expected error, got %d items", over, len(got))
			}
			want := fmt.Sprintf("forEach expanded to %d items, exceeding the limit of %d", over, defaultForEachItemLimit)
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("ToIterableItems() error = %v, want it to contain %q", err, want)
			}
			if !IsTerminalRenderError(err) {
				t.Errorf("cap breach must classify as terminal, got %v", err)
			}
			if got != nil {
				t.Errorf("returned %d items alongside error, want nil", len(got))
			}
		})
	}
}

func TestToIterableItemsRejectsCumulativeExpansion(t *testing.T) {
	ctx := WithForEachBudget(t.Context(), limits.CELExecutionLimits{})
	items := make([]any, defaultForEachItemLimit)

	var total int
	for total+defaultForEachItemLimit <= defaultForEachLimit {
		if _, err := ToIterableItems(ctx, items); err != nil {
			t.Fatalf("expansion at total %d unexpectedly exceeded limit: %v", total, err)
		}
		total += defaultForEachItemLimit
	}
	if rem := defaultForEachLimit - total; rem > 0 {
		if _, err := ToIterableItems(ctx, make([]any, rem)); err != nil {
			t.Fatalf("remainder expansion unexpectedly failed: %v", err)
		}
	}

	_, err := ToIterableItems(ctx, []any{"one more"})
	if err == nil {
		t.Fatalf("allowed expansion past cumulative cap of %d", defaultForEachLimit)
	}
	want := fmt.Sprintf("exceed the cumulative limit of %d", defaultForEachLimit)
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("error = %v, want it to contain %q", err, want)
	}
	if !IsTerminalRenderError(err) {
		t.Errorf("cumulative cap breach must classify as terminal, got %v", err)
	}
}

func TestEngineEvalForEach(t *testing.T) {
	e := NewEngine()
	inputs := map[string]any{"items": []any{"apple", "banana"}}

	iter, err := e.EvalForEach(t.Context(), "${items}", "fruit", inputs)
	if err != nil {
		t.Fatalf("EvalForEach failed: %v", err)
	}
	if iter.Len() != 2 {
		t.Fatalf("expected Len()=2, got %d", iter.Len())
	}

	var got []any
	err = iter.Range(t.Context(), func(idx int, item any, itemCtx map[string]any) error {
		if item != itemCtx["fruit"] {
			t.Fatalf("iter %d: item %v != itemCtx[fruit] %v", idx, item, itemCtx["fruit"])
		}
		got = append(got, item)
		return nil
	})
	if err != nil {
		t.Fatalf("Range failed: %v", err)
	}
	if !reflect.DeepEqual(got, []any{"apple", "banana"}) {
		t.Errorf("unexpected items: %v", got)
	}
}

func TestEngineEvalForEach_NilContextDoesNotPanic(t *testing.T) {
	e := NewEngine()
	iter, err := e.EvalForEach(t.Context(), `${["a", "b"]}`, "x", nil)
	if err != nil {
		t.Fatalf("EvalForEach with nil celContext failed: %v", err)
	}
	var got []any
	err = iter.Range(t.Context(), func(_ int, _ any, itemCtx map[string]any) error {
		got = append(got, itemCtx["x"])
		return nil
	})
	if err != nil {
		t.Fatalf("Range with nil celContext failed: %v", err)
	}
	if !reflect.DeepEqual(got, []any{"a", "b"}) {
		t.Fatalf("got %v, want [a b]", got)
	}
}

func TestEngineEvalForEach_AdversarialRejectionBeforeIteration(t *testing.T) {
	e := NewEngine()
	oversized := make([]any, defaultForEachItemLimit+1)
	iter, err := e.EvalForEach(t.Context(), "${items}", "x", map[string]any{"items": oversized})
	if !errors.Is(err, ErrExpansionLimitExceeded) {
		t.Fatalf("expected ErrExpansionLimitExceeded, got %v", err)
	}
	if iter != nil {
		t.Fatalf("expected nil iter on oversized loop, got len %d", iter.Len())
	}
}

func TestEngineEvalForEach_StopsImmediatelyOnCancellation(t *testing.T) {
	e := NewEngine()
	ctx, cancel := context.WithCancel(t.Context())
	items := make([]any, 50)
	visited := 0

	iter, err := e.EvalForEach(ctx, "${items}", "x", map[string]any{"items": items})
	if err != nil {
		t.Fatalf("EvalForEach failed: %v", err)
	}
	err = iter.Range(ctx, func(idx int, _ any, _ map[string]any) error {
		visited++
		if idx == 2 {
			cancel()
		}
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if visited != 3 {
		t.Fatalf("expected iteration to stop immediately on cancel (visited=3), got %d", visited)
	}
}

func TestCheckForEachLimit_ExhaustionDoesNotWrapAtMaxInt(t *testing.T) {
	ctx := WithForEachBudget(t.Context(), limits.CELExecutionLimits{
		ForEachItemLimit: math.MaxInt,
		ForEachLimit:     math.MaxInt,
	})
	if err := CheckForEachLimit(ctx, math.MaxInt); err != nil {
		t.Fatalf("first expansion at MaxInt unexpectedly failed: %v", err)
	}
	if err := CheckForEachLimit(ctx, 1); err == nil {
		t.Fatal("expected cumulative limit error after budget reached MaxInt")
	}
	if err := CheckForEachLimit(ctx, 0); err == nil {
		t.Fatal("expected exhausted budget to keep rejecting even empty loops")
	}
}

func TestEngineWithLimits_HonorsCustomForEachLimits(t *testing.T) {
	t.Run("ForEachLimit clamps per-loop cap without explicit budget", func(t *testing.T) {
		e := NewEngineWithOptions(WithLimits(limits.CELExecutionLimits{ForEachLimit: 3}))
		_, err := e.EvalForEach(t.Context(), "${items}", "x", map[string]any{"items": []any{"a", "b", "c", "d"}})
		if !errors.Is(err, ErrExpansionLimitExceeded) {
			t.Fatalf("expected ErrExpansionLimitExceeded, got %v", err)
		}
	})

	t.Run("ForEachItemLimit enforced separately from cumulative ForEachLimit", func(t *testing.T) {
		e := NewEngineWithOptions(WithLimits(limits.CELExecutionLimits{
			ForEachItemLimit: 2,
			ForEachLimit:     5,
		}))
		ctx := e.WithForEachBudget(t.Context())

		if _, err := e.EvalForEach(ctx, "${items}", "x", map[string]any{"items": []any{1, 2}}); err != nil {
			t.Fatalf("2-item loop should pass item limit 2: %v", err)
		}
		if _, err := e.EvalForEach(ctx, "${items}", "x", map[string]any{"items": []any{1, 2, 3}}); !errors.Is(err, ErrExpansionLimitExceeded) {
			t.Fatalf("3-item loop should trip item limit 2, got: %v", err)
		}
		// Budget is now poisoned by the breach.
		if _, err := e.EvalForEach(ctx, "${items}", "x", map[string]any{"items": []any{1}}); !errors.Is(err, ErrExpansionLimitExceeded) {
			t.Fatalf("subsequent loop after breach must remain rejected, got: %v", err)
		}
	})
}

func TestCheckForEachLimit_NegativeCountRejected(t *testing.T) {
	if err := CheckForEachLimit(t.Context(), -1); !errors.Is(err, ErrExpansionLimitExceeded) {
		t.Fatalf("expected negative item count to be rejected, got: %v", err)
	}
}
