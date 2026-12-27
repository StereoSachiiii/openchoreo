// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package cost

import (
	"math"
	"slices"
	"strings"

	"github.com/google/cel-go/checker"
	celast "github.com/google/cel-go/common/ast"
	"github.com/google/cel-go/common/operators"
	"github.com/google/cel-go/common/types"

	"github.com/openriti-platform/openriti/internal/limits"
)

// EstimateCallCost computes costs and result sizes for OpenRiti riti_* functions, join,
// type conversions, and optional-type helpers. Standard CEL operators (including add_string)
// and extensions are handled natively by cel-go (or overridden in env_options.go).
func (e *declTypeCostEstimator) EstimateCallCost(function, _ string, target *checker.AstNode, args []checker.AstNode) *checker.CallEstimate {
	switch function {
	case "riti_hash":
		return e.hashCallEstimate(args)

	case "join":
		return e.estimateJoinCall(target, args)

	case "riti_generate_name":
		return e.nameCallEstimate(args, assumedStringLength)

	case "riti_dns_label":
		return e.nameCallEstimate(args, dnsLabelMaxLength)

	case "riti_generate_name_limit":
		limit := uint64(limits.MaxKubernetesNameLength)
		if len(args) > 1 {
			return e.nameCallEstimate(args[1:], limit)
		}
		return e.nameCallEstimate(args, limit)

	case "riti_merge":
		return estimateMerge(args)

	case "riti_omit":
		return callEstimate(1, 0, 0)

	case operators.OptSelect:
		return e.estimateOptionalSelect(args)

	case operators.OptIndex:
		return e.estimateOptionalIndex(args)

	case "contains", "matches":
		return e.estimateDynCRStringOp(target, args)

	case fnOrValue, "or":
		return e.estimateOrValue(target, args)

	case fnValue:
		return estimateOptionalValue(target)

	case "string":
		return e.estimateStringConv(args)

	case "bytes":
		return e.estimateBytesConv(args)

	case "strings.quote":
		if len(args) == 1 && args[0].Type() != nil && args[0].Type().Kind() == types.DynKind {
			b := e.stringArgBytes(args[0])
			outBytes := satAdd(satMul(b, 2), 2)
			return callEstimate(satAdd(1, traversalCost(b)), 2, outBytes)
		}

	case "optional.none":
		return callEstimate(1, 0, 0)

	case "optional.of", "optional.ofNonZeroValue", fnDyn:
		if len(args) == 1 {
			sz := args[0].ComputedSize()
			if sz == nil {
				sz = e.EstimateSize(args[0])
			}
			return &checker.CallEstimate{
				CostEstimate: checker.FixedCostEstimate(1),
				ResultSize:   sz,
			}
		}

	case operators.Equals, operators.NotEquals:
		if len(args) == 2 && isTypeVal(args[0]) && isTypeVal(args[1]) {
			return callEstimate(1, 0, 0)
		}
	}

	return nil
}

func (e *declTypeCostEstimator) estimateOptionalSelect(args []checker.AstNode) *checker.CallEstimate {
	if len(args) != 2 || args[1].Expr() == nil || args[1].Expr().Kind() != celast.LiteralKind {
		return nil
	}
	fieldName, ok := args[1].Expr().AsLiteral().Value().(string)
	if !ok || fieldName == "" {
		return nil
	}
	basePath := e.resolveNodePath(args[0])
	if len(basePath) == 0 {
		return nil
	}
	fullPath := append(append([]string(nil), basePath...), fieldName)
	// Pass types.DynType rather than nil so resource.* optional selects do not undercount
	// collections from DefaultDeclTypeMaxItems (2,500) down to assumedStringLength (253).
	sz := e.EstimateSize(pathAstNode{pathParts: fullPath, nodeType: types.DynType})
	return &checker.CallEstimate{
		CostEstimate: checker.FixedCostEstimate(1),
		ResultSize:   sz,
	}
}

func (e *declTypeCostEstimator) estimateOptionalIndex(args []checker.AstNode) *checker.CallEstimate {
	if len(args) != 2 {
		return nil
	}
	basePath := e.resolveNodePath(args[0])
	if len(basePath) == 0 {
		return nil
	}
	seg := pathSegItems
	if args[1].Expr() != nil && args[1].Expr().Kind() == celast.LiteralKind {
		if key, ok := args[1].Expr().AsLiteral().Value().(string); ok && key != "" && !strings.HasPrefix(key, "@") {
			seg = key
		}
	}
	elemPath := append(append([]string(nil), basePath...), seg)
	sz := e.EstimateSize(pathAstNode{pathParts: elemPath, nodeType: types.DynType})
	return &checker.CallEstimate{
		CostEstimate: checker.FixedCostEstimate(1),
		ResultSize:   sz,
	}
}

// estimateSplitIndexSize bounds `s.split(sep)[i]` during cel-go's post-IndexList
// computeSize pass: every element returned by split is a substring of s, so its worst-case
// length is at most len(s). Without this, cel-go drops entry size on split() and charges
// `svc.split("/")[1] + "." + ...` as ~5.5e18.
func (e *declTypeCostEstimator) estimateSplitIndexSize(element checker.AstNode) *checker.SizeEstimate {
	if element == nil || element.Expr() == nil || element.Expr().Kind() != celast.CallKind {
		return nil
	}
	idxCall := element.Expr().AsCall()
	if idxCall.FunctionName() != operators.Index || len(idxCall.Args()) != 2 {
		return nil
	}
	splitExpr := idxCall.Args()[0]
	if splitExpr == nil || splitExpr.Kind() != celast.CallKind {
		return nil
	}
	call := splitExpr.AsCall()
	if !call.IsMemberFunction() || call.FunctionName() != "split" || call.Target() == nil {
		return nil
	}
	targetExpr := call.Target()
	if obs, ok := e.observedSizes[targetExpr.ID()]; ok {
		return sizeUpTo(obs)
	}
	if targetExpr.Kind() == celast.LiteralKind {
		if s, ok := targetExpr.AsLiteral().Value().(string); ok {
			return sizeUpTo(uint64(len(s)))
		}
	}
	if rootIdent := extractRootIdent(targetExpr); rootIdent == nil || !e.localShadowIDs[rootIdent.ID()] {
		if path := extractExprPath(targetExpr); len(path) > 0 && e.isKnownRoot(path[0]) {
			if sz := e.EstimateSize(pathAstNode{pathParts: path, nodeType: types.StringType}); sz != nil {
				return sizeUpTo(sz.Max)
			}
		}
	}
	return nil
}

// estimateDynCRStringOp prices string-on-string O(N*M) operations (`contains`, `matches`)
// when called on a statically-dyn Kubernetes CR leaf under `applied.*` or `externalRefs.*`,
// ensuring their 1.5 MiB string ceiling is used rather than the 2,500 collection fallback.
func (e *declTypeCostEstimator) estimateDynCRStringOp(target *checker.AstNode, args []checker.AstNode) *checker.CallEstimate {
	if target == nil || len(args) != 1 || (*target).Type() == nil || (*target).Type().Kind() != types.DynKind {
		return nil
	}
	path := e.resolveNodePath(*target)
	if len(path) == 0 || e.isSchemaRoot(path[0]) || (path[0] != "applied" && path[0] != "externalRefs") {
		return nil
	}
	tSz := e.EstimateSize(pathAstNode{pathParts: path, nodeType: types.StringType})
	if tSz == nil {
		return unboundedCallEstimate()
	}
	var argMax uint64
	if aSz := args[0].ComputedSize(); aSz != nil {
		argMax = aSz.Max
	} else if aPath := e.resolveNodePath(args[0]); len(aPath) > 0 && !e.isSchemaRoot(aPath[0]) && (aPath[0] == "applied" || aPath[0] == "externalRefs") {
		if aSz := e.EstimateSize(pathAstNode{pathParts: aPath, nodeType: types.StringType}); aSz != nil {
			argMax = aSz.Max
		} else {
			argMax = DefaultMaxLength
		}
	} else if aSz := e.EstimateSize(args[0]); aSz != nil {
		argMax = aSz.Max
	} else {
		argMax = DefaultMaxLength
	}
	cost := satAdd(1, satMul(traversalCost(tSz.Max), traversalCost(argMax)))
	return &checker.CallEstimate{CostEstimate: checker.FixedCostEstimate(cost)}
}

// estimateOrValue preserves size across optional .orValue(fb) / .or(fb).
// If either the optional target or the fallback is unbounded (size == nil), the result
// MUST remain unbounded (ResultSize == nil) rather than dropping the unbounded branch.
func (e *declTypeCostEstimator) estimateOrValue(target *checker.AstNode, args []checker.AstNode) *checker.CallEstimate {
	if target == nil || len(args) != 1 {
		return nil
	}
	tSize := (*target).ComputedSize()
	if tSize == nil {
		tSize = e.EstimateSize(*target)
	}
	fb := args[0].ComputedSize()
	if fb == nil {
		fb = e.EstimateSize(args[0])
	}
	if tSize == nil || fb == nil {
		return &checker.CallEstimate{CostEstimate: checker.FixedCostEstimate(1)}
	}
	return callEstimate(1, 0, max(tSize.Max, fb.Max))
}

func isTypeVal(arg checker.AstNode) bool {
	return arg.Type() != nil && arg.Type().Kind() == types.TypeKind
}

func (e *declTypeCostEstimator) estimateStringConv(args []checker.AstNode) *checker.CallEstimate {
	if len(args) != 1 || args[0].Type() == nil {
		return nil
	}
	switch args[0].Type().Kind() {
	case types.IntKind, types.UintKind, types.BoolKind, types.DoubleKind:
		return callEstimate(1, 0, 24)
	case types.StringKind:
		// Identity string(s): forward s's exact ComputedSize so chains producing >1.5 MiB
		// strings cannot reset their tracked size back to DefaultMaxLength.
		sz := args[0].ComputedSize()
		if sz == nil {
			sz = e.EstimateSize(args[0])
		}
		return &checker.CallEstimate{
			CostEstimate: checker.FixedCostEstimate(1),
			ResultSize:   sz,
		}
	case types.DynKind:
		// Dynamic leaves under applied.<id>.status.* or externalRefs.<id>.* can hold
		// arbitrary Kubernetes CR strings up to 1.5 MiB (never capped at MaxAppliedResources=100).
		if path := e.resolveNodePath(args[0]); len(path) > 0 &&
			(path[0] == "applied" || path[0] == "externalRefs") && !e.isSchemaRoot(path[0]) {
			return callEstimate(satAdd(1, traversalCost(DefaultMaxLength)), 0, DefaultMaxLength)
		}
		sz := args[0].ComputedSize()
		if sz == nil {
			sz = e.EstimateSize(args[0])
		}
		if sz == nil {
			return &checker.CallEstimate{CostEstimate: checker.FixedCostEstimate(1)}
		}
		// A dyn value holding an int64/double has ComputedSize=1 in cel-go but formats up to 24 bytes.
		outMax := max(sz.Max, 24)
		return callEstimate(satAdd(1, traversalCost(outMax)), 0, outMax)
	default:
		return nil
	}
}

func (e *declTypeCostEstimator) estimateBytesConv(args []checker.AstNode) *checker.CallEstimate {
	if len(args) != 1 || args[0].Type() == nil || args[0].Type().Kind() != types.BytesKind {
		return nil
	}
	sz := args[0].ComputedSize()
	if sz == nil {
		sz = e.EstimateSize(args[0])
	}
	return &checker.CallEstimate{
		CostEstimate: checker.FixedCostEstimate(1),
		ResultSize:   sz,
	}
}

func estimateOptionalValue(target *checker.AstNode) *checker.CallEstimate {
	if target == nil {
		return nil
	}
	return &checker.CallEstimate{
		CostEstimate: checker.FixedCostEstimate(1),
		ResultSize:   (*target).ComputedSize(),
	}
}

func estimateMerge(args []checker.AstNode) *checker.CallEstimate {
	if len(args) < 2 || !isBoundedMapArg(args[0]) || !isBoundedMapArg(args[1]) {
		return unboundedCallEstimate()
	}
	sum := satAdd(args[0].ComputedSize().Max, args[1].ComputedSize().Max)
	return callEstimate(satAdd(1, sum), 0, sum)
}

func isBoundedMapArg(arg checker.AstNode) bool {
	if arg.ComputedSize() == nil {
		return false
	}
	t := arg.Type()
	if t == nil {
		return false
	}
	if t.Kind() == types.MapKind {
		return true
	}
	if t.Kind() != types.DynKind {
		return false
	}
	if expr := arg.Expr(); expr != nil && expr.Kind() == celast.CallKind && expr.AsCall().FunctionName() == fnDyn {
		if callArgs := expr.AsCall().Args(); len(callArgs) == 1 && callArgs[0].Kind() == celast.LiteralKind {
			return false
		}
	}
	return true
}

func (e *declTypeCostEstimator) hashCallEstimate(args []checker.AstNode) *checker.CallEstimate {
	bytes := DefaultMaxLength
	if len(args) > 0 {
		bytes = e.utf8StringArgBytes(args[0])
	}
	return callEstimate(1+traversalCost(bytes), 8, 8)
}

func (e *declTypeCostEstimator) nameCallEstimate(args []checker.AstNode, maxResult uint64) *checker.CallEstimate {
	var totalBytes, totalElems uint64
	for _, arg := range args {
		if e.isListOrDynListArg(arg) {
			b, n := e.listArgBytesAndCount(arg)
			if e.argMayContainSchemaRunes(arg) && b != math.MaxUint64 {
				b = satMul(b, 4)
			}
			totalBytes = satAdd(totalBytes, b)
			totalElems = satAdd(totalElems, n)
			continue
		}
		if arg.Type() != nil && arg.Type().Kind() == types.DynKind && !e.isKnownNonListDynArg(arg) {
			// Unknown dyn value could be an unbounded list at runtime; fail closed.
			return unboundedCallEstimate()
		}
		totalBytes = satAdd(totalBytes, e.utf8StringArgBytes(arg))
		totalElems = satAdd(totalElems, 1)
	}
	work := satAdd(max(totalBytes, totalElems), traversalCost(totalBytes))
	// riti_generate_name / riti_dns_label join parts with hyphens and append an 8-byte hash suffix
	// (e.g. riti_generate_name("") returns "e3b0c442", length 8).
	outMax := min(satAdd(satAdd(totalBytes, totalElems), 8), maxResult)
	return callEstimate(satAdd(1, work), 0, outMax)
}

func (e *declTypeCostEstimator) isListOrDynListArg(arg checker.AstNode) bool {
	if arg.Type() != nil && arg.Type().Kind() == types.ListKind {
		return true
	}
	if arg.Type() == nil || arg.Type().Kind() != types.DynKind {
		return false
	}
	if inner := unwrapDynExpr(arg.Expr()); inner != nil {
		if inner.Kind() == celast.ListKind {
			return true
		}
		if t := e.exprTypes[inner.ID()]; t != nil && t.Kind() == types.ListKind {
			return true
		}
	}
	if path := e.resolveNodePath(arg); len(path) > 0 {
		if root := e.rootTypes[path[0]]; root != nil {
			if node := walkDeclType(root, path[1:]); node != nil && node.IsList() {
				return true
			}
		}
	}
	return false
}

func (e *declTypeCostEstimator) isKnownNonListDynArg(arg checker.AstNode) bool {
	if inner := unwrapDynExpr(arg.Expr()); inner != nil {
		if inner.Kind() == celast.LiteralKind {
			return true
		}
		if t := e.exprTypes[inner.ID()]; t != nil && t.Kind() != types.DynKind && t.Kind() != types.ListKind {
			return true
		}
	}
	if path := e.resolveNodePath(arg); len(path) > 0 {
		if root := e.rootTypes[path[0]]; root != nil {
			if node := walkDeclType(root, path[1:]); node != nil && !node.IsList() && !isDynDeclType(node) {
				return true
			}
		}
	}
	return false
}

func unwrapDynExpr(expr celast.Expr) celast.Expr {
	for expr != nil && expr.Kind() == celast.CallKind {
		call := expr.AsCall()
		if !call.IsMemberFunction() && call.FunctionName() == fnDyn && len(call.Args()) == 1 {
			expr = call.Args()[0]
			continue
		}
		break
	}
	return expr
}

func (e *declTypeCostEstimator) estimateJoinCall(target *checker.AstNode, args []checker.AstNode) *checker.CallEstimate {
	if target == nil {
		return nil
	}
	bytes, elemCount := e.listArgBytesAndCount(*target)
	if len(args) == 1 {
		if elemCount == math.MaxUint64 {
			return unboundedCallEstimate()
		}
		sepBytes := e.stringArgBytes(args[0])
		bytes = satAdd(bytes, satMul(elemCount, sepBytes))
	}
	// Match cel-go's trackStringJoinCost: 1 + ceil((elemCount+1)*0.1) + resultLen
	// (plus byte traversal so empty-string lists never undercount traversal cost).
	elemTraversal := traversalCost(satAdd(elemCount, 1))
	cost := satAdd(satAdd(1, bytes), max(traversalCost(bytes), elemTraversal))
	return callEstimate(cost, 0, bytes)
}

func (e *declTypeCostEstimator) stringArgBytes(arg checker.AstNode) uint64 {
	if sz := arg.ComputedSize(); sz != nil {
		return sz.Max
	}
	if sz := e.EstimateSize(arg); sz != nil {
		return sz.Max
	}
	return DefaultMaxLength
}

// utf8StringArgBytes returns the worst-case UTF-8 byte length of arg for functions
// metered by Go string byte len(s) (riti_hash, riti_generate_name, riti_dns_label).
// OpenAPI v3 maxLength counts Unicode runes (up to 4 UTF-8 bytes each), while string
// literals and ASCII platform fields (metadata.name, etc.) are already measured in bytes.
func (e *declTypeCostEstimator) utf8StringArgBytes(arg checker.AstNode) uint64 {
	if expr := arg.Expr(); expr != nil && expr.Kind() == celast.LiteralKind {
		if s, ok := expr.AsLiteral().Value().(string); ok {
			return uint64(len(s))
		}
	}
	raw := e.stringArgBytes(arg)
	if e.argMayContainSchemaRunes(arg) {
		return min(satMul(raw, 4), DefaultMaxLength)
	}
	return raw
}

func (e *declTypeCostEstimator) argMayContainSchemaRunes(arg checker.AstNode) bool {
	if path := e.resolveNodePath(arg); len(path) > 0 {
		return e.isSchemaRoot(path[0])
	}
	if expr := arg.Expr(); expr != nil {
		if expr.Kind() == celast.LiteralKind {
			return false
		}
		if rng, ok := e.iterVarByExprID[expr.ID()]; ok {
			if p := extractExprPath(rng); len(p) > 0 {
				return e.isSchemaRoot(p[0])
			}
			return true
		}
		if e.exprReferencesSchemaRoot(expr) {
			return true
		}
	}
	return false
}

// listArgBytesAndCount computes the worst-case total string bytes and element count of a list
// passed to riti_generate_name, riti_dns_label, or list.join:
//   - For an explicit list literal, sums derivedStringMaxBytes for each element (failing closed
//     to DefaultMaxLength for unrecognized inline expressions).
//   - For a non-literal list, multiplies element count (failing closed to math.MaxUint64 when
//     unknown) by listElementStringBytes (pathed @items bound or derivedStringListMaxBytes).
func (e *declTypeCostEstimator) listArgBytesAndCount(arg checker.AstNode) (uint64, uint64) {
	if expr := unwrapDynExpr(arg.Expr()); expr != nil && expr.Kind() == celast.ListKind {
		elems := expr.AsList().Elements()
		var sum uint64
		for _, el := range elems {
			sum = satAdd(sum, e.derivedStringMaxBytes(el, 0))
		}
		return sum, uint64(len(elems))
	}
	elemCount, ok := e.listArgCount(arg)
	if !ok {
		return math.MaxUint64, math.MaxUint64
	}
	return satMul(elemCount, e.listElementStringBytes(arg)), elemCount
}

func (e *declTypeCostEstimator) listArgCount(arg checker.AstNode) (uint64, bool) {
	if sz := arg.ComputedSize(); sz != nil {
		return sz.Max, true
	}
	if sz := e.EstimateSize(arg); sz != nil {
		return sz.Max, true
	}
	return 0, false
}

// extractExprPath recovers a DeclType root path from a raw celast.Expr when cel-go's
// AstNode.Path() is missing or truncated across optional chaining (_?._, _[?_], .value(),
// empty-fallback .orValue()) or dyn() wrappers.
func extractExprPath(expr celast.Expr) []string {
	var rev []string
	for expr != nil {
		switch expr.Kind() {
		case celast.IdentKind:
			rev = append(rev, expr.AsIdent())
			slices.Reverse(rev)
			return rev
		case celast.SelectKind:
			sel := expr.AsSelect()
			if sel.IsTestOnly() {
				return nil
			}
			rev = append(rev, sel.FieldName())
			expr = sel.Operand()
		case celast.CallKind:
			call := expr.AsCall()
			fn, args := call.FunctionName(), call.Args()
			switch {
			case !call.IsMemberFunction() && (fn == fnDyn || fn == "optional.of" || fn == "optional.ofNonZeroValue") && len(args) == 1:
				expr = args[0]
			case call.IsMemberFunction() && fn == fnValue && call.Target() != nil:
				expr = call.Target()
			case call.IsMemberFunction() && fn == fnOrValue && call.Target() != nil && isEmptyOrLiteralFallback(args):
				expr = call.Target()
			case fn == operators.OptSelect && len(args) == 2 && args[1].Kind() == celast.LiteralKind:
				field, ok := args[1].AsLiteral().Value().(string)
				if !ok || field == "" {
					return nil
				}
				rev = append(rev, field)
				expr = args[0]
			case (fn == operators.Index || fn == operators.OptIndex) && len(args) == 2:
				seg := pathSegItems
				if args[1].Kind() == celast.LiteralKind {
					if key, ok := args[1].AsLiteral().Value().(string); ok && key != "" && !strings.HasPrefix(key, "@") {
						seg = key
					}
				}
				rev = append(rev, seg)
				expr = args[0]
			default:
				return nil
			}
		default:
			return nil
		}
	}
	return nil
}

// extractRootIdent returns the innermost IdentKind node at the base of a pathed expression,
// matching the exact traversal of extractExprPath so callers can detect shadowed local variables.
func extractRootIdent(expr celast.Expr) celast.Expr {
	for expr != nil {
		switch expr.Kind() {
		case celast.IdentKind:
			return expr
		case celast.SelectKind:
			sel := expr.AsSelect()
			if sel.IsTestOnly() {
				return nil
			}
			expr = sel.Operand()
		case celast.CallKind:
			call := expr.AsCall()
			fn, args := call.FunctionName(), call.Args()
			switch {
			case !call.IsMemberFunction() && (fn == fnDyn || fn == "optional.of" || fn == "optional.ofNonZeroValue") && len(args) == 1:
				expr = args[0]
			case call.IsMemberFunction() && fn == fnValue && call.Target() != nil:
				expr = call.Target()
			case call.IsMemberFunction() && fn == fnOrValue && call.Target() != nil && isEmptyOrLiteralFallback(args):
				expr = call.Target()
			case (fn == operators.OptSelect || fn == operators.Index || fn == operators.OptIndex) && len(args) == 2:
				expr = args[0]
			default:
				return nil
			}
		default:
			return nil
		}
	}
	return nil
}

func isEmptyOrLiteralFallback(args []celast.Expr) bool {
	if len(args) != 1 || args[0] == nil {
		return false
	}
	switch args[0].Kind() {
	case celast.LiteralKind:
		switch v := args[0].AsLiteral().Value().(type) {
		case string:
			return len(v) == 0
		case []byte:
			return len(v) == 0
		default:
			return true
		}
	case celast.MapKind:
		return args[0].AsMap().Size() == 0
	case celast.ListKind:
		return args[0].AsList().Size() == 0
	default:
		return false
	}
}

func callEstimate(maxCost, minResult, maxResult uint64) *checker.CallEstimate {
	return &checker.CallEstimate{
		CostEstimate: checker.CostEstimate{Min: 1, Max: maxCost},
		ResultSize:   &checker.SizeEstimate{Min: minResult, Max: maxResult},
	}
}

func traversalCost(n uint64) uint64 {
	return uint64(math.Ceil(float64(n) * stringTraversalCostFactor))
}
