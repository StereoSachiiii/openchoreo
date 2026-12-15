// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package cost

import (
	"fmt"
	"math"
	"slices"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/checker"
	celast "github.com/google/cel-go/common/ast"
	"github.com/google/cel-go/common/operators"
	"github.com/google/cel-go/common/types"
	apiservercel "k8s.io/apiserver/pkg/cel"

	"github.com/openchoreo/openchoreo/internal/limits"
)

// declTypeCostEstimator answers the two questions cel-go's static cost checker asks:
//
//   - EstimateSize:     how big can this collection or string be?
//   - EstimateCallCost: how much does this function call cost?
//
// Sizes come from the schema-derived DeclType tree (maxItems, maxLength, ...), so a template's
// cost is only as tight as the bounds its author declared in openAPIV3Schema.
type declTypeCostEstimator struct {
	// rootTypes maps each CEL variable (parameters, environmentConfigs, ...) to its type tree.
	rootTypes map[string]*apiservercel.DeclType
	// schemaRoots tracks loop variables derived from parameters/environmentConfigs so unbounded
	// fields inside forEach bodies still use schema physical fallback instead of 253-byte platform strings.
	schemaRoots map[string]bool
	// recorder optionally captures missing schema bounds encountered during size estimation.
	recorder *missingBoundsRecorder
}

type missingBoundsRecorder struct {
	seen   map[string]bool
	bounds []MissingBound
}

var _ checker.CostEstimator = &declTypeCostEstimator{}

// Size ceilings used when a schema declares no bound of its own.
const (
	// MaxObjectSizeBytes is the assumed ceiling for missing bounds: 1.5 MiB (etcd's default
	// request limit). Explicit author bounds are clamped against maxDeclaredObjectSizeBytes (3 MiB,
	// matching kube-apiserver's request body limit) so clusters with larger etcd limits are not
	// underestimated.
	MaxObjectSizeBytes         int64 = 3 * 1024 * 1024 / 2
	maxDeclaredObjectSizeBytes int64 = 3 * 1024 * 1024

	// DefaultMaxLength bounds a string: the object ceiling minus its enclosing "".
	DefaultMaxLength uint64 = uint64(MaxObjectSizeBytes - 2)

	// DefaultMaxProperties bounds a map/object: the object ceiling divided by the
	// smallest possible JSON entry (`"":"",` = 5 bytes).
	DefaultMaxProperties uint64 = uint64((MaxObjectSizeBytes - 2) / 5)

	// assumedStringLength is the size given to a platform string that has no declared maxLength
	// (a Kubernetes DNS-subdomain name, 253 chars).
	assumedStringLength uint64 = uint64(limits.MaxKubernetesNameLength)

	dnsLabelMaxLength uint64 = uint64(limits.MaxDNSLabelLength)

	pathSegItems = "@items"
)

// newDeclTypeCostEstimator creates a size and cost estimator backed by the registered DeclTypes.
func newDeclTypeCostEstimator(roots map[string]*apiservercel.DeclType) *declTypeCostEstimator {
	return &declTypeCostEstimator{rootTypes: roots}
}

// withRootType returns a copy of the estimator with one extra (or overridden) root type.
// It is used to bind a forEach loop variable.
func (e *declTypeCostEstimator) withRootType(name string, t *apiservercel.DeclType, fromSchema bool) *declTypeCostEstimator {
	roots := make(map[string]*apiservercel.DeclType, len(e.rootTypes)+1)
	for k, v := range e.rootTypes {
		roots[k] = v
	}
	roots[name] = t

	var sRoots map[string]bool
	if fromSchema || len(e.schemaRoots) > 0 {
		sRoots = make(map[string]bool, len(e.schemaRoots)+1)
		for k, v := range e.schemaRoots {
			sRoots[k] = v
		}
		if fromSchema {
			sRoots[name] = true
		}
	}
	return &declTypeCostEstimator{rootTypes: roots, schemaRoots: sRoots, recorder: e.recorder}
}

// withRecorder returns a copy of the estimator with a fresh missing bounds recorder.
func (e *declTypeCostEstimator) withRecorder() (*declTypeCostEstimator, *missingBoundsRecorder) {
	rec := &missingBoundsRecorder{seen: make(map[string]bool)}
	est := &declTypeCostEstimator{
		rootTypes:   e.rootTypes,
		schemaRoots: e.schemaRoots,
		recorder:    rec,
	}
	return est, rec
}

func (e *declTypeCostEstimator) isSchemaRoot(root string) bool {
	return root == rootParameters || root == rootEnvironmentConfigs || e.schemaRoots[root]
}

// EstimateSize returns the largest size the node at element.Path() can have, or nil if unknown.
//
// The path's first segment names a root variable, and the rest walks down into it, e.g.
// ["parameters", "routes"] is parameters.routes. Resolution runs in 3 clear steps:
//
//  1. Unpathed node (len(path) == 0): intermediate comprehension/function result.
//  2. resource.* root:                rendered output in post-render validations.
//  3. DeclType tree walk:             resolves author schemas (parameters, environmentConfigs)
//     and reflected platform context structs (workload, configurations, metadata, derived, ...)
//     from e.rootTypes via walkDeclType.
func (e *declTypeCostEstimator) EstimateSize(element checker.AstNode) *checker.SizeEstimate {
	if element == nil {
		return nil
	}

	path := element.Path()
	if len(path) == 0 || (path[0] != "resource" && e.rootTypes[path[0]] == nil) {
		if recovered := extractExprPath(element.Expr()); len(recovered) > 0 {
			path = recovered
		}
	}
	if len(path) == 0 {
		return estimateUnpathedNodeSize(element)
	}

	root := path[0]
	if root == "resource" {
		return estimateResourceNodeSize(element.Type())
	}

	rootType := e.rootTypes[root]
	if rootType == nil {
		return stringSizeOrNil(element.Type())
	}

	targetNode := walkDeclType(rootType, path[1:])
	if (root == "externalRefs" || root == "applied") && isDynDeclType(targetNode) {
		return estimateDynamicPlatformNodeSize(element.Type())
	}

	// Common path: resolve explicit maxItems/maxProperties/maxLength (or physical/platform fallback)
	// for normal parameters.*, environmentConfigs.*, workload.*, metadata.*, and dataplane.* fields.
	schemaRoot := e.isSchemaRoot(root)
	size := estimateDeclTypeNodeSize(schemaRoot, targetNode, element.Type())
	if e.recorder != nil && size != nil && (root == rootParameters || root == rootEnvironmentConfigs) {
		recordMissingBounds(e.recorder, root, path, targetNode, size.Max)
	}
	return size
}

// estimateUnpathedNodeSize bounds intermediate AST expressions that have no variable path
// (for example, the output of a .filter() comprehension before .map() or .distinct()).
// Only comprehension outputs fall back to DefaultDeclTypeMaxItems; call results with unknown
// size (e.g. oc_merge over an unbounded map or optional access without a resolved bound)
// return nil so cel-go treats them as unbounded rather than shrinking them to 2,500.
func estimateUnpathedNodeSize(element checker.AstNode) *checker.SizeEstimate {
	if cs := element.ComputedSize(); cs != nil {
		return cs
	}
	if size := stringSizeOrNil(element.Type()); size != nil {
		return size
	}
	if element.Type() == nil {
		return nil
	}

	if expr := element.Expr(); expr != nil && expr.Kind() != celast.ComprehensionKind {
		return nil
	}
	switch element.Type().Kind() {
	case types.ListKind, types.MapKind:
		return sizeUpTo(uint64(limits.DefaultDeclTypeMaxItems))
	}
	return nil
}

// estimateResourceNodeSize bounds `resource.*` references in post-render validations,
// which inspect rendered Kubernetes objects rather than input schemas.
// Uses DefaultDeclTypeMaxItems (2,500) so 1D checks (e.g. resource.spec.containers.all(...))
// pass while O(N^2) nested comprehensions (2,500^2 > 1M) are still rejected.
func estimateResourceNodeSize(t *types.Type) *checker.SizeEstimate {
	if size := stringSizeOrNil(t); size != nil {
		return size
	}
	return sizeUpTo(uint64(limits.DefaultDeclTypeMaxItems))
}

// estimateDynamicPlatformNodeSize bounds dynamic fields inside platform-bounded objects
// (e.g., externalRefs['id'].spec.data or applied['id'].status.conditions).
func estimateDynamicPlatformNodeSize(t *types.Type) *checker.SizeEstimate {
	if size := stringSizeOrNil(t); size != nil {
		return size
	}
	return sizeUpTo(uint64(limits.MaxAppliedResources))
}

func isDynDeclType(node *apiservercel.DeclType) bool {
	if node == nil {
		return false
	}
	return node == apiservercel.DynType || (node.CelType() != nil && node.CelType().Kind() == types.DynKind)
}

// estimateDeclTypeNodeSize resolves the size of a schema-backed or reflected DeclType node.
func estimateDeclTypeNodeSize(isSchemaRoot bool, node *apiservercel.DeclType, elemType *types.Type) *checker.SizeEstimate {
	if node == nil {
		return nil
	}

	if node.MaxElements > 0 {
		declaredCeiling, hasDeclaredCeiling := physicalMax(node, maxDeclaredObjectSizeBytes)
		return resolveExplicitBound(uint64(node.MaxElements), declaredCeiling, hasDeclaredCeiling)
	}

	if !isSchemaRoot {
		return estimatePlatformNodeSize(node)
	}

	if isDynDeclType(node) {
		if size := stringSizeOrNil(elemType); size != nil {
			return size
		}
	}

	if ceiling, hasCeiling := physicalMax(node, MaxObjectSizeBytes); hasCeiling {
		return sizeUpTo(ceiling)
	}
	return nil
}

func resolveExplicitBound(declared, ceiling uint64, hasCeiling bool) *checker.SizeEstimate {
	if hasCeiling {
		return sizeUpTo(min(declared, ceiling))
	}
	return sizeUpTo(declared)
}

func estimatePlatformNodeSize(node *apiservercel.DeclType) *checker.SizeEstimate {
	isString := node == apiservercel.StringType || (node.CelType() != nil && node.CelType().Kind() == types.StringKind)
	if isString {
		return sizeUpTo(assumedStringLength)
	}
	return nil
}

// walkDeclType follows path down from node and returns the type it lands on, or nil if a
// segment cannot be resolved. Segments are object field names, except for synthetic ones.
func walkDeclType(node *apiservercel.DeclType, path []string) *apiservercel.DeclType {
	for _, segment := range path {
		node = stepDeclType(node, segment)
		if node == nil {
			return nil
		}
	}
	return node
}

func stepDeclType(node *apiservercel.DeclType, segment string) *apiservercel.DeclType {
	if node == nil {
		return nil
	}
	if isDynDeclType(node) {
		return node
	}
	switch segment {
	case pathSegItems, "@values":
		return node.ElemType
	case "@keys", "@indices":
		return node.KeyType
	default:
		if field, ok := node.Fields[segment]; ok && field.Type != nil {
			return field.Type
		}
		if node.IsMap() {
			return node.ElemType
		}
		return nil
	}
}

// physicalMax is the most elements a collection or string of this type can hold within
// maxBytes. Types that are not collections or strings have no such ceiling.
func physicalMax(node *apiservercel.DeclType, maxBytes int64) (uint64, bool) {
	celType := node.CelType()
	if celType == nil || maxBytes <= 2 {
		return 0, false
	}
	switch celType.Kind() {
	case types.ListKind:
		return maxItemsInObject(maxBytes, minCELItemSize(celType)), true
	case types.MapKind:
		return maxItemsInObject(maxBytes, 4), true // smallest JSON entry `"":"",` = 5 bytes
	case types.StringKind:
		return uint64(maxBytes - 2), true
	}
	return 0, false
}

func sizeUpTo(maxVal uint64) *checker.SizeEstimate {
	return &checker.SizeEstimate{Min: 0, Max: maxVal}
}

func stringSizeOrNil(t *types.Type) *checker.SizeEstimate {
	if t == types.StringType {
		return sizeUpTo(assumedStringLength)
	}
	return nil
}

// maxItemsInObject is how many elements of at least itemSize bytes fit in maxBytes.
// Each element also costs one byte for its separating comma.
func maxItemsInObject(maxBytes, itemSize int64) uint64 {
	if itemSize <= 0 {
		itemSize = 1
	}
	items := (maxBytes - 2) / (itemSize + 1) // the 2 is the enclosing []
	if items < 0 {
		return 0
	}
	return uint64(items)
}

// minCELItemSize is the smallest JSON encoding of one CEL array element, in bytes.
func minCELItemSize(t *types.Type) int64 {
	if t != nil {
		if size, ok := minSizeOfCELElem(t); ok {
			return size
		}
	}
	return 1
}

func minSizeOfCELElem(list *types.Type) (int64, bool) {
	params := list.Parameters()
	if len(params) == 0 {
		return 0, false
	}
	switch params[0].Kind() {
	case types.StringKind, types.BytesKind, types.ListKind, types.MapKind, types.StructKind:
		return 2, true
	case types.IntKind, types.UintKind, types.DoubleKind:
		return 1, true
	case types.BoolKind:
		return 4, true
	}
	return 0, false
}

func recordMissingBounds(
	rec *missingBoundsRecorder,
	root string,
	path []string,
	node *apiservercel.DeclType,
	assumed uint64,
) {
	if node == nil || node.MaxElements > 0 {
		return
	}
	fieldPath, yamlPath, limitName := formatPathsAndLimit(root, path, node)
	if limitName == "" {
		return
	}
	key := fieldPath + ":" + limitName
	if rec.seen[key] {
		return
	}
	rec.seen[key] = true
	rec.bounds = append(rec.bounds, MissingBound{
		FieldPath:    fieldPath,
		YAMLPath:     yamlPath,
		MissingLimit: limitName,
		AssumedValue: assumed,
		Remediation:  formatRemediation(yamlPath, limitName),
	})
}

const (
	limitMaxItems      = "maxItems"
	limitMaxProperties = "maxProperties"
	limitMaxLength     = "maxLength"
)

func formatPathsAndLimit(root string, path []string, node *apiservercel.DeclType) (string, string, string) {
	fieldPath := root
	yamlPath := fmt.Sprintf("spec.%s.openAPIV3Schema", root)
	for _, seg := range path[1:] {
		switch seg {
		case pathSegItems:
			fieldPath += "[]"
			yamlPath += ".items"
		case "@values":
			fieldPath += "[]"
			yamlPath += ".additionalProperties"
		case "@keys", "@indices":
			// Synthetic map-key / list-index segments have no corresponding OpenAPI schema path.
			return "", "", ""
		default:
			fieldPath += "." + seg
			yamlPath += ".properties." + seg
		}
	}
	celType := node.CelType()
	if celType == nil {
		return fieldPath, yamlPath, ""
	}
	switch celType.Kind() {
	case types.ListKind:
		return fieldPath, yamlPath, limitMaxItems
	case types.MapKind:
		return fieldPath, yamlPath, limitMaxProperties
	case types.StringKind:
		return fieldPath, yamlPath, limitMaxLength
	default:
		return fieldPath, yamlPath, ""
	}
}

func formatRemediation(yamlPath, limitName string) string {
	switch limitName {
	case limitMaxItems:
		return fmt.Sprintf("Add a limit under %s, for example:\n        maxItems: 50", yamlPath)
	case limitMaxLength:
		return fmt.Sprintf("Add a limit under %s, for example:\n        maxLength: 100", yamlPath)
	case limitMaxProperties:
		return fmt.Sprintf("Add a limit under %s, for example:\n        maxProperties: 20", yamlPath)
	default:
		return ""
	}
}

// Assumptions for call argument sizes when the schema or AST cannot give us a bound.
const (
	// defaultStringArgBytes is the size assumed for an oc_* string argument of unknown size.
	defaultStringArgBytes uint64 = 1024

	// defaultMergeArgSize is the worst-case entry count assumed for an oc_merge argument
	// of unknown size (e.g. metadata.annotations): Kubernetes's 256 KiB annotation cap divided
	// by the smallest JSON entry (`"":"",` = 5 bytes) = 52,428 entries. Single pass-through
	// merges stay well under the 2M budget, while looped merges (40+) exceed the expression limit.
	defaultMergeArgSize uint64 = uint64((limits.MaxAnnotationValueLength - 2) / 5)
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
		return e.nameCallEstimate(args, assumedStringLength)

	case "oc_dns_label":
		return e.nameCallEstimate(args, dnsLabelMaxLength)

	case "oc_generate_name_limit":
		limit := uint64(limits.MaxKubernetesNameLength)
		if len(args) > 1 {
			return e.nameCallEstimate(args[1:], limit)
		}
		return e.nameCallEstimate(args, limit)

	case "oc_merge":
		return estimateMerge(args)

	case "oc_omit":
		return callEstimate(1, 0, 0)

	case "_+_":
		return estimateStringConcat(overloadID, args)

	case operators.OptSelect:
		return e.estimateOptionalSelect(args)

	case "orValue":
		return estimateOrValue(target, args)
	}

	return nil
}

// estimateOptionalSelect propagates the target field's schema/platform size through optional
// selection (e.g. parameters.?items) so parameters.?items.orValue([]).map(...) cannot bypass bounds.
func (e *declTypeCostEstimator) estimateOptionalSelect(args []checker.AstNode) *checker.CallEstimate {
	if len(args) != 2 || args[1].Expr() == nil || args[1].Expr().Kind() != celast.LiteralKind {
		return nil
	}
	fieldName, ok := args[1].Expr().AsLiteral().Value().(string)
	if !ok || fieldName == "" {
		return nil
	}
	basePath := args[0].Path()
	if len(basePath) == 0 {
		basePath = extractExprPath(args[0].Expr())
	}
	if len(basePath) == 0 {
		return nil
	}
	fullPath := append(append([]string(nil), basePath...), fieldName)
	sz := e.EstimateSize(pathAstNode{pathParts: fullPath})
	return &checker.CallEstimate{
		CostEstimate: checker.FixedCostEstimate(1),
		ResultSize:   sz,
	}
}

// estimateOrValue propagates the worst-case size across optional.orValue(fallback).
// If the optional target has unknown size (nil), ResultSize stays nil (unbounded).
func estimateOrValue(target *checker.AstNode, args []checker.AstNode) *checker.CallEstimate {
	if target == nil || len(args) != 1 {
		return nil
	}
	tSize := (*target).ComputedSize()
	if tSize == nil {
		return &checker.CallEstimate{CostEstimate: checker.FixedCostEstimate(1)}
	}
	maxVal := tSize.Max
	if fb := args[0].ComputedSize(); fb != nil && fb.Max > maxVal {
		maxVal = fb.Max
	}
	return callEstimate(1, 0, maxVal)
}

// estimateMerge prices oc_merge(a, b). When either operand has unknown size (e.g. metadata.annotations),
// we keep the merge call cost bounded so templates using oc_merge(metadata.annotations, {...})
// pass, but return ResultSize: nil so iterating the merged map cannot bypass unbounded checks.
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
// result is truncated to maxResult. List arguments (variadic macro expansions or list parameters)
// resolve each element's schema/platform byte bound instead of using a flat 1024-byte assumption.
func (e *declTypeCostEstimator) nameCallEstimate(args []checker.AstNode, maxResult uint64) *checker.CallEstimate {
	bytes := e.nameInputBytes(args)
	return callEstimate(satAdd(satAdd(1, bytes), traversalCost(bytes)), 0, min(bytes, maxResult))
}

func (e *declTypeCostEstimator) nameInputBytes(args []checker.AstNode) uint64 {
	var total uint64
	for _, arg := range args {
		if arg.Type() != nil && arg.Type().Kind() == types.ListKind {
			total = satAdd(total, e.listArgStringBytes(arg))
			continue
		}
		argBytes := defaultStringArgBytes
		if sz := arg.ComputedSize(); sz != nil {
			argBytes = sz.Max
		}
		total = satAdd(total, argBytes)
	}
	return total
}

func (e *declTypeCostEstimator) listArgStringBytes(arg checker.AstNode) uint64 {
	if expr := arg.Expr(); expr != nil && expr.Kind() == celast.ListKind {
		var sum uint64
		for _, el := range expr.AsList().Elements() {
			sum = satAdd(sum, e.exprStringBytes(el))
		}
		return sum
	}

	elemCount := uint64(1)
	if sz := arg.ComputedSize(); sz != nil {
		elemCount = sz.Max
	}
	elemBytes := defaultStringArgBytes
	if path := arg.Path(); len(path) > 0 {
		itemPath := append(append([]string(nil), path...), pathSegItems)
		if sz := e.EstimateSize(pathAstNode{pathParts: itemPath, nodeType: types.StringType}); sz != nil {
			elemBytes = sz.Max
		}
	}
	return satMul(elemCount, elemBytes)
}

func (e *declTypeCostEstimator) exprStringBytes(expr celast.Expr) uint64 {
	if expr == nil {
		return defaultStringArgBytes
	}
	if expr.Kind() == celast.LiteralKind {
		if s, ok := expr.AsLiteral().Value().(string); ok {
			return uint64(len(s))
		}
	}
	if path := extractExprPath(expr); len(path) > 0 {
		if sz := e.EstimateSize(pathAstNode{pathParts: path, nodeType: types.StringType}); sz != nil {
			return sz.Max
		}
	}
	return defaultStringArgBytes
}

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
			rev = append(rev, sel.FieldName())
			expr = sel.Operand()
		case celast.CallKind:
			call := expr.AsCall()
			fn, args := call.FunctionName(), call.Args()
			switch {
			case !call.IsMemberFunction() && fn == "dyn" && len(args) == 1:
				expr = args[0]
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
					if key, ok := args[1].AsLiteral().Value().(string); ok && key != "" {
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

// EnvOptions returns the cel.EnvOption installing static cost overrides (such as list_distinct)
// that must be applied after ext.Lists on the cel.Env.
func EnvOptions() cel.EnvOption {
	return cel.CostEstimatorOptions(distinctCostOption())
}

// distinctCostOption overrides ext.Lists's list_distinct estimator so intermediate/unpathed lists
// (e.g. [a, b].filter(...).map(...).distinct()) do not saturate to MaxUint64 due to empty node path.
func distinctCostOption() checker.CostOption {
	return checker.OverloadCostEstimate("list_distinct", func(estimator checker.CostEstimator, target *checker.AstNode, _ []checker.AstNode) *checker.CallEstimate {
		if target == nil {
			return nil
		}
		sz := (*target).ComputedSize()
		if sz == nil {
			sz = estimator.EstimateSize(*target)
		}
		n := uint64(limits.DefaultDeclTypeMaxItems)
		if sz != nil {
			n = sz.Max
		}
		cost := satAdd(11, satMul(satMul(n, n), 2))
		return &checker.CallEstimate{
			CostEstimate: checker.FixedCostEstimate(cost),
			ResultSize:   &checker.SizeEstimate{Min: 0, Max: n},
		}
	})
}
