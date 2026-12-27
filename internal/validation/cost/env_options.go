// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package cost

import (
	"math"
	"slices"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/checker"
	celast "github.com/google/cel-go/common/ast"
	"github.com/google/cel-go/common/operators"
	"github.com/google/cel-go/common/types"

	"github.com/openriti-platform/openriti/internal/limits"
)

type declTypeEstimatorUnwrapper interface {
	declTypeEstimator() *declTypeCostEstimator
}

func (e *declTypeCostEstimator) declTypeEstimator() *declTypeCostEstimator {
	return e
}

func unboundedCallEstimate() *checker.CallEstimate {
	return &checker.CallEstimate{
		CostEstimate: checker.CostEstimate{Min: 1, Max: math.MaxUint64},
	}
}

// EnvOptions returns a cel.EnvOption installing self-contained static cost estimators
// for upstream cel-go gaps: list_distinct (quadratic + deep-equality fail-closed),
// list_string_sortByAssociatedKeys (key string length on args[0]), list_join / list_join_string,
// string_split_string / string_split_string_int (sound empty-string and literal-limit sizing),
// list_flatten / list_flatten_int (nested lists, list literals, and literal-list comprehensions),
// lists_range (enforcing listsRangeLimit), and @mapInsert_map_map (transformMapEntry sizing).
//
// IMPORTANT: cel-go's checker.OverloadCostEstimate replaces the map entry for each overloadID
// without chaining to ext.Lists/ext.Strings; returning nil falls through to FixedCostEstimate(1)
// with ResultSize=nil. Every handler here therefore returns a complete, sound *checker.CallEstimate
// on every code path (never nil).
func EnvOptions() cel.EnvOption {
	return cel.CostEstimatorOptions(
		distinctCostOption(),
		joinCostOption("list_join"),
		joinCostOption("list_join_string"),
		splitCostOption("string_split_string"),
		splitCostOption("string_split_string_int"),
		flattenCostOption("list_flatten"),
		flattenCostOption("list_flatten_int"),
		sortByStringCostOption(),
		listsRangeCostOption(),
		mapInsertCostOption(),
	)
}

func listsRangeCostOption() checker.CostOption {
	return checker.OverloadCostEstimate("lists_range", func(estimator checker.CostEstimator, _ *checker.AstNode, args []checker.AstNode) *checker.CallEstimate {
		if len(args) != 1 || args[0].Expr() == nil {
			return unboundedCallEstimate()
		}
		rangeLimit := limits.DefaultCELListsRangeLimit
		if u, ok := estimator.(declTypeEstimatorUnwrapper); ok {
			if dce := u.declTypeEstimator(); dce != nil && dce.listsRangeLimit > 0 {
				rangeLimit = dce.listsRangeLimit
			}
		}
		if args[0].Expr().Kind() == celast.LiteralKind {
			n, ok := args[0].Expr().AsLiteral().Value().(int64)
			if !ok {
				return unboundedCallEstimate()
			}
			if n <= 0 {
				return callEstimate(11, 0, 0)
			}
			if rangeLimit > 0 && n > rangeLimit {
				return unboundedCallEstimate()
			}
			un := uint64(n)
			return callEstimate(satAdd(11, un), un, un)
		}
		// Non-literal argument: runtime enforces listsRangeLimit, so worst-case list length
		// is rangeLimit (or unbounded if no runtime cap is configured).
		if rangeLimit <= 0 {
			return unboundedCallEstimate()
		}
		capN := uint64(rangeLimit)
		return callEstimate(satAdd(11, capN), 0, capN)
	})
}

// flattenCostOption prices list_flatten/list_flatten_int soundly for:
//  1. Explicit list literals (including literals containing non-literal list elements such as [big, big]).
//  2. Standard list comprehensions emitting a small literal list per iteration.
//  3. Pathed nested lists (including DynType targets and resource.* collections).
//
// All other unpathed or unknown-depth lists fail closed to math.MaxUint64.
func flattenCostOption(overloadID string) checker.CostOption {
	return checker.OverloadCostEstimate(overloadID, func(estimator checker.CostEstimator, target *checker.AstNode, args []checker.AstNode) *checker.CallEstimate {
		if target == nil || (*target).Expr() == nil {
			return unboundedCallEstimate()
		}
		depth := int64(1)
		if len(args) == 1 {
			if args[0].Expr() == nil || args[0].Expr().Kind() != celast.LiteralKind {
				return unboundedCallEstimate()
			}
			v, ok := args[0].Expr().AsLiteral().Value().(int64)
			if !ok || v < 0 {
				return unboundedCallEstimate()
			}
			depth = v
		}

		var dce *declTypeCostEstimator
		if u, ok := estimator.(declTypeEstimatorUnwrapper); ok {
			dce = u.declTypeEstimator()
		}

		if (*target).Expr().Kind() == celast.ListKind {
			outMax, ok := estimateLiteralFlattenMax(dce, (*target).Expr(), depth)
			if !ok {
				return unboundedCallEstimate()
			}
			return callEstimate(satAdd(11, outMax), 0, outMax)
		}

		sz := (*target).ComputedSize()
		if sz == nil {
			sz = estimator.EstimateSize(*target)
		}
		if sz == nil {
			return unboundedCallEstimate()
		}
		if depth == 0 {
			return callEstimate(satAdd(11, sz.Max), 0, sz.Max)
		}
		if depth == 1 && (*target).Expr().Kind() == celast.ComprehensionKind {
			comp := (*target).Expr().AsComprehension()
			if isListComprehensionAccu(comp.AccuVar()) {
				if elemExpr, ok := comprehensionAppendedElem(comp.LoopStep(), comp.AccuVar()); ok {
					if innerMax, okLen := maxLiteralListLen(elemExpr); okLen {
						outMax := satMul(sz.Max, innerMax)
						return callEstimate(satAdd(11, outMax), 0, outMax)
					}
				}
			}
		}
		if dce == nil {
			return unboundedCallEstimate()
		}
		path := dce.resolveNodePath(*target)
		if len(path) == 0 {
			return unboundedCallEstimate()
		}
		outMax := sz.Max
		curPath := slices.Clone(path)
		for range min(depth, 64) {
			curPath = append(curPath, pathSegItems)
			innerSz := dce.EstimateSize(pathAstNode{pathParts: curPath, nodeType: types.NewListType(types.DynType)})
			if innerSz == nil {
				return unboundedCallEstimate()
			}
			outMax = satMul(outMax, innerSz.Max)
		}
		return callEstimate(satAdd(11, outMax), 0, outMax)
	})
}

func estimateLiteralFlattenMax(dce *declTypeCostEstimator, listExpr celast.Expr, depth int64) (uint64, bool) {
	if listExpr == nil || listExpr.Kind() != celast.ListKind || depth < 0 || depth > 64 {
		return 0, false
	}
	elems := listExpr.AsList().Elements()
	if depth == 0 {
		return uint64(len(elems)), true
	}
	var sum uint64
	for _, el := range elems {
		sub, ok := estimateFlattenElemMax(dce, el, depth)
		if !ok {
			return 0, false
		}
		sum = satAdd(sum, sub)
	}
	return sum, true
}

func estimateFlattenElemMax(dce *declTypeCostEstimator, expr celast.Expr, depth int64) (uint64, bool) {
	if expr == nil || depth < 0 || depth > 64 {
		return 0, false
	}
	if depth == 0 {
		return 1, true
	}
	if expr.Kind() == celast.ListKind {
		var sum uint64
		for _, el := range expr.AsList().Elements() {
			sub, ok := estimateFlattenElemMax(dce, el, depth-1)
			if !ok {
				return 0, false
			}
			sum = satAdd(sum, sub)
		}
		return sum, true
	}
	if expr.Kind() == celast.LiteralKind {
		return 1, true
	}
	if dce != nil {
		if t := dce.exprTypes[expr.ID()]; t != nil && t.Kind() != types.ListKind && t.Kind() != types.DynKind {
			return 1, true
		}
	}
	// Element is (or may be) a list: resolve its size and unpack depth levels.
	var elemSize uint64
	hasSize := false
	var resolvedPath []string
	if dce != nil {
		if obs, ok := dce.observedSizes[expr.ID()]; ok {
			elemSize = obs
			hasSize = true
		}
		if rootIdent := extractRootIdent(expr); rootIdent == nil || !dce.localShadowIDs[rootIdent.ID()] {
			if path := extractExprPath(expr); len(path) > 0 && dce.isKnownRoot(path[0]) {
				resolvedPath = path
				if !hasSize {
					if sz := dce.EstimateSize(pathAstNode{pathParts: path, nodeType: types.NewListType(types.DynType)}); sz != nil {
						elemSize = sz.Max
						hasSize = true
					}
				}
			}
		}
	}
	if !hasSize {
		return 0, false
	}
	if depth == 1 {
		return elemSize, true
	}
	// Deeper flatten on a non-literal list element requires walking its pathed nested items.
	if dce == nil || len(resolvedPath) == 0 {
		return 0, false
	}
	outMax := elemSize
	curPath := slices.Clone(resolvedPath)
	for range depth - 1 {
		curPath = append(curPath, pathSegItems)
		innerSz := dce.EstimateSize(pathAstNode{pathParts: curPath, nodeType: types.NewListType(types.DynType)})
		if innerSz == nil {
			return 0, false
		}
		outMax = satMul(outMax, innerSz.Max)
	}
	return outMax, true
}

func maxLiteralListLen(expr celast.Expr) (uint64, bool) {
	if expr == nil {
		return 0, false
	}
	if expr.Kind() == celast.ListKind {
		return uint64(len(expr.AsList().Elements())), true
	}
	if expr.Kind() == celast.CallKind && expr.AsCall().FunctionName() == operators.Conditional && len(expr.AsCall().Args()) == 3 {
		a, okA := maxLiteralListLen(expr.AsCall().Args()[1])
		b, okB := maxLiteralListLen(expr.AsCall().Args()[2])
		if okA && okB {
			return max(a, b), true
		}
	}
	return 0, false
}

// listElemStringLen returns the worst-case byte length of string/bytes elements in node,
// failing closed to DefaultMaxLength (1.5 MiB) when the path or element bound is unavailable.
func listElemStringLen(estimator checker.CostEstimator, node *checker.AstNode) uint64 {
	if node != nil {
		if u, ok := estimator.(declTypeEstimatorUnwrapper); ok {
			if dce := u.declTypeEstimator(); dce != nil {
				return dce.listElementStringBytes(*node)
			}
		}
	}
	return DefaultMaxLength
}

// sortByStringCostOption overrides ext.Lists's list_string_sortByAssociatedKeys estimator,
// matching cel-go@v0.31.0's quadratic runtime tracker (n^2 * (2 + key string traversal)).
// Keys live in args[0], NOT target (which holds the sorted values, e.g. list<Object>).
func sortByStringCostOption() checker.CostOption {
	return checker.OverloadCostEstimate("list_string_sortByAssociatedKeys", func(estimator checker.CostEstimator, target *checker.AstNode, args []checker.AstNode) *checker.CallEstimate {
		if target == nil || len(args) != 1 {
			return unboundedCallEstimate()
		}
		sz := (*target).ComputedSize()
		if sz == nil {
			sz = estimator.EstimateSize(*target)
		}
		if sz == nil {
			return unboundedCallEstimate()
		}
		n := sz.Max
		perCmp := satAdd(2, traversalCost(listElemStringLen(estimator, &args[0])))
		cost := satAdd(11, satMul(satMul(n, n), perCmp))
		return &checker.CallEstimate{
			CostEstimate: checker.FixedCostEstimate(cost),
			ResultSize:   &checker.SizeEstimate{Min: 0, Max: n},
		}
	})
}

// splitCostOption overrides both 2-arg string_split_string and 3-arg string_split_string_int.
// Worst-case result length is len(target)+1 (so "".split(",") produces 1, never 0), capped by
// a non-negative literal limit when present. Negative or non-literal limits keep len(target)+1.
func splitCostOption(overloadID string) checker.CostOption {
	return checker.OverloadCostEstimate(overloadID, func(estimator checker.CostEstimator, target *checker.AstNode, args []checker.AstNode) *checker.CallEstimate {
		if target == nil || len(args) < 1 || len(args) > 2 {
			return unboundedCallEstimate()
		}
		var sz *checker.SizeEstimate
		// split only operates on strings; when the receiver is statically typed as dyn
		// (e.g. applied.<id>.status.blob or externalRefs['id'].spec.*.key), cel-go may
		// have already cached its dyn collection bound in ComputedSize. Query its string
		// ceiling directly so 1.5 MiB CR strings are not undercounted as 2,500 chars.
		if (*target).Type() != nil && (*target).Type().Kind() == types.DynKind {
			if u, ok := estimator.(declTypeEstimatorUnwrapper); ok {
				if dce := u.declTypeEstimator(); dce != nil {
					if path := dce.resolveNodePath(*target); len(path) > 0 &&
						!dce.isSchemaRoot(path[0]) && (path[0] == "applied" || path[0] == "externalRefs") {
						sz = dce.EstimateSize(pathAstNode{pathParts: path, nodeType: types.StringType})
					}
				}
			}
		}
		if sz == nil {
			sz = (*target).ComputedSize()
		}
		if sz == nil {
			sz = estimator.EstimateSize(*target)
		}
		if sz == nil {
			return unboundedCallEstimate()
		}
		sepSz := args[0].ComputedSize()
		if sepSz == nil {
			sepSz = estimator.EstimateSize(args[0])
		}
		if sepSz == nil {
			return unboundedCallEstimate()
		}
		resMax := satAdd(sz.Max, 1)
		if len(args) == 2 && args[1].Expr() != nil && args[1].Expr().Kind() == celast.LiteralKind {
			if limitVal, ok := args[1].Expr().AsLiteral().Value().(int64); ok && limitVal >= 0 {
				resMax = min(resMax, uint64(limitVal))
			}
		}
		cost := satAdd(11, satAdd(satAdd(traversalCost(satAdd(sz.Max, 1)), traversalCost(sepSz.Max)), resMax))
		return callEstimate(cost, 0, resMax)
	})
}

func joinCostOption(overloadID string) checker.CostOption {
	return checker.OverloadCostEstimate(overloadID, func(estimator checker.CostEstimator, target *checker.AstNode, args []checker.AstNode) *checker.CallEstimate {
		if est := estimator.EstimateCallCost("join", overloadID, target, args); est != nil {
			return est
		}
		return unboundedCallEstimate()
	})
}

func isO1EqualityKind(k types.Kind) bool {
	switch k {
	case types.IntKind, types.UintKind, types.DoubleKind, types.BoolKind,
		types.DurationKind, types.TimestampKind, types.NullTypeKind, types.TypeKind:
		return true
	default:
		return false
	}
}

// distinctCostOption overrides ext.Lists's list_distinct estimator to match cel-go's quadratic
// runtime tracker (n^2 * (2 + string traversal)), while failing closed to math.MaxUint64 for
// unknown-size lists and composite element types (list, map, struct) whose deep equality is
// unbounded (matching upstream cel-go's estimateElementEqualityCost).
func distinctCostOption() checker.CostOption {
	return checker.OverloadCostEstimate("list_distinct", func(estimator checker.CostEstimator, target *checker.AstNode, _ []checker.AstNode) *checker.CallEstimate {
		if target == nil {
			return unboundedCallEstimate()
		}
		sz := (*target).ComputedSize()
		if sz == nil {
			sz = estimator.EstimateSize(*target)
		}
		if sz == nil {
			return unboundedCallEstimate()
		}
		n := sz.Max
		if n <= 1 {
			return callEstimate(11, 0, n)
		}

		var elemKind types.Kind
		hasElemKind := false
		if (*target).Type() != nil && len((*target).Type().Parameters()) == 1 {
			elemKind = (*target).Type().Parameters()[0].Kind()
			hasElemKind = true
		}
		// If static CEL type is dyn (e.g. cel.Variable("parameters", cel.DynType)), inspect
		// the resolved DeclType element kind before classifying equality cost.
		if !hasElemKind || elemKind == types.DynKind {
			if u, ok := estimator.(declTypeEstimatorUnwrapper); ok {
				if dce := u.declTypeEstimator(); dce != nil {
					if path := dce.resolveNodePath(*target); len(path) > 0 {
						if root := dce.rootTypes[path[0]]; root != nil {
							if node := walkDeclType(root, path[1:]); node != nil && node.IsList() && node.ElemType != nil && node.ElemType.CelType() != nil {
								elemKind = node.ElemType.CelType().Kind()
								hasElemKind = true
							}
						}
					}
				}
			}
		}

		var perCmp uint64
		switch {
		case hasElemKind && isO1EqualityKind(elemKind):
			perCmp = 2
		case hasElemKind && (elemKind == types.StringKind || elemKind == types.BytesKind):
			perCmp = satAdd(2, traversalCost(listElemStringLen(estimator, target)))
		case hasElemKind && (elemKind == types.ListKind || elemKind == types.MapKind || elemKind == types.StructKind):
			// Deep structural equality on composite elements is unbounded in cel-go.
			return unboundedCallEstimate()
		default:
			// Unknown/dyn element type: could hold arbitrary strings or nested structures.
			perCmp = satAdd(2, traversalCost(listElemStringLen(estimator, target)))
		}
		cost := satAdd(11, satMul(satMul(n, n), perCmp))
		return &checker.CallEstimate{
			CostEstimate: checker.FixedCostEstimate(cost),
			ResultSize:   &checker.SizeEstimate{Min: 0, Max: n},
		}
	})
}

// mapInsertCostOption guards ext.TwoVarComprehensions's transformMapEntry (`cel.@mapInsert(accu, map)`).
// cel-go hardcodes the comprehension's output map size to the outer range count (assuming at most
// 1 key inserted per iteration). Fail closed whenever the inserted map is unbounded or may contain
// more than 1 entry (preventing `[1].transformMapEntry(i, x, bigMap)` from shrinking bigMap to size 1).
func mapInsertCostOption() checker.CostOption {
	return checker.OverloadCostEstimate("@mapInsert_map_map", func(estimator checker.CostEstimator, _ *checker.AstNode, args []checker.AstNode) *checker.CallEstimate {
		if len(args) != 2 {
			return unboundedCallEstimate()
		}
		insSz := args[1].ComputedSize()
		if insSz == nil {
			insSz = estimator.EstimateSize(args[1])
		}
		if insSz == nil || insSz.Max > 1 {
			return unboundedCallEstimate()
		}
		return callEstimate(1, 0, 1)
	})
}
