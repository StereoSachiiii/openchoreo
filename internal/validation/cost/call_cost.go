// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package cost

import (
	"math"

	"github.com/google/cel-go/checker"
	celast "github.com/google/cel-go/common/ast"
	"github.com/google/cel-go/common/types"

	"github.com/openchoreo/openchoreo/internal/limits"
)

// Assumptions for call argument sizes when the schema or AST cannot give us a bound.
const (
	// defaultStringArgBytes is the size assumed for an oc_* string argument of unknown size.
	defaultStringArgBytes uint64 = uint64(limits.MaxContainerImageLength)

	// defaultMergeArgSize is the entry count assumed for an oc_merge argument of unknown size.
	defaultMergeArgSize uint64 = 50
)

// cel-go's own pricing constant, mirrored so custom function estimates stay consistent.
const stringTraversalCostFactor = 0.1 // cost units per byte of string traversed

// EstimateCallCost prices the OpenChoreo oc_* functions and add_string fallback.
// Standard cel-go/ext functions (distinct, flatten, split, join, sort, sets.*, etc.)
// are priced by cel-go's built-in extension estimators via env.EstimateCost.
func (e *declTypeCostEstimator) EstimateCallCost(function, overloadID string, target *checker.AstNode, args []checker.AstNode) *checker.CallEstimate {
	switch function {
	case "oc_hash":
		// Hashes every byte of its input; the result is a fixed 8 bytes.
		bytes := argSizeMax(args, 0, defaultStringArgBytes)
		return callEstimate(1+traversalCost(bytes), 8, 8)

	case "oc_generate_name":
		return nameCallEstimate(args, assumedStringLength)

	case "oc_dns_label":
		return nameCallEstimate(args, dnsLabelMaxLength)

	case "oc_generate_name_limit":
		limit := uint64(limits.MaxKubernetesNameLength)
		if len(args) > 1 {
			return nameCallEstimate(args[1:], limit)
		}
		return nameCallEstimate(args, limit)

	case "oc_merge":
		return estimateMerge(args)

	case "oc_omit":
		return callEstimate(1, 0, 0)

	case "distinct":
		// cel-go's ext.Lists distinct estimator returns MaxUint64 when element sizes are unknown
		// (e.g., optional.value() chains in service.yaml). Price O(N^2) so small lists pass
		// while large lists (e.g., N=1000 -> 1,000,001 > 1M) match runtime's quadratic tracker.
		if target == nil || (*target).ComputedSize() == nil {
			return nil
		}
		n := (*target).ComputedSize().Max
		return callEstimate(satAdd(1, satMul(n, n)), 0, n)

	case "_+_":
		return estimateStringConcat(overloadID, args)
	}

	return nil
}

// estimateMerge prices oc_merge(a, b). When either operand has unknown size (e.g. metadata.labels),
// we keep the merge call cost bounded so shipped templates using oc_merge(metadata.labels, {...})
// pass, but return ResultSize: nil so iterating the merged map cannot bypass UNKNOWN checks.
func estimateMerge(args []checker.AstNode) *checker.CallEstimate {
	aKnown := len(args) > 0 && args[0].ComputedSize() != nil
	bKnown := len(args) > 1 && args[1].ComputedSize() != nil
	a := argSizeMax(args, 0, defaultMergeArgSize)
	b := argSizeMax(args, 1, defaultMergeArgSize)
	sum := satAdd(a, b)
	if !aKnown || !bKnown {
		return &checker.CallEstimate{
			CostEstimate: checker.CostEstimate{Min: 1, Max: satAdd(1, sum)},
		}
	}
	return callEstimate(satAdd(1, sum), 0, sum)
}

// estimateStringConcat prices overload add_string (`_+_`).
// Unknown operands fall back to DefaultMaxLength, while the output size accumulates
// without clamping so chained/doubled concatenations cannot hide memory growth.
func estimateStringConcat(overloadID string, args []checker.AstNode) *checker.CallEstimate {
	if overloadID != "add_string" {
		return nil
	}
	a := argSizeMax(args, 0, DefaultMaxLength)
	b := argSizeMax(args, 1, DefaultMaxLength)
	resSize := satAdd(a, b)
	return callEstimate(satAdd(1, traversalCost(resSize)), 0, resSize)
}

// nameCallEstimate prices oc_generate_name / oc_dns_label: the input is traversed once, and the
// result is truncated to maxResult. When the argument is a list (variadic macro expansion or
// list parameter), we price element count * defaultStringArgBytes (or list literal element count)
// so multi-argument calls do not treat list length as byte length.
func nameCallEstimate(args []checker.AstNode, maxResult uint64) *checker.CallEstimate {
	bytes := nameInputBytes(args)
	return callEstimate(satAdd(satAdd(1, bytes), traversalCost(bytes)), 0, min(bytes, maxResult))
}

func nameInputBytes(args []checker.AstNode) uint64 {
	var total uint64
	for _, arg := range args {
		if arg.Type() != nil && arg.Type().Kind() == types.ListKind {
			elemCount := uint64(1)
			if sz := arg.ComputedSize(); sz != nil {
				elemCount = sz.Max
			}
			if expr := arg.Expr(); expr != nil && expr.Kind() == celast.ListKind {
				elemCount = uint64(len(expr.AsList().Elements()))
			}
			total = satAdd(total, satMul(elemCount, defaultStringArgBytes))
		} else {
			argBytes := defaultStringArgBytes
			if sz := arg.ComputedSize(); sz != nil {
				argBytes = sz.Max
			}
			total = satAdd(total, argBytes)
		}
	}
	return total
}

// callEstimate builds an estimate costing between 1 and maxCost whose result is
// between minResult and maxResult in size.
func callEstimate(maxCost, minResult, maxResult uint64) *checker.CallEstimate {
	return &checker.CallEstimate{
		CostEstimate: checker.CostEstimate{Min: 1, Max: maxCost},
		ResultSize:   &checker.SizeEstimate{Min: minResult, Max: maxResult},
	}
}

// argSizeMax returns the statically computed max size of args[i], or fallback if unknown.
func argSizeMax(args []checker.AstNode, i int, fallback uint64) uint64 {
	if i < len(args) && args[i].ComputedSize() != nil {
		return args[i].ComputedSize().Max
	}
	return fallback
}

// traversalCost is cel-go's charge for traversing n bytes of a string: ceil(0.1 * n).
func traversalCost(n uint64) uint64 {
	return uint64(math.Ceil(float64(n) * stringTraversalCostFactor))
}
