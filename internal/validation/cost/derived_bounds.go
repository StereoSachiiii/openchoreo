// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package cost

import (
	"maps"
	"slices"

	"github.com/google/cel-go/checker"
	celast "github.com/google/cel-go/common/ast"
	"github.com/google/cel-go/common/operators"
	"github.com/google/cel-go/common/types"
	apiservercel "k8s.io/apiserver/pkg/cel"
)

// This file isolates the narrow workaround for upstream cel-go@v0.31.0 not exposing
// ComputedEntrySize() on checker.AstNode or ResultEntrySize on checker.CallEstimate.
//
// It preserves element string bounds across the real shipped template idioms (such as
// `[gateway.ingress.external.?http, gateway.ingress.external.?https].filter(g, g.hasValue())
// .map(g, g.value().host).distinct().map(h, ... + h)` and `backends.map(b, b.namespace + "/" +
// b.serviceName).distinct()`) using cel-go's checked TypeMap, lexically-scoped variable bindings,
// and observed leaf sizes, while strictly failing closed to DefaultMaxLength (1.5 MiB) for any
// unrecognized string call, cel.bind / optMap variable, ambiguous DeclType name, or unbounded map key.

type namedDeclType struct {
	dt         *apiservercel.DeclType
	schemaRoot bool
	ambiguous  bool
}

func isListComprehensionAccu(accuVar string) bool {
	return accuVar == celAccuResult || accuVar == celHiddenAccuResult
}

func indexNamedDeclTypes(roots map[string]*apiservercel.DeclType, schemaRootPaths map[string][]string, schemaRootNames map[string]bool) map[string]namedDeclType {
	if len(roots) == 0 {
		return nil
	}
	out := make(map[string]namedDeclType)
	for name, dt := range roots {
		isSchema := name == rootParameters || name == rootEnvironmentConfigs || len(schemaRootPaths[name]) > 0 || schemaRootNames[name]
		walkIndexNamedDeclTypes(dt, isSchema, out, make(map[*apiservercel.DeclType]bool))
	}
	return out
}

func walkIndexNamedDeclTypes(dt *apiservercel.DeclType, isSchema bool, out map[string]namedDeclType, visited map[*apiservercel.DeclType]bool) {
	if dt == nil || visited[dt] {
		return
	}
	visited[dt] = true

	if dt.IsObject() && len(dt.Fields) > 0 {
		if typeName := dt.TypeName(); typeName != "" {
			if prev, exists := out[typeName]; exists {
				if prev.ambiguous || prev.schemaRoot != isSchema || !declTypeFieldsMatch(prev.dt, dt) {
					out[typeName] = namedDeclType{ambiguous: true}
				}
			} else {
				out[typeName] = namedDeclType{dt: dt, schemaRoot: isSchema}
			}
		}
		for _, field := range dt.Fields {
			if field != nil {
				walkIndexNamedDeclTypes(field.Type, isSchema, out, visited)
			}
		}
	}
	walkIndexNamedDeclTypes(dt.ElemType, isSchema, out, visited)
	walkIndexNamedDeclTypes(dt.KeyType, isSchema, out, visited)
}

func declTypeFieldsMatch(a, b *apiservercel.DeclType) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil || len(a.Fields) != len(b.Fields) {
		return false
	}
	for name, fa := range a.Fields {
		fb, ok := b.Fields[name]
		if !ok || (fa == nil) != (fb == nil) {
			return false
		}
		if fa == nil {
			continue
		}
		ta, tb := fa.Type, fb.Type
		if (ta == nil) != (tb == nil) {
			return false
		}
		if ta == nil {
			continue
		}
		if ta.MaxElements != tb.MaxElements || isDynDeclType(ta) != isDynDeclType(tb) {
			return false
		}
		ca, cb := ta.CelType(), tb.CelType()
		if (ca == nil) != (cb == nil) || (ca != nil && ca.Kind() != cb.Kind()) {
			return false
		}
	}
	return true
}

// prepareAST binds the checked AST's TypeMap and performs a lexically-scoped walk to record:
//   - e.localShadowIDs[id]: Ident nodes referring to any local comprehension / optMap / cel.bind var
//   - e.iterVarByExprID[id]: Ident nodes referring specifically to a list-comprehension element var
//
// Indexing by Expr.ID() under lexical scope prevents cross-scope poisoning (e.g. `[].exists(x, true)`
// poisoning an unrelated `optMap(x, ...)` or map comprehension) and prevents shadowing root hijacks
// (e.g. `.all(resource, ...)` or `.all(metadata, ...)`).
func (e *declTypeCostEstimator) prepareAST(checked *celast.AST) {
	if checked == nil {
		return
	}
	e.exprTypes = checked.TypeMap()
	e.observedSizes = make(map[int64]uint64)
	e.iterVarByExprID = make(map[int64]celast.Expr)
	e.bindInitByExprID = make(map[int64]celast.Expr)
	e.localShadowIDs = make(map[int64]bool)
	e.walkLexicalScope(checked.Expr(), nil, nil)
}

func isCelBindComp(comp celast.ComprehensionExpr) bool {
	if comp == nil || comp.IterRange() == nil || comp.LoopCondition() == nil || comp.AccuInit() == nil {
		return false
	}
	if comp.IterRange().Kind() != celast.ListKind || len(comp.IterRange().AsList().Elements()) != 0 {
		return false
	}
	if comp.LoopCondition().Kind() != celast.LiteralKind {
		return false
	}
	b, ok := comp.LoopCondition().AsLiteral().Value().(bool)
	return ok && !b
}

func (e *declTypeCostEstimator) walkLexicalScope(expr celast.Expr, iterScope, bindScope map[string]celast.Expr) {
	if expr == nil {
		return
	}
	switch expr.Kind() {
	case celast.IdentKind:
		name := expr.AsIdent()
		if rng, isLocal := iterScope[name]; isLocal {
			e.localShadowIDs[expr.ID()] = true
			if rng != nil {
				e.iterVarByExprID[expr.ID()] = rng
			}
		}
		if initExpr, isBind := bindScope[name]; isBind {
			e.localShadowIDs[expr.ID()] = true
			if initExpr != nil {
				e.bindInitByExprID[expr.ID()] = initExpr
			}
		}
	case celast.SelectKind:
		e.walkLexicalScope(expr.AsSelect().Operand(), iterScope, bindScope)
	case celast.CallKind:
		call := expr.AsCall()
		if call.IsMemberFunction() {
			e.walkLexicalScope(call.Target(), iterScope, bindScope)
		}
		for _, arg := range call.Args() {
			e.walkLexicalScope(arg, iterScope, bindScope)
		}
	case celast.ListKind:
		for _, el := range expr.AsList().Elements() {
			e.walkLexicalScope(el, iterScope, bindScope)
		}
	case celast.MapKind:
		for _, entry := range expr.AsMap().Entries() {
			me := entry.AsMapEntry()
			e.walkLexicalScope(me.Key(), iterScope, bindScope)
			e.walkLexicalScope(me.Value(), iterScope, bindScope)
		}
	case celast.StructKind:
		for _, field := range expr.AsStruct().Fields() {
			e.walkLexicalScope(field.AsStructField().Value(), iterScope, bindScope)
		}
	case celast.ComprehensionKind:
		comp := expr.AsComprehension()
		// IterRange and AccuInit are evaluated in the enclosing scope.
		e.walkLexicalScope(comp.IterRange(), iterScope, bindScope)
		e.walkLexicalScope(comp.AccuInit(), iterScope, bindScope)

		// LoopCondition and LoopStep see AccuVar and IterVar(s).
		loopIter := make(map[string]celast.Expr, len(iterScope)+3)
		maps.Copy(loopIter, iterScope)
		loopBind := make(map[string]celast.Expr, len(bindScope))
		maps.Copy(loopBind, bindScope)

		loopIter[comp.AccuVar()] = nil
		delete(loopBind, comp.AccuVar())

		rangeType := e.exprTypes[comp.IterRange().ID()]
		isListComp := isListComprehensionAccu(comp.AccuVar()) && rangeType != nil && rangeType.Kind() == types.ListKind
		if isListComp {
			if comp.IterVar2() != "" {
				// 2-var list comprehension: IterVar is int index, IterVar2 is list element.
				loopIter[comp.IterVar()] = nil
				delete(loopBind, comp.IterVar())
				loopIter[comp.IterVar2()] = comp.IterRange()
				delete(loopBind, comp.IterVar2())
			} else {
				loopIter[comp.IterVar()] = comp.IterRange()
				delete(loopBind, comp.IterVar())
			}
		} else {
			// Map comprehension, optMap, cel.bind, or dyn comprehension: mark vars as local
			// shadows with nil range so they never inherit an outer list range or a global root.
			loopIter[comp.IterVar()] = nil
			delete(loopBind, comp.IterVar())
			if comp.IterVar2() != "" {
				loopIter[comp.IterVar2()] = nil
				delete(loopBind, comp.IterVar2())
			}
		}
		e.walkLexicalScope(comp.LoopCondition(), loopIter, loopBind)
		e.walkLexicalScope(comp.LoopStep(), loopIter, loopBind)

		// Result sees AccuVar (and NOT IterVar). For cel.bind, AccuVar is bound to AccuInit.
		resIter := make(map[string]celast.Expr, len(iterScope)+1)
		maps.Copy(resIter, iterScope)
		resIter[comp.AccuVar()] = nil
		resBind := make(map[string]celast.Expr, len(bindScope)+1)
		maps.Copy(resBind, bindScope)
		if isCelBindComp(comp) {
			resBind[comp.AccuVar()] = comp.AccuInit()
		} else {
			delete(resBind, comp.AccuVar())
		}
		e.walkLexicalScope(comp.Result(), resIter, resBind)
	}
}

func (e *declTypeCostEstimator) recordObservedSize(element checker.AstNode, sz *checker.SizeEstimate) *checker.SizeEstimate {
	if sz != nil && element != nil && element.Expr() != nil && e.observedSizes != nil {
		e.observedSizes[element.Expr().ID()] = sz.Max
	}
	return sz
}

// exprReferencesSchemaRoot reports whether expr contains any non-shadowed Ident referencing
// a schema root (parameters, environmentConfigs, or a schema-derived forEach loop variable).
func (e *declTypeCostEstimator) exprReferencesSchemaRoot(expr celast.Expr) bool {
	if expr == nil {
		return false
	}
	found := false
	celast.PostOrderVisit(expr, celast.NewExprVisitor(func(n celast.Expr) {
		if found || n == nil || n.Kind() != celast.IdentKind {
			return
		}
		if e.localShadowIDs[n.ID()] {
			return
		}
		if e.isSchemaRoot(n.AsIdent()) {
			found = true
		}
	}))
	return found
}

// estimateUnpathedIterVarString bounds an unpathed string iteration variable (e.g. `h` in
// `[...?http, ...?https].filter(...).map(g, g.value().host).distinct().map(h, ... + h)`)
// by inspecting its exact lexically enclosing IterRange via derivedStringListMaxBytes.
func (e *declTypeCostEstimator) estimateUnpathedIterVarString(element checker.AstNode) *checker.SizeEstimate {
	if len(e.iterVarByExprID) == 0 || element.Expr() == nil || element.Expr().Kind() != celast.IdentKind {
		return nil
	}
	t := element.Type()
	if t == nil || (t.Kind() != types.StringKind && t.Kind() != types.BytesKind) {
		return nil
	}
	rng := e.iterVarByExprID[element.Expr().ID()]
	if rng == nil {
		return nil
	}
	return sizeUpTo(e.derivedStringListMaxBytes(rng, 0))
}

// estimateTypeCheckedSelect resolves a field Select whose root path was dropped by cel-go
// (for example, g.value().host on a list literal) using the operand's type-checked DeclType.
func (e *declTypeCostEstimator) estimateTypeCheckedSelect(element checker.AstNode) *checker.SizeEstimate {
	if element == nil {
		return nil
	}
	return e.estimateTypeCheckedSelectExpr(element.Expr(), element.Type())
}

func (e *declTypeCostEstimator) estimateTypeCheckedSelectExpr(expr celast.Expr, elemType *types.Type) *checker.SizeEstimate {
	if len(e.exprTypes) == 0 || len(e.namedTypes) == 0 || expr == nil || expr.Kind() != celast.SelectKind {
		return nil
	}
	sel := expr.AsSelect()
	if sel.IsTestOnly() || sel.Operand() == nil {
		return nil
	}
	opType := e.exprTypes[sel.Operand().ID()]
	if opType == nil {
		return nil
	}
	info, ok := e.namedTypes[opType.TypeName()]
	if !ok || info.ambiguous || info.dt == nil {
		return nil
	}
	field, ok := info.dt.Fields[sel.FieldName()]
	if !ok || field == nil || field.Type == nil {
		if escaped, okEsc := apiservercel.Escape(sel.FieldName()); okEsc {
			field, ok = info.dt.Fields[escaped]
		}
	}
	if !ok || field == nil || field.Type == nil {
		return nil
	}
	if elemType == nil {
		elemType = e.exprTypes[expr.ID()]
	}
	return estimateDeclTypeNodeSize(info.schemaRoot, false, field.Type, elemType)
}

// listElementStringBytes resolves the worst-case string byte length of elements in arg:
//   - Pathed lists look up path + "@items" via EstimateSize (KEP-2876).
//   - Unpathed derived lists (e.g. .map(...).distinct()) fall back to derivedStringListMaxBytes,
//     which uses cel-go's observed leaf sizes and fails closed to DefaultMaxLength (1.5 MiB).
func (e *declTypeCostEstimator) listElementStringBytes(arg checker.AstNode) uint64 {
	if path := e.resolveNodePath(arg); len(path) > 0 {
		seg := pathSegItems
		if arg.Type() != nil && arg.Type().Kind() == types.MapKind {
			seg = pathSegKeys
		}
		itemPath := append(slices.Clone(path), seg)
		if sz := e.EstimateSize(pathAstNode{pathParts: itemPath, nodeType: types.StringType}); sz != nil {
			return sz.Max
		}
	}
	if arg.Expr() != nil {
		return e.derivedStringListMaxBytes(arg.Expr(), 0)
	}
	return DefaultMaxLength
}

// derivedStringListMaxBytes computes a sound upper bound on string element length for an
// unpathed derived list expression (such as .filter().map().distinct()), using sizes already
// observed by EstimateSize during cel-go's bottom-up pass and failing closed to DefaultMaxLength
// on any unrecognized call, cel.bind, or unbounded string/map-key source.
func (e *declTypeCostEstimator) derivedStringListMaxBytes(expr celast.Expr, depth int) uint64 {
	if expr == nil || depth > maxDerivedStringDepth {
		return DefaultMaxLength
	}
	if rootIdent := extractRootIdent(expr); rootIdent == nil || !e.localShadowIDs[rootIdent.ID()] {
		if path := extractExprPath(expr); len(path) > 0 && e.isKnownRoot(path[0]) {
			seg := pathSegItems
			if t := e.exprTypes[expr.ID()]; t != nil && t.Kind() == types.MapKind {
				seg = pathSegKeys
			} else if root := e.rootTypes[path[0]]; root != nil {
				if node := walkDeclType(root, path[1:]); node != nil && node.IsMap() {
					seg = pathSegKeys
				}
			}
			itemPath := append(slices.Clone(path), seg)
			if sz := e.EstimateSize(pathAstNode{pathParts: itemPath, nodeType: types.StringType}); sz != nil {
				return sz.Max
			}
		}
	}
	switch expr.Kind() {
	case celast.IdentKind:
		if initExpr := e.bindInitByExprID[expr.ID()]; initExpr != nil {
			return e.derivedStringListMaxBytes(initExpr, depth+1)
		}
		return DefaultMaxLength
	case celast.ListKind:
		var worst uint64
		for _, el := range expr.AsList().Elements() {
			worst = max(worst, e.derivedStringMaxBytes(el, depth+1))
		}
		return worst
	case celast.CallKind:
		call := expr.AsCall()
		if call.IsMemberFunction() {
			switch call.FunctionName() {
			case "distinct", "sort", "reverse", "slice":
				return e.derivedStringListMaxBytes(call.Target(), depth+1)
			case fnOrValue:
				if isEmptyOrLiteralFallback(call.Args()) {
					return e.derivedStringListMaxBytes(call.Target(), depth+1)
				}
			}
		} else if call.FunctionName() == fnDyn && len(call.Args()) == 1 {
			return e.derivedStringListMaxBytes(call.Args()[0], depth+1)
		} else if call.FunctionName() == operators.Add && len(call.Args()) == 2 {
			return max(
				e.derivedStringListMaxBytes(call.Args()[0], depth+1),
				e.derivedStringListMaxBytes(call.Args()[1], depth+1),
			)
		}
		return DefaultMaxLength
	case celast.ComprehensionKind:
		comp := expr.AsComprehension()
		if !isListComprehensionAccu(comp.AccuVar()) || comp.AccuInit().Kind() != celast.ListKind {
			return DefaultMaxLength
		}
		elemExpr, ok := comprehensionAppendedElem(comp.LoopStep(), comp.AccuVar())
		if !ok {
			return DefaultMaxLength
		}
		rangeType := e.exprTypes[comp.IterRange().ID()]
		isMapRange := rangeType != nil && rangeType.Kind() == types.MapKind
		if elemExpr.Kind() == celast.IdentKind {
			ident := elemExpr.AsIdent()
			if isMapRange {
				// On a map comprehension:
				// - IterVar is the map KEY (never ElemType / value!).
				// - IterVar2 (in transformList(k, v, v)) is the map VALUE (@values).
				if ident == comp.IterVar() {
					return e.mapKeyStringMaxBytes(comp.IterRange())
				}
				if comp.IterVar2() != "" && ident == comp.IterVar2() {
					return e.mapValueStringMaxBytes(comp.IterRange())
				}
			} else if ident == comp.IterVar() || (comp.IterVar2() != "" && ident == comp.IterVar2()) {
				return e.derivedStringListMaxBytes(comp.IterRange(), depth+1)
			}
		}
		return e.derivedStringMaxBytes(elemExpr, depth+1)
	default:
		return DefaultMaxLength
	}
}

func (e *declTypeCostEstimator) mapKeyStringMaxBytes(mapExpr celast.Expr) uint64 {
	if rootIdent := extractRootIdent(mapExpr); rootIdent == nil || !e.localShadowIDs[rootIdent.ID()] {
		if path := extractExprPath(mapExpr); len(path) > 0 && e.isKnownRoot(path[0]) {
			keyPath := append(slices.Clone(path), pathSegKeys)
			if sz := e.EstimateSize(pathAstNode{pathParts: keyPath, nodeType: types.StringType}); sz != nil {
				return sz.Max
			}
		}
	}
	return DefaultMaxLength
}

func (e *declTypeCostEstimator) mapValueStringMaxBytes(mapExpr celast.Expr) uint64 {
	if rootIdent := extractRootIdent(mapExpr); rootIdent == nil || !e.localShadowIDs[rootIdent.ID()] {
		if path := extractExprPath(mapExpr); len(path) > 0 && e.isKnownRoot(path[0]) {
			valPath := append(slices.Clone(path), pathSegValues)
			if sz := e.EstimateSize(pathAstNode{pathParts: valPath, nodeType: types.StringType}); sz != nil {
				return sz.Max
			}
		}
	}
	return DefaultMaxLength
}

// derivedStringMaxBytes computes a sound upper bound on a string subexpression inside a
// derived list comprehension using cel-go's already-observed leaf sizes, literals, and
// strictly bounded operators (+, ?:, scalar string(), riti_* name/hash). Everything else
// fails closed to DefaultMaxLength (1.5 MiB).
func (e *declTypeCostEstimator) derivedStringMaxBytes(expr celast.Expr, depth int) uint64 {
	if expr == nil || depth > maxDerivedStringDepth {
		return DefaultMaxLength
	}
	if sz, ok := e.observedSizes[expr.ID()]; ok {
		return sz
	}
	if expr.Kind() == celast.LiteralKind {
		if s, ok := expr.AsLiteral().Value().(string); ok {
			return uint64(len(s))
		}
		return DefaultMaxLength
	}
	if rootIdent := extractRootIdent(expr); rootIdent == nil || !e.localShadowIDs[rootIdent.ID()] {
		if path := extractExprPath(expr); len(path) > 0 && e.isKnownRoot(path[0]) {
			if sz := e.EstimateSize(pathAstNode{pathParts: path, nodeType: types.StringType}); sz != nil {
				return sz.Max
			}
		}
	}
	if expr.Kind() == celast.IdentKind {
		if rng := e.iterVarByExprID[expr.ID()]; rng != nil {
			return e.derivedStringListMaxBytes(rng, depth+1)
		}
		if initExpr := e.bindInitByExprID[expr.ID()]; initExpr != nil {
			return e.derivedStringMaxBytes(initExpr, depth+1)
		}
	}
	if sz := e.estimateTypeCheckedSelectExpr(expr, types.StringType); sz != nil {
		return sz.Max
	}
	if expr.Kind() == celast.CallKind {
		call := expr.AsCall()
		args := call.Args()
		switch call.FunctionName() {
		case operators.Add:
			if len(args) == 2 {
				return satAdd(e.derivedStringMaxBytes(args[0], depth+1), e.derivedStringMaxBytes(args[1], depth+1))
			}
		case operators.Conditional:
			if len(args) == 3 {
				return max(e.derivedStringMaxBytes(args[1], depth+1), e.derivedStringMaxBytes(args[2], depth+1))
			}
		case "string":
			if len(args) == 1 {
				if t := e.exprTypes[args[0].ID()]; t != nil {
					switch t.Kind() {
					case types.IntKind, types.UintKind, types.BoolKind, types.DoubleKind:
						return 24
					case types.StringKind:
						return e.derivedStringMaxBytes(args[0], depth+1)
					}
				}
			}
		case "riti_hash":
			return 8
		case "riti_dns_label":
			return dnsLabelMaxLength
		case "riti_generate_name", "riti_generate_name_limit":
			return assumedStringLength
		}
	}
	return DefaultMaxLength
}

// comprehensionAppendedElem matches standard CEL list comprehension loop steps:
// `accu + [elem]` or `cond ? (accu + [elem]) : accu`, returning elem.
func comprehensionAppendedElem(step celast.Expr, accuVar string) (celast.Expr, bool) {
	if step == nil || step.Kind() != celast.CallKind {
		return nil, false
	}
	call := step.AsCall()
	if call.FunctionName() == operators.Conditional {
		args := call.Args()
		if len(args) != 3 || args[2] == nil || args[2].Kind() != celast.IdentKind || args[2].AsIdent() != accuVar {
			return nil, false
		}
		step = args[1]
		if step == nil || step.Kind() != celast.CallKind {
			return nil, false
		}
		call = step.AsCall()
	}
	args := call.Args()
	if call.FunctionName() != operators.Add || len(args) != 2 {
		return nil, false
	}
	if args[0] == nil || args[0].Kind() != celast.IdentKind || args[0].AsIdent() != accuVar {
		return nil, false
	}
	if args[1] == nil || args[1].Kind() != celast.ListKind || len(args[1].AsList().Elements()) != 1 {
		return nil, false
	}
	return args[1].AsList().Elements()[0], true
}
