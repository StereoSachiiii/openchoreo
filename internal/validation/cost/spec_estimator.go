// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package cost

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/checker"
	celast "github.com/google/cel-go/common/ast"
	"github.com/google/cel-go/common/operators"
	"github.com/google/cel-go/common/types"
	"k8s.io/apimachinery/pkg/runtime"
	apiservercel "k8s.io/apiserver/pkg/cel"

	"github.com/openriti-platform/openriti/internal/template"
)

// pathAstNode implements checker.AstNode for path-based and typed size lookups.
type pathAstNode struct {
	pathParts []string
	nodeType  *types.Type
}

var _ checker.AstNode = pathAstNode{}

func (p pathAstNode) Path() []string                      { return p.pathParts }
func (p pathAstNode) Type() *types.Type                   { return p.nodeType }
func (p pathAstNode) Expr() celast.Expr                   { return nil }
func (p pathAstNode) ComputedSize() *checker.SizeEstimate { return nil }

func newPathAstNode(path ...string) checker.AstNode {
	return pathAstNode{pathParts: path}
}

func newTypedAstNode(t *types.Type) checker.AstNode {
	return pathAstNode{nodeType: t}
}

// SpecEstimator accumulates worst-case CEL compute cost across a template CR spec.
//
// It enforces two ceilings configured through Option:
//   - expressionLimit applies to each CEL expression and each interpolated string.
//   - budget applies to each resource total and the cumulative spec total from Result.
type SpecEstimator struct {
	coster              *declTypeCostEstimator
	expressionLimit     uint64
	budget              uint64
	forEachLimit        uint64
	patchLimit          uint64
	totalPatchOps       uint64
	boundedPatchOps     uint64
	unboundedPatchCount uint64
	patchPath           string
	validations         *ResourceScope
	resources           []*ResourceScope
}

// NewSpecEstimator creates an estimator for a CR spec using the given root DeclTypes and budget options.
// Without options it uses DefaultCELExpressionLimit, DefaultCELRenderBudget, and DefaultCELForEachLimit.
func NewSpecEstimator(roots map[string]*apiservercel.DeclType, opts ...Option) *SpecEstimator {
	cfg := resolveBudgetConfig(opts)
	coster := newDeclTypeCostEstimator(roots)
	coster.listsRangeLimit = cfg.limits.ListsRangeLimit
	return &SpecEstimator{
		coster:          coster,
		expressionLimit: cfg.limits.ExpressionLimit,
		budget:          cfg.budget,
		forEachLimit:    cfg.limits.ForEachLimit,
		patchLimit:      cfg.limits.PatchLimit,
	}
}

// RecordPatchOps adds ops * multiplier to the template patch count, saturating at math.MaxUint64,
// while separately tracking bounded patch ops and unbounded patch occurrences for the update ratchet.
func (e *SpecEstimator) RecordPatchOps(path string, ops, multiplier uint64) {
	if e.patchPath == "" && path != "" {
		e.patchPath = path
	}
	if ops == 0 || multiplier == 0 {
		return
	}
	if ops == math.MaxUint64 || multiplier == math.MaxUint64 {
		e.unboundedPatchCount = satAdd(e.unboundedPatchCount, 1)
		e.totalPatchOps = math.MaxUint64
		return
	}
	delta := satMul(ops, multiplier)
	e.boundedPatchOps = satAdd(e.boundedPatchOps, delta)
	e.totalPatchOps = satAdd(e.totalPatchOps, delta)
}

// estimateCollectionSize computes the worst-case iteration count for a forEach collection expression.
// It wraps the expression in size(<expr>\n) and runs cel-go's checker.Cost so cel-go propagates
// bounds across literals, concatenation, ternaries, comprehensions, and custom functions.
func (e *SpecEstimator) estimateCollectionSize(env *cel.Env, rawExpr string) (uint64, []MissingBound) {
	ast, argID, ok := compileCollectionSize(env, rawExpr)
	if !ok || e == nil || e.coster == nil {
		return math.MaxUint64, nil
	}

	recCoster, rec := e.coster.withRecorder()
	recCoster.prepareAST(ast.NativeRep())
	capture := &collectionSizeCapture{CostEstimator: recCoster, targetID: argID}
	if _, err := env.EstimateCost(ast, capture); err != nil {
		return math.MaxUint64, nil
	}
	if capture.size == nil {
		return math.MaxUint64, rec.bounds
	}
	return capture.size.Max, rec.bounds
}

// compileCollectionSize compiles size(<expr>\n) and returns the AST and the node ID of <expr>
// so collectionSizeCapture ignores nested size() calls such as items.filter(x, size(x) > 0).
// The trailing newline prevents a trailing `//` comment in rawExpr from commenting out `)`.
func compileCollectionSize(env *cel.Env, rawExpr string) (*cel.Ast, int64, bool) {
	if env == nil {
		return nil, 0, false
	}
	ast, issues := env.Compile(fmt.Sprintf("size(%s\n)", UnwrapCEL(rawExpr)))
	if issues.Err() != nil {
		return nil, 0, false
	}
	argID, ok := collectionSizeArgID(ast.NativeRep())
	return ast, argID, ok
}

// collectionSizeArgID returns the argument node ID of the outer size(<expr>) call.
// It rejects non-collection types such as strings, where size() returns character length.
func collectionSizeArgID(checked *celast.AST) (int64, bool) {
	root := checked.Expr()
	if root.Kind() != celast.CallKind || len(root.AsCall().Args()) != 1 {
		return 0, false
	}
	arg := root.AsCall().Args()[0]
	if !isCollectionType(checked.GetType(arg.ID())) {
		return 0, false
	}
	return arg.ID(), true
}

func isCollectionType(t *types.Type) bool {
	if t == nil {
		return false
	}
	switch t.Kind() {
	case types.ListKind, types.MapKind, types.DynKind:
		return true
	default:
		return false
	}
}

// collectionSizeCapture wraps declTypeCostEstimator to intercept the outer `size(<expr>)` call
// during env.EstimateCost and record the worst-case SizeEstimate of `<expr>`.
type collectionSizeCapture struct {
	checker.CostEstimator
	targetID int64
	size     *checker.SizeEstimate
}

func (c *collectionSizeCapture) declTypeEstimator() *declTypeCostEstimator {
	if u, ok := c.CostEstimator.(declTypeEstimatorUnwrapper); ok {
		return u.declTypeEstimator()
	}
	return nil
}

func (c *collectionSizeCapture) EstimateCallCost(
	function, overloadID string,
	target *checker.AstNode,
	args []checker.AstNode,
) *checker.CallEstimate {
	if c.matchesTarget(function, args) {
		c.size = resolveNodeSize(args[0], c.CostEstimator)
	}
	return c.CostEstimator.EstimateCallCost(function, overloadID, target, args)
}

func (c *collectionSizeCapture) matchesTarget(function string, args []checker.AstNode) bool {
	if function != "size" || len(args) != 1 {
		return false
	}
	expr := args[0].Expr()
	return expr != nil && expr.ID() == c.targetID
}

// resolveNodeSize returns cel-go's ComputedSize when present, and falls back to
// EstimateSize on est for schema paths.
func resolveNodeSize(node checker.AstNode, est checker.CostEstimator) *checker.SizeEstimate {
	if sz := node.ComputedSize(); sz != nil {
		return sz
	}
	return est.EstimateSize(node)
}

// AddValidation estimates a spec.validations or spec.preRenderValidations rule and records
// it under the synthetic "validations" resource.
func (e *SpecEstimator) AddValidation(env *cel.Env, fieldPath, rawExpr string) {
	if rawExpr == "" {
		return
	}
	if e.validations == nil {
		e.validations = e.SyntheticResource("validations")
	}
	e.validations.AddExpr(env, fieldPath, rawExpr)
}

// Resource starts a named user resource scope with a default loop bound of 1.
func (e *SpecEstimator) Resource(id string) *ResourceScope {
	return e.newResourceScope(id, false)
}

// SyntheticResource starts a named non-user scope (e.g. validations, spec.urls, traits[i],
// postRenderValidations[i]) separated from user ResourceTemplate IDs in update ratchet checks.
func (e *SpecEstimator) SyntheticResource(id string) *ResourceScope {
	return e.newResourceScope(id, true)
}

func (e *SpecEstimator) newResourceScope(id string, synthetic bool) *ResourceScope {
	r := &ResourceScope{
		id:        id,
		synthetic: synthetic,
		est:       e,
		loopBound: 1,
		coster:    e.coster,
	}
	e.resources = append(e.resources, r)
	return r
}

// Result finalizes all resources, enforces forEachLimit and patchLimit, and applies the cumulative budget.
func (e *SpecEstimator) Result() TemplateEstimate {
	var (
		resEstimates       = make([]ResourceEstimate, 0, len(e.resources))
		violations         []Violation
		totalCost          uint64
		totalExpansions    uint64
		boundedExpansions  uint64
		unboundedLoopCount uint64
		anyOverBudget      bool
	)

	for _, r := range e.resources {
		rEst := r.build(e.budget)
		resEstimates = append(resEstimates, rEst)
		if rEst.Verdict == VerdictOverBudget {
			anyOverBudget = true
		}
		totalCost = satAdd(totalCost, rEst.TotalCost)
		if r.hasLoop {
			totalExpansions = satAdd(totalExpansions, rEst.LoopBound)
			if rEst.LoopBound == math.MaxUint64 {
				unboundedLoopCount = satAdd(unboundedLoopCount, 1)
			} else {
				boundedExpansions = satAdd(boundedExpansions, rEst.LoopBound)
			}
		}

		violations = append(violations, r.violations(rEst, e.expressionLimit)...)
	}

	forEachCap := e.forEachLimit
	if forEachCap == 0 {
		forEachCap = DefaultCELForEachLimit
	}
	if totalExpansions > forEachCap {
		anyOverBudget = true
		violations = append(violations, buildRenderCapViolation(e.resources, totalExpansions, forEachCap))
	}
	if e.patchLimit > 0 && e.totalPatchOps > e.patchLimit {
		anyOverBudget = true
		violations = append(violations, Violation{
			Key:       "template:patchCap",
			Kind:      ViolationKindPatchCap,
			FieldPath: e.patchPath,
			Limit:     e.patchLimit,
			Actual:    e.totalPatchOps,
		})
	}

	if totalCost > e.budget {
		var missing []MissingBound
		for _, re := range resEstimates {
			for _, expr := range re.Expressions {
				missing = append(missing, expr.MissingBounds...)
			}
		}
		violations = append(violations, Violation{
			Key:           "template:budget",
			Kind:          ViolationKindTotalBudget,
			Actual:        totalCost,
			Limit:         e.budget,
			MissingBounds: dedupMissingBounds(missing),
		})
	}

	boundedCost, unboundedCount := summarizeBoundedAndUnbounded(resEstimates)

	return TemplateEstimate{
		TotalCost:                totalCost,
		BoundedTotalCost:         boundedCost,
		UnboundedCount:           unboundedCount,
		TotalForEachExpansions:   totalExpansions,
		BoundedForEachExpansions: boundedExpansions,
		UnboundedForEachCount:    unboundedLoopCount,
		TotalPatchOps:            e.totalPatchOps,
		BoundedPatchOps:          e.boundedPatchOps,
		UnboundedPatchCount:      e.unboundedPatchCount,
		Verdict:                  budgetVerdict(totalCost, e.budget, anyOverBudget),
		Resources:                resEstimates,
		Violations:               violations,
	}
}

func effectiveBodyExecs(res ResourceEstimate) (uint64, bool) {
	loopMul := uint64(1)
	if res.HasLoop {
		if res.LoopBound == math.MaxUint64 {
			return 0, true
		}
		loopMul = res.LoopBound
	}
	if res.BodyMultiplier == math.MaxUint64 {
		return 0, true
	}
	if res.BodyMultiplier > 1 {
		loopMul = satMul(loopMul, res.BodyMultiplier)
	}
	return loopMul, false
}

func summarizeBoundedAndUnbounded(resources []ResourceEstimate) (boundedCost, unboundedCount uint64) {
	for _, res := range resources {
		loopUnbounded := res.HasLoop && res.LoopBound == math.MaxUint64
		bodyMultUnbounded := res.BodyMultiplier == math.MaxUint64
		if loopUnbounded {
			unboundedCount++
		}
		if bodyMultUnbounded {
			unboundedCount++
		}
		bodyMul := uint64(1)
		if res.HasLoop && !loopUnbounded {
			bodyMul = res.LoopBound
		}
		if res.BodyMultiplier > 1 && !bodyMultUnbounded {
			bodyMul = satMul(bodyMul, res.BodyMultiplier)
		}
		for _, expr := range res.Expressions {
			if expr.Cost == math.MaxUint64 {
				// Avoid double-counting an unbounded forEach loop whose LoopBound==MaxUint64
				// already incremented unboundedCount above.
				if expr.IsLoopExpr && loopUnbounded {
					continue
				}
				unboundedCount++
				continue
			}
			mul := bodyMul
			if expr.Unlooped {
				mul = 1
			}
			boundedCost = satAdd(boundedCost, satMul(expr.Cost, mul))
		}
	}
	return boundedCost, unboundedCount
}

func buildRenderCapViolation(resources []*ResourceScope, totalExpansions, forEachCap uint64) Violation {
	v := Violation{
		Key:    "template:renderCap",
		Kind:   ViolationKindRenderCap,
		Actual: totalExpansions,
		Limit:  forEachCap,
	}
	var maxBound uint64
	var missing []MissingBound
	for _, r := range resources {
		if !r.hasLoop || r.loopExprEst == nil {
			continue
		}
		if v.Expression == "" || r.loopBound > maxBound {
			maxBound = r.loopBound
			v.Expression = r.loopExprEst.Expression
			v.FieldPath = r.loopExprEst.FieldPath
			v.HasSchemaRoot = r.loopExprEst.HasSchemaRoot
		}
		missing = append(missing, r.loopExprEst.MissingBounds...)
	}
	v.MissingBounds = dedupMissingBounds(missing)
	return v
}

func dedupMissingBounds(bounds []MissingBound) []MissingBound {
	if len(bounds) <= 1 {
		return bounds
	}
	seen := make(map[string]bool, len(bounds))
	out := make([]MissingBound, 0, len(bounds))
	for _, mb := range bounds {
		key := mb.FieldPath + ":" + mb.MissingLimit
		if !seen[key] {
			seen[key] = true
			out = append(out, mb)
		}
	}
	return out
}

// estimateExpr unwraps ${...}, compiles the expression against env, and estimates its cost
// with coster. Expressions that fail to compile or fail cost estimation receive math.MaxUint64
// and VerdictOverBudget.
func (e *SpecEstimator) estimateExpr(env *cel.Env, coster *declTypeCostEstimator, fieldPath, rawExpr string) ExpressionEstimate {
	expr := UnwrapCEL(rawExpr)
	if coster == nil {
		coster = e.coster
	}

	recCoster, rec := coster.withRecorder()
	ast, issues := env.Compile(expr)
	if issues != nil && issues.Err() != nil {
		return unboundedExpressionEstimate(fieldPath, expr)
	}
	recCoster.prepareAST(ast.NativeRep())
	hasSchemaRef := recCoster.exprReferencesSchemaRoot(ast.NativeRep().Expr())
	est, err := env.EstimateCost(ast, recCoster)
	if err != nil {
		res := unboundedExpressionEstimate(fieldPath, expr)
		res.HasSchemaRoot = hasSchemaRef
		return res
	}

	return ExpressionEstimate{
		FieldPath:     fieldPath,
		Expression:    expr,
		Cost:          est.Max,
		Verdict:       budgetVerdict(est.Max, e.expressionLimit, false),
		MissingBounds: dedupMissingBounds(rec.bounds),
		HasSchemaRoot: hasSchemaRef,
	}
}

// walkTemplate extracts and estimates all CEL expressions inside a runtime.RawExtension.
// If the raw bytes are not valid JSON, they are treated as a single string.
func (e *SpecEstimator) walkTemplate(raw *runtime.RawExtension, path string, env *cel.Env, coster *declTypeCostEstimator) []ExpressionEstimate {
	if raw == nil || len(raw.Raw) == 0 {
		return nil
	}
	var data any
	if err := json.Unmarshal(raw.Raw, &data); err != nil {
		data = string(raw.Raw)
	}
	w := templateWalker{est: e, env: env, coster: coster}
	w.walk(data, path)
	return w.out
}

// ResourceScope accumulates expressions belonging to a single ResourceTemplate or spec entry.
type ResourceScope struct {
	id          string
	synthetic   bool
	est         *SpecEstimator
	coster      *declTypeCostEstimator
	whenExprs   []ExpressionEstimate
	hasLoop     bool
	loopBound   uint64
	bodyMult    uint64
	loopExprEst *ExpressionEstimate
	bodyExprs   []ExpressionEstimate
}

// ScaleBodyMultiplier multiplies the body execution count by mult (for example,
// when a postRenderValidation runs once per matching rendered resource) without
// counting toward forEach expansion caps.
func (r *ResourceScope) ScaleBodyMultiplier(mult uint64) {
	if mult <= 1 {
		return
	}
	if r.bodyMult == 0 {
		r.bodyMult = 1
	}
	r.bodyMult = satMul(r.bodyMult, mult)
}

// resolveForEachSource parses rawExpr, detects whether it references any schema root,
// unwraps element-preserving calls/macros (.filter, .distinct, .sort, .sortBy, .reverse,
// .orValue, .flatten), and walks rootTypes to return:
//   - elemDT: the DeclType of each iterated item (KeyType for map.filter(), ElemType otherwise)
//   - elemSchemaPath: originating schema path for MissingBounds reporting (nil if unpathed)
//   - fromSchema: true whenever rawExpr references a schema root (even when unpathed)
//   - fromMapKeys: true when map.filter(...) produces a list of map keys rather than MapEntry
func (e *SpecEstimator) resolveForEachSource(env *cel.Env, rawExpr string) (*apiservercel.DeclType, []string, bool, bool) {
	if e == nil || e.coster == nil || env == nil {
		return nil, nil, false, false
	}
	parsed, issues := env.Parse(UnwrapCEL(rawExpr))
	if issues != nil && issues.Err() != nil {
		return nil, nil, false, false
	}
	rootExpr := parsed.NativeRep().Expr()
	fromSchema := e.coster.exprReferencesSchemaRoot(rootExpr)

	unwrapped, flattenDepth, unwrappedFilter := unwrapElementPreservingWithDepth(rootExpr)
	path := extractExprPath(unwrapped)
	if len(path) == 0 {
		return nil, nil, fromSchema, false
	}
	for range flattenDepth {
		path = append(path, pathSegItems)
	}
	root := e.coster.rootTypes[path[0]]
	if root == nil {
		return nil, nil, fromSchema, false
	}
	node := walkDeclType(root, path[1:])
	if node == nil || (!node.IsList() && !node.IsMap()) {
		return nil, nil, fromSchema, false
	}
	if node.IsMap() && unwrappedFilter {
		// In CEL, map.filter(k, pred) returns a list of map KEYS (not map values!).
		keyDT := node.KeyType
		if keyDT == nil {
			keyDT = apiservercel.StringType
		}
		return keyDT, nil, fromSchema || e.coster.isSchemaRoot(path[0]), true
	}
	var elemSchemaPath []string
	if e.coster.isSchemaRoot(path[0]) {
		fromSchema = true
		elemSeg := pathSegItems
		if node.IsMap() {
			elemSeg = pathSegValues
		}
		if _, fullPath, _ := e.coster.resolveSchemaRecordPath(path[0], path, root); len(fullPath) > 0 {
			elemSchemaPath = append(append([]string(nil), fullPath...), elemSeg)
		}
	}
	return node.ElemType, elemSchemaPath, fromSchema, false
}

const maxFlattenUnwrapDepth = 64

func unwrapElementPreservingWithDepth(expr celast.Expr) (celast.Expr, int, bool) {
	depth := 0
	unwrappedFilter := false
	for expr != nil {
		if expr.Kind() == celast.CallKind {
			call := expr.AsCall()
			if call.IsMemberFunction() && call.FunctionName() == "flatten" {
				d := 1
				if len(call.Args()) == 1 {
					if call.Args()[0].Kind() != celast.LiteralKind {
						return expr, depth, unwrappedFilter
					}
					v, ok := call.Args()[0].AsLiteral().Value().(int64)
					if !ok || v < 0 || v > maxFlattenUnwrapDepth {
						return expr, depth, unwrappedFilter
					}
					d = int(v)
				}
				depth = min(depth+d, maxFlattenUnwrapDepth)
				expr = call.Target()
				continue
			}
		}
		if next, isFilter, ok := stepElementPreserving(expr); ok {
			if isFilter {
				unwrappedFilter = true
			}
			expr = next
			continue
		}
		return expr, depth, unwrappedFilter
	}
	return nil, depth, unwrappedFilter
}

func unwrapElementPreserving(expr celast.Expr) celast.Expr {
	inner, _, _ := unwrapElementPreservingWithDepth(expr)
	return inner
}

func stepElementPreserving(expr celast.Expr) (celast.Expr, bool, bool) {
	switch expr.Kind() {
	case celast.CallKind:
		call := expr.AsCall()
		if !call.IsMemberFunction() {
			return nil, false, false
		}
		switch call.FunctionName() {
		case "distinct", "sort", "reverse", "slice":
			return call.Target(), false, true
		case fnOrValue:
			if isEmptyOrLiteralFallback(call.Args()) {
				return call.Target(), false, true
			}
		}
	case celast.ComprehensionKind:
		return unwrapPreservingComprehension(expr.AsComprehension())
	}
	return nil, false, false
}

func unwrapPreservingComprehension(comp celast.ComprehensionExpr) (celast.Expr, bool, bool) {
	// .filter(x, pred) expands to a list comprehension whose LoopStep is
	// `pred ? (accu + [iterVar]) : accu`, unlike 3-arg .map(x, pred, transform).
	if comp.AccuInit().Kind() == celast.ListKind &&
		comp.LoopStep().Kind() == celast.CallKind &&
		comp.LoopStep().AsCall().FunctionName() == operators.Conditional &&
		isFilterLoopStep(comp.LoopStep().AsCall(), comp.AccuVar(), comp.IterVar()) {
		return comp.IterRange(), true, true
	}
	// .sortBy(x, key) expands to a comprehension whose Result calls `@sortByAssociatedKeys` on AccuInit.
	if comp.Result().Kind() == celast.CallKind &&
		comp.Result().AsCall().FunctionName() == "@sortByAssociatedKeys" {
		return comp.AccuInit(), false, true
	}
	return nil, false, false
}

func isFilterLoopStep(cond celast.CallExpr, accuVar, iterVar string) bool {
	args := cond.Args()
	if len(args) != 3 {
		return false
	}
	return isAccuAppendIter(args[1], accuVar, iterVar) && args[2].Kind() == celast.IdentKind && args[2].AsIdent() == accuVar
}

func isAccuAppendIter(expr celast.Expr, accuVar, iterVar string) bool {
	if expr.Kind() != celast.CallKind || expr.AsCall().FunctionName() != operators.Add {
		return false
	}
	args := expr.AsCall().Args()
	if len(args) != 2 {
		return false
	}
	if args[0].Kind() != celast.IdentKind || args[0].AsIdent() != accuVar {
		return false
	}
	if args[1].Kind() != celast.ListKind || len(args[1].AsList().Elements()) != 1 {
		return false
	}
	el := args[1].AsList().Elements()[0]
	return el.Kind() == celast.IdentKind && el.AsIdent() == iterVar
}

// SetForEach evaluates a forEach collection expression, records its loop bound and expression
// cost on this resource, and binds the loop variable on a child coster for body expressions.
// It returns 1 when rawExpr is empty, or math.MaxUint64 when the loop is unbounded.
func (r *ResourceScope) SetForEach(
	env *cel.Env,
	fieldPath, rawExpr, varName string,
	varType *apiservercel.DeclType,
) uint64 {
	if rawExpr == "" {
		return 1
	}
	inner := UnwrapCEL(rawExpr)
	forEst := r.est.estimateExpr(env, r.est.coster, fieldPath, inner)
	forEst.Unlooped = true
	forEst.IsLoopExpr = true
	bound, sizeMissing := r.est.estimateCollectionSize(env, inner)
	if len(sizeMissing) > 0 {
		forEst.MissingBounds = dedupMissingBounds(append(forEst.MissingBounds, sizeMissing...))
	}
	r.hasLoop = true
	r.loopBound = bound
	r.loopExprEst = &forEst
	r.bindLoopVar(env, inner, varName, varType)
	return bound
}

func (r *ResourceScope) bindLoopVar(env *cel.Env, inner, varName string, varType *apiservercel.DeclType) {
	// Preserve schema element bounds such as list<string> maxLength or list<list<T>> maxItems
	// when varType is nil or an unbounded DeclType of the same kind, without overwriting a
	// MapEntry wrapper on a map forEach. Preserve schema-root status even when the forEach
	// expression is unpathed (e.g. .map(), +, ternary) so unbounded strings stay 1.5 MiB.
	elemDT, elemSchemaPath, fromSchema, fromMapKeys := r.est.resolveForEachSource(env, inner)
	if elemDT != nil {
		if varType == nil || (varType.MaxElements == 0 && elemDT.MaxElements != 0 && sameCELKind(varType, elemDT)) {
			varType = elemDT
		} else if varType.TypeName() == "MapEntry" && !fromMapKeys {
			varType = bindMapEntryValueType(varType, elemDT, fromSchema)
		}
	} else if varType != nil && varType.TypeName() == "MapEntry" && fromSchema {
		varType = unbindMapEntryKey(varType)
	}
	if varName == "" {
		varName = "item"
	}
	if varType == nil {
		// Bind unresolvable forEach sources as DynType instead of leaving rootTypes[varName] nil,
		// which would fall back to 253 bytes for loop-variable strings.
		r.coster = r.est.coster.withRootType(varName, apiservercel.DynType, nil, fromSchema)
		return
	}
	r.coster = r.est.coster.withRootType(varName, varType, elemSchemaPath, fromSchema)
}

func sameCELKind(a, b *apiservercel.DeclType) bool {
	ac, bc := a.CelType(), b.CelType()
	return ac != nil && bc != nil && ac.Kind() == bc.Kind()
}

func unbindMapEntryKey(mapEntry *apiservercel.DeclType) *apiservercel.DeclType {
	keyField, ok := mapEntry.Fields["key"]
	if !ok || keyField == nil || keyField.Type == nil || keyField.Type.MaxElements == 0 {
		return mapEntry
	}
	fields := make(map[string]*apiservercel.DeclField, len(mapEntry.Fields))
	maps.Copy(fields, mapEntry.Fields)
	fields["key"] = apiservercel.NewDeclField("key", apiservercel.StringType, keyField.Required, nil, nil)
	return apiservercel.NewObjectType("MapEntry", fields)
}

func bindMapEntryValueType(mapEntry, elemDT *apiservercel.DeclType, isSchemaMap bool) *apiservercel.DeclType {
	valField, hasVal := mapEntry.Fields["value"]
	needsVal := hasVal && valField != nil && valField.Type != nil &&
		(isDynDeclType(valField.Type) || (valField.Type.MaxElements == 0 && elemDT.MaxElements != 0 && sameCELKind(valField.Type, elemDT)))
	if !needsVal && !isSchemaMap {
		return mapEntry
	}
	fields := make(map[string]*apiservercel.DeclField, len(mapEntry.Fields))
	maps.Copy(fields, mapEntry.Fields)
	if needsVal {
		fields["value"] = apiservercel.NewDeclField("value", elemDT, valField.Required, nil, nil)
	}
	// OpenAPI v3 schema maps do not constrain JSON key lengths to 253 bytes;
	// keep platform map keys bounded, but unbind schema map keys.
	if isSchemaMap {
		if keyField, ok := mapEntry.Fields["key"]; ok && keyField != nil {
			fields["key"] = apiservercel.NewDeclField("key", apiservercel.StringType, keyField.Required, nil, nil)
		}
	}
	return apiservercel.NewObjectType("MapEntry", fields)
}

// AddWhen adds an unlooped includeWhen or when precondition.
func (r *ResourceScope) AddWhen(env *cel.Env, fieldPath, rawExpr string) {
	if rawExpr == "" {
		return
	}
	est := r.est.estimateExpr(env, r.est.coster, fieldPath, rawExpr)
	est.Unlooped = true
	r.whenExprs = append(r.whenExprs, est)
}

// AddExpr adds a single expression evaluated in the resource body.
func (r *ResourceScope) AddExpr(env *cel.Env, fieldPath, rawExpr string) {
	if rawExpr == "" {
		return
	}
	est := r.est.estimateExpr(env, r.coster, fieldPath, rawExpr)
	r.bodyExprs = append(r.bodyExprs, est)
}

// AddTemplatedString walks a string that may contain ${...} CEL expressions, such as a
// JSONPatch path, and adds each discovered expression to the resource body.
func (r *ResourceScope) AddTemplatedString(env *cel.Env, fieldPath, s string) {
	if s == "" {
		return
	}
	w := templateWalker{est: r.est, env: env, coster: r.coster}
	w.walkString(s, fieldPath)
	r.bodyExprs = append(r.bodyExprs, w.out...)
}

// AddTemplate walks a JSON template and adds all discovered expressions evaluated in the resource body.
func (r *ResourceScope) AddTemplate(env *cel.Env, fieldPath string, raw *runtime.RawExtension) {
	if raw == nil || len(raw.Raw) == 0 {
		return
	}
	exprs := r.est.walkTemplate(raw, fieldPath, env, r.coster)
	r.bodyExprs = append(r.bodyExprs, exprs...)
}

func (r *ResourceScope) build(budget uint64) ResourceEstimate {
	out := ResourceEstimate{
		ID:             r.id,
		Synthetic:      r.synthetic,
		HasLoop:        r.hasLoop,
		LoopBound:      r.loopBound,
		BodyMultiplier: r.bodyMult,
	}

	anyOverBudget := r.loopBound == math.MaxUint64 || r.bodyMult == math.MaxUint64

	var whenCost uint64
	for _, we := range r.whenExprs {
		out.Expressions = append(out.Expressions, we)
		whenCost = satAdd(whenCost, we.Cost)
	}

	var forEachCost uint64
	if r.loopExprEst != nil {
		loopExpr := *r.loopExprEst
		loopExpr.IsLoopExpr = true
		if r.loopBound == math.MaxUint64 {
			loopExpr.Cost = math.MaxUint64
			loopExpr.Verdict = VerdictOverBudget
		}
		out.Expressions = append(out.Expressions, loopExpr)
		forEachCost = loopExpr.Cost
	}

	var bodyCost uint64
	for _, be := range r.bodyExprs {
		out.Expressions = append(out.Expressions, be)
		bodyCost = satAdd(bodyCost, be.Cost)
	}

	for _, expr := range out.Expressions {
		if expr.Verdict == VerdictOverBudget {
			anyOverBudget = true
		}
	}

	bodyExecs := out.LoopBound
	if r.bodyMult > 1 {
		bodyExecs = satMul(bodyExecs, r.bodyMult)
	}
	out.TotalCost = satAdd(satAdd(whenCost, forEachCost), satMul(bodyExecs, bodyCost))
	out.Verdict = budgetVerdict(out.TotalCost, budget, anyOverBudget)
	return out
}

func (r *ResourceScope) violations(rEst ResourceEstimate, exprLimit uint64) []Violation {
	var viols []Violation
	for _, expr := range rEst.Expressions {
		if expr.Verdict == VerdictOverBudget || (exprLimit > 0 && expr.Cost > exprLimit) {
			viols = append(viols, Violation{
				Key:           fmt.Sprintf("expr:%s:%s", r.id, expr.FieldPath),
				Kind:          ViolationKindExprOverBudget,
				ResourceID:    r.id,
				FieldPath:     expr.FieldPath,
				Expression:    expr.Expression,
				Actual:        expr.Cost,
				Limit:         exprLimit,
				MissingBounds: expr.MissingBounds,
				HasSchemaRoot: expr.HasSchemaRoot,
			})
		}
	}
	return viols
}

// templateWalker holds the inputs and collected estimates for one JSON template walk.
type templateWalker struct {
	est    *SpecEstimator
	env    *cel.Env
	coster *declTypeCostEstimator
	out    []ExpressionEstimate
}

func (w *templateWalker) walk(data any, path string) {
	switch v := data.(type) {
	case string:
		w.walkString(v, path)
	case map[string]any:
		w.walkMap(v, path)
	case []any:
		w.walkList(v, path)
	}
}

func (w *templateWalker) estimate(expr, path string) ExpressionEstimate {
	return w.est.estimateExpr(w.env, w.coster, path, expr)
}

// walkString estimates the CEL expressions embedded in a string value.
// A standalone "${expr}" yields that expression's estimate.
// An interpolated string such as "prefix ${a} middle ${b}" yields one combined estimate
// equal to the sum of inner costs plus InterpolationBaseCharge per expression.
func (w *templateWalker) walkString(s, path string) {
	matches, err := template.FindCELExpressions(s)
	if err != nil {
		w.out = append(w.out, unboundedExpressionEstimate(path, s))
		return
	}
	if len(matches) == 0 {
		return
	}
	if len(matches) == 1 && strings.TrimSpace(s) == matches[0].FullExpr {
		w.out = append(w.out, w.estimate(matches[0].InnerExpr, path))
		return
	}

	totalCost := uint64(len(matches)) * InterpolationBaseCharge
	anyOverBudget := false
	hasSchemaRef := false
	var missing []MissingBound
	for _, m := range matches {
		est := w.estimate(m.InnerExpr, path)
		totalCost = satAdd(totalCost, est.Cost)
		missing = append(missing, est.MissingBounds...)
		if est.Verdict == VerdictOverBudget {
			anyOverBudget = true
		}
		if est.HasSchemaRoot {
			hasSchemaRef = true
		}
	}

	w.out = append(w.out, ExpressionEstimate{
		FieldPath:     path,
		Expression:    s,
		Cost:          totalCost,
		Verdict:       budgetVerdict(totalCost, w.est.expressionLimit, anyOverBudget),
		MissingBounds: dedupMissingBounds(missing),
		HasSchemaRoot: hasSchemaRef,
	})
}

// walkMap estimates CEL expressions in map keys such as "${name}" and recurses into values
// in sorted key order for deterministic output.
func (w *templateWalker) walkMap(m map[string]any, path string) {
	for _, key := range slices.Sorted(maps.Keys(m)) {
		if strings.Contains(key, "${") {
			w.walkString(key, fmt.Sprintf("%s[key:%s]", path, key))
		}
		w.walk(m[key], path+"."+key)
	}
}

func (w *templateWalker) walkList(list []any, path string) {
	for i, elem := range list {
		w.walk(elem, ItemPath(path, i, ""))
	}
}

func unboundedExpressionEstimate(fieldPath, expr string) ExpressionEstimate {
	return ExpressionEstimate{
		FieldPath:  fieldPath,
		Expression: expr,
		Cost:       math.MaxUint64,
		Verdict:    VerdictOverBudget,
	}
}

// ItemPath returns "<list>[<key>]" when key is non-empty, or "<list>[<index>]" otherwise.
// For example, ItemPath("spec.resources", 0, "db") returns "spec.resources[db]".
func ItemPath(list string, index int, key string) string {
	if key != "" {
		return fmt.Sprintf("%s[%s]", list, key)
	}
	return fmt.Sprintf("%s[%d]", list, index)
}

// UnwrapCEL strips an enclosing ${...} wrapper only when the entire trimmed string is one expression.
func UnwrapCEL(s string) string {
	trimmed := strings.TrimSpace(s)
	matches, err := template.FindCELExpressions(trimmed)
	if err == nil && len(matches) == 1 && matches[0].FullExpr == trimmed {
		return strings.TrimSpace(matches[0].InnerExpr)
	}
	return trimmed
}

// satAdd performs saturating uint64 addition.
func satAdd(a, b uint64) uint64 {
	if a > math.MaxUint64-b {
		return math.MaxUint64
	}
	return a + b
}

// satMul performs saturating uint64 multiplication.
func satMul(a, b uint64) uint64 {
	if a == 0 || b == 0 {
		return 0
	}
	if a > math.MaxUint64/b {
		return math.MaxUint64
	}
	return a * b
}
