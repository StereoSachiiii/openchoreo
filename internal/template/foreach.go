// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package template

import (
	"context"
	"fmt"
	"maps"
	"math"
	"sort"
	"sync"

	"github.com/openriti-platform/openriti/internal/limits"
)

type forEachBudget struct {
	mu          sync.Mutex
	spent       int
	itemLimit   int
	renderLimit int
	exhausted   bool
}

type forEachBudgetKey struct{}

func clampToInt(v uint64) int {
	if v >= math.MaxInt {
		return math.MaxInt
	}
	return int(v) //nolint:gosec // bounded by math.MaxInt above
}

func resolveForEachBounds(cfg limits.CELExecutionLimits) (itemLimit, renderLimit int) {
	r := cfg.Resolve()
	return clampToInt(r.ForEachItemLimit), clampToInt(r.ForEachLimit)
}

// WithForEachBudget attaches a render-scoped forEach expansion budget (per-loop and cumulative).
// Existing budgets on ctx are preserved so nested render work shares the same allowance.
func WithForEachBudget(ctx context.Context, cfg limits.CELExecutionLimits) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, ok := ctx.Value(forEachBudgetKey{}).(*forEachBudget); ok {
		return ctx
	}
	itemLimit, renderLimit := resolveForEachBounds(cfg)
	return context.WithValue(ctx, forEachBudgetKey{}, &forEachBudget{
		itemLimit:   itemLimit,
		renderLimit: renderLimit,
	})
}

// WithForEachBudget attaches a render-scoped forEach budget sized from the engine's limits.
func (e *Engine) WithForEachBudget(ctx context.Context) context.Context {
	return WithForEachBudget(ctx, e.limits)
}

// CheckForEachLimit enforces both the per-loop item cap and the cumulative per-render cap
// before any copying or fan-out runs.
func CheckForEachLimit(ctx context.Context, n int) error {
	if n < 0 {
		return fmt.Errorf("%w: forEach item count cannot be negative (%d)", ErrExpansionLimitExceeded, n)
	}

	var budget *forEachBudget
	if ctx != nil {
		budget, _ = ctx.Value(forEachBudgetKey{}).(*forEachBudget)
	}

	if budget == nil {
		itemLimit, _ := resolveForEachBounds(limits.CELExecutionLimits{})
		if n > itemLimit {
			return fmt.Errorf("%w: forEach expanded to %d items, exceeding the limit of %d",
				ErrExpansionLimitExceeded, n, itemLimit)
		}
		return nil
	}

	budget.mu.Lock()
	defer budget.mu.Unlock()

	if budget.exhausted {
		return fmt.Errorf("%w: forEach expansions would exceed the cumulative limit of %d items in one render",
			ErrExpansionLimitExceeded, budget.renderLimit)
	}
	if n > budget.itemLimit {
		budget.exhausted = true
		return fmt.Errorf("%w: forEach expanded to %d items, exceeding the limit of %d",
			ErrExpansionLimitExceeded, n, budget.itemLimit)
	}
	if budget.spent > budget.renderLimit-n {
		budget.exhausted = true
		return fmt.Errorf("%w: forEach expansions would exceed the cumulative limit of %d items in one render",
			ErrExpansionLimitExceeded, budget.renderLimit)
	}
	budget.spent += n
	return nil
}

// ToIterableItems normalizes a forEach result ([]any, []map[string]any, or map[string]any)
// into a slice of items after enforcing the per-loop and cumulative expansion caps.
// Maps are converted to sorted {"key", "value"} entries for deterministic rendering.
func ToIterableItems(ctx context.Context, result any) ([]any, error) {
	n, err := forEachLen(result)
	if err != nil {
		return nil, err
	}
	if err := CheckForEachLimit(ctx, n); err != nil {
		return nil, err
	}

	switch v := result.(type) {
	case []any:
		return v, nil
	case []map[string]any:
		return sliceOfMapsToItems(v), nil
	case map[string]any:
		return mapToSortedEntries(v), nil
	}
	return nil, nil // unreachable: forEachLen already rejected other types
}

func forEachLen(result any) (int, error) {
	switch v := result.(type) {
	case []any:
		return len(v), nil
	case []map[string]any:
		return len(v), nil
	case map[string]any:
		return len(v), nil
	default:
		return 0, fmt.Errorf("forEach must evaluate to array or map, got %T", result)
	}
}

func sliceOfMapsToItems(v []map[string]any) []any {
	items := make([]any, len(v))
	for i, m := range v {
		items[i] = m
	}
	return items
}

func mapToSortedEntries(v map[string]any) []any {
	keys := make([]string, 0, len(v))
	for k := range v {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	items := make([]any, len(keys))
	for i, k := range keys {
		items[i] = map[string]any{"key": k, "value": v[k]}
	}
	return items
}

// ForEachIter yields lazily-cloned iteration contexts for a bounded forEach evaluation.
type ForEachIter struct {
	items      []any
	varName    string
	celContext map[string]any
}

// Len returns the number of items in the evaluated collection.
func (it *ForEachIter) Len() int {
	if it == nil {
		return 0
	}
	return len(it.items)
}

// Range invokes fn once per item with a freshly cloned context binding varName.
// Checks ctx.Err() before each iteration and returns fn's error unmodified.
func (it *ForEachIter) Range(ctx context.Context, fn func(idx int, item any, itemCtx map[string]any) error) error {
	if it == nil || len(it.items) == 0 {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for i, item := range it.items {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("forEach interrupted: %w", err)
		}
		itemCtx := maps.Clone(it.celContext)
		if itemCtx == nil {
			itemCtx = make(map[string]any, 1)
		}
		itemCtx[it.varName] = item
		if err := fn(i, item, itemCtx); err != nil {
			return err
		}
	}
	return nil
}

// EvalForEach evaluates a forEach CEL expression and enforces per-loop and cumulative caps,
// returning a lazy ForEachIter so callers keep evaluation errors separate from loop-body errors.
func (e *Engine) EvalForEach(
	ctx context.Context,
	forEach string,
	varName string,
	celContext map[string]any,
) (*ForEachIter, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Value(forEachBudgetKey{}) == nil {
		ctx = e.WithForEachBudget(ctx)
	}
	result, err := e.Render(ctx, forEach, celContext)
	if err != nil {
		return nil, err
	}

	items, err := ToIterableItems(ctx, result)
	if err != nil {
		return nil, err
	}

	if varName == "" {
		varName = "item"
	}
	return &ForEachIter{
		items:      items,
		varName:    varName,
		celContext: celContext,
	}, nil
}
