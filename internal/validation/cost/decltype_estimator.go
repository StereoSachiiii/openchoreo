// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package cost

import (
	"slices"

	"github.com/google/cel-go/checker"
	celast "github.com/google/cel-go/common/ast"
	"github.com/google/cel-go/common/types"
	apiservercel "k8s.io/apiserver/pkg/cel"

	"github.com/openriti-platform/openriti/internal/limits"
)

// declTypeCostEstimator is a schema-and-platform size oracle for cel-go's checker.Cost.
// It follows Kubernetes KEP-2876's separation of concerns: cel-go owns AST traversal,
// comprehension scaling, variable scoping, and ComputedSize propagation for direct
// expressions, while this type supplies:
//
//  1. EstimateSize (this file): maximum length or element count of a pathed schema/platform
//     field, delegating unpathed type-checked selects and lexically-scoped derived-list iter vars
//     to derived_bounds.go, or returning a fail-closed ceiling.
//  2. EstimateCallCost (call_costs.go): cost and ResultSize for OpenRiti custom riti_*
//     functions, list.join, conversions, and optional-type size forwarding.
//  3. EnvOptions (env_options.go): self-contained cel-go cost overrides for distinct, sortBy,
//     join, split, flatten, lists.range, and @mapInsert_map_map.
//
// Every top-level CEL variable in rootTypes belongs to one of two groups:
//
//  1. Schema roots: parameters, environmentConfigs, and forEach loop variables derived from them.
//     Their bounds come from openAPIV3Schema keywords (maxItems, maxProperties, maxLength).
//     Omitted bounds fall back to the 1.5 MiB etcd object ceiling and record a MissingBound.
//
//  2. Platform roots: metadata, workload, configurations, dataplane, gateway, externalRefs,
//     applied, and resource. Bounds come from Go struct reflection (decltype/reflect.go) and
//     internal/limits. Unbounded platform fields (MaxElements == 0, e.g. Workflow
//     metadata.labels) return nil so cel-go treats iteration over them as math.MaxUint64.
type declTypeCostEstimator struct {
	// rootTypes maps each CEL variable name to its DeclType tree.
	rootTypes map[string]*apiservercel.DeclType
	// schemaRootPaths maps forEach loop variables derived from parameters or environmentConfigs
	// to their originating schema path, such as "svc" to ["parameters", "svcs", "@items"].
	schemaRootPaths map[string][]string
	// schemaRootNames marks forEach loop variables derived from a schema-referencing expression
	// even when no direct schema path could be resolved (e.g. .map(), +, ternary), so unbounded
	// strings/collections on the loop variable stay schema-rooted (1.5 MiB) instead of 253 B.
	schemaRootNames map[string]bool
	// loopVarNames marks every root bound as a forEach loop variable (schema or platform/computed)
	// so unbounded strings/dyn directly on the loop variable (or MapEntry.key/value) use
	// DefaultMaxLength (1.5 MiB) instead of platform assumedStringLength (253 B).
	loopVarNames map[string]bool
	// namedTypes indexes every named object DeclType reachable from rootTypes so unpathed
	// Select expressions (e.g. g.value().host on a list literal) still resolve their declared
	// field bounds using cel-go's checked TypeMap without re-parsing comprehensions.
	namedTypes map[string]namedDeclType
	// exprTypes holds ast.NativeRep().TypeMap() for the expression currently being estimated.
	exprTypes map[int64]*types.Type
	// observedSizes records max sizes returned by EstimateSize during cel-go's bottom-up walk,
	// keyed by ast.Expr.ID().
	observedSizes map[int64]uint64
	// iterVarByExprID maps each lexically-scoped list-comprehension iteration variable Ident
	// node ID to its exact enclosing IterRange expression (eliminating cross-scope collisions).
	iterVarByExprID map[int64]celast.Expr
	// bindInitByExprID maps each lexically-scoped cel.bind variable Ident node ID (including
	// cel-go's sortBy macro @__sortBy_input__ binding) to its exact AccuInit expression.
	bindInitByExprID map[int64]celast.Expr
	// localShadowIDs records every Ident node ID bound by a local comprehension / optMap /
	// cel.bind variable so resolveNodePath never misattributes a shadowed name (like
	// `resource`, `metadata`, or `applied`) to a global platform root.
	localShadowIDs map[int64]bool
	// recorder collects missing schema bounds encountered during size estimation when non-nil.
	recorder *missingBoundsRecorder
	// listsRangeLimit is the configured runtime cap for lists.range(N).
	listsRangeLimit int64
}

var _ checker.CostEstimator = &declTypeCostEstimator{}

// Size ceilings used when a schema declares no bound of its own.
const (
	// MaxObjectSizeBytes is the 1.5 MiB etcd default request limit used for omitted schema bounds.
	// Explicit author bounds are clamped to maxDeclaredObjectSizeBytes (3 MiB, matching
	// kube-apiserver's request body limit) so clusters with larger etcd limits are not underestimated.
	MaxObjectSizeBytes         int64 = 3 * 1024 * 1024 / 2
	maxDeclaredObjectSizeBytes int64 = 3 * 1024 * 1024

	// DefaultMaxLength bounds a string to the object ceiling minus its two enclosing quotes.
	DefaultMaxLength uint64 = uint64(MaxObjectSizeBytes - 2)

	// DefaultMaxProperties bounds a map to the object ceiling divided by the smallest
	// JSON entry `"":"",`, which is 5 bytes.
	DefaultMaxProperties uint64 = uint64((MaxObjectSizeBytes - 2) / 5)

	// assumedStringLength is the fallback length for a pathed platform string without an
	// explicit maxLength, equal to a 253-character Kubernetes DNS subdomain name.
	assumedStringLength uint64 = uint64(limits.MaxKubernetesNameLength)

	dnsLabelMaxLength uint64 = uint64(limits.MaxDNSLabelLength)

	// cel-go's own pricing constant, mirrored so custom function estimates stay consistent.
	stringTraversalCostFactor = 0.1

	pathSegItems           = "@items"
	pathSegValues          = "@values"
	pathSegKeys            = "@keys"
	rootResource           = "resource"
	yamlSegAdditionalProps = ".additionalProperties"
	fnDyn                  = "dyn"
	fnValue                = "value"
	fnOrValue              = "orValue"
	celAccuResult          = "__result__"
	celHiddenAccuResult    = "@result"
	maxDerivedStringDepth  = 16
)

// newDeclTypeCostEstimator creates a size and cost estimator backed by the registered DeclTypes.
func newDeclTypeCostEstimator(roots map[string]*apiservercel.DeclType) *declTypeCostEstimator {
	e := &declTypeCostEstimator{rootTypes: roots}
	e.namedTypes = indexNamedDeclTypes(roots, nil, nil)
	return e
}

// withRootType returns a copy of the estimator with one added or overridden root type.
// Callers use it to bind a forEach loop variable. When schemaPath is non-empty, the variable
// is treated as a schema root anchored at that path for MissingBounds reporting; when isSchema
// is true without a schemaPath, it is still treated as a schema root (failing closed to 1.5 MiB).
func (e *declTypeCostEstimator) withRootType(name string, t *apiservercel.DeclType, schemaPath []string, isSchema bool) *declTypeCostEstimator {
	roots := make(map[string]*apiservercel.DeclType, len(e.rootTypes)+1)
	for k, v := range e.rootTypes {
		roots[k] = v
	}
	roots[name] = t

	var sPaths map[string][]string
	if len(schemaPath) > 0 || len(e.schemaRootPaths) > 0 {
		sPaths = make(map[string][]string, len(e.schemaRootPaths)+1)
		for k, v := range e.schemaRootPaths {
			sPaths[k] = v
		}
		if len(schemaPath) > 0 {
			sPaths[name] = slices.Clone(schemaPath)
		} else {
			delete(sPaths, name)
		}
	}

	var sNames map[string]bool
	if isSchema || len(schemaPath) > 0 || len(e.schemaRootNames) > 0 {
		sNames = make(map[string]bool, len(e.schemaRootNames)+1)
		for k, v := range e.schemaRootNames {
			sNames[k] = v
		}
		if isSchema || len(schemaPath) > 0 {
			sNames[name] = true
		} else {
			delete(sNames, name)
		}
	}

	lNames := make(map[string]bool, len(e.loopVarNames)+1)
	for k, v := range e.loopVarNames {
		lNames[k] = v
	}
	lNames[name] = true

	return &declTypeCostEstimator{
		rootTypes:       roots,
		schemaRootPaths: sPaths,
		schemaRootNames: sNames,
		loopVarNames:    lNames,
		namedTypes:      indexNamedDeclTypes(roots, sPaths, sNames),
		recorder:        e.recorder,
		listsRangeLimit: e.listsRangeLimit,
	}
}

// withRecorder returns a copy of the estimator with a fresh missing bounds recorder.
func (e *declTypeCostEstimator) withRecorder() (*declTypeCostEstimator, *missingBoundsRecorder) {
	rec := &missingBoundsRecorder{seen: make(map[string]bool)}
	est := &declTypeCostEstimator{
		rootTypes:       e.rootTypes,
		schemaRootPaths: e.schemaRootPaths,
		schemaRootNames: e.schemaRootNames,
		loopVarNames:    e.loopVarNames,
		namedTypes:      e.namedTypes,
		recorder:        rec,
		listsRangeLimit: e.listsRangeLimit,
	}
	return est, rec
}

func (e *declTypeCostEstimator) isSchemaRoot(root string) bool {
	return root == rootParameters || root == rootEnvironmentConfigs ||
		len(e.schemaRootPaths[root]) > 0 || e.schemaRootNames[root]
}

func (e *declTypeCostEstimator) isKnownRoot(root string) bool {
	return root == rootResource || e.rootTypes[root] != nil
}

func (e *declTypeCostEstimator) resolveNodePath(node checker.AstNode) []string {
	path := node.Path()
	if len(path) == 0 || !e.isKnownRoot(path[0]) {
		if rootIdent := extractRootIdent(node.Expr()); rootIdent != nil && e.localShadowIDs[rootIdent.ID()] {
			return path
		}
		if recovered := extractExprPath(node.Expr()); len(recovered) > 0 && e.isKnownRoot(recovered[0]) {
			return recovered
		}
	}
	return path
}

func (e *declTypeCostEstimator) resolveSchemaRecordPath(root string, path []string, rootType *apiservercel.DeclType) (string, []string, *apiservercel.DeclType) {
	prefix := e.schemaRootPaths[root]
	if len(prefix) == 0 {
		if e.schemaRootNames[root] && root != rootParameters && root != rootEnvironmentConfigs {
			return "", nil, nil
		}
		return root, path, rootType
	}
	suffix := path[1:]
	// Map forEach binds the loop variable to a MapEntry{key, value} wrapper from
	// internal/validation/component/foreach_types.go. Strip "value" and skip "key"
	// ONLY when rootType is actually a MapEntry wrapper (not a plain map value object
	// that happens to have properties named "key" or "value").
	if rootType != nil && rootType.TypeName() == "MapEntry" && prefix[len(prefix)-1] == pathSegValues && len(suffix) > 0 {
		switch suffix[0] {
		case "key":
			return "", nil, nil
		case fnValue:
			suffix = suffix[1:]
		}
	}
	full := make([]string, 0, len(prefix)+len(suffix))
	full = append(full, prefix...)
	full = append(full, suffix...)
	return full[0], full, e.rootTypes[full[0]]
}

// EstimateSize returns the worst-case element count or character length of element,
// or nil when unbounded (which cel-go charges as math.MaxUint64).
func (e *declTypeCostEstimator) EstimateSize(element checker.AstNode) *checker.SizeEstimate {
	return e.recordObservedSize(element, e.estimateSizeCore(element))
}

func (e *declTypeCostEstimator) estimateSizeCore(element checker.AstNode) *checker.SizeEstimate {
	if element == nil {
		return nil
	}

	path := e.resolveNodePath(element)
	if len(path) == 0 {
		return e.estimateUnresolvedNodeSize(element)
	}

	root := path[0]
	// Only treat `resource` as the synthetic post-render Kubernetes object root when no
	// explicit rootType (such as a forEach loop variable named `resource`) shadows it.
	if root == rootResource && e.rootTypes[rootResource] == nil {
		return estimateResourceNodeSize(path, element.Type())
	}

	rootType := e.rootTypes[root]
	if rootType == nil {
		return e.estimateUnresolvedNodeSize(element)
	}

	schemaRoot := e.isSchemaRoot(root)
	targetNode := walkDeclType(rootType, path[1:])
	if !schemaRoot && (root == "externalRefs" || root == "applied") && isDynDeclType(targetNode) {
		return estimateDynamicPlatformNodeSize(element.Type())
	}

	isLoopVarLeaf := e.loopVarNames[root] && (len(path) == 1 || (rootType.TypeName() == "MapEntry" && len(path) == 2))
	size := estimateDeclTypeNodeSize(schemaRoot, isLoopVarLeaf, targetNode, element.Type())
	if e.recorder != nil && size != nil && schemaRoot {
		if recRoot, recPath, recRootType := e.resolveSchemaRecordPath(root, path, rootType); len(recPath) > 0 {
			recordMissingBounds(e.recorder, recRoot, recPath, recRootType, targetNode, element.Type(), size.Max)
		}
	}
	return size
}

func (e *declTypeCostEstimator) estimateUnresolvedNodeSize(element checker.AstNode) *checker.SizeEstimate {
	if sz := e.estimateTypeCheckedSelect(element); sz != nil {
		return sz
	}
	if sz := e.estimateUnpathedIterVarString(element); sz != nil {
		return sz
	}
	if sz := e.estimateSplitIndexSize(element); sz != nil {
		return sz
	}
	return estimateUnpathedNodeSize(element)
}

// estimateUnpathedNodeSize fails closed for nodes without a resolvable root path:
//   - Preserves cel-go's ComputedSize (e.g. from bounded .filter() or .map() outputs).
//   - Fails closed (nil -> math.MaxUint64) for computed call/comprehension expressions whose
//     output size could not be bounded (such as .format() or unbounded conversions), preventing
//     multi-MiB computed strings from being capped at DefaultMaxLength (1.5 MiB).
//   - Returns DefaultMaxLength (1.5 MiB) for unpathed leaf strings/bytes (variables/selects).
//   - Returns nil (math.MaxUint64) for any unpathed collection without ComputedSize.
func estimateUnpathedNodeSize(element checker.AstNode) *checker.SizeEstimate {
	if cs := element.ComputedSize(); cs != nil {
		return cs
	}
	if expr := element.Expr(); expr != nil && (expr.Kind() == celast.CallKind || expr.Kind() == celast.ComprehensionKind) {
		return nil
	}
	if t := element.Type(); t != nil && (t.Kind() == types.StringKind || t.Kind() == types.BytesKind) {
		return sizeUpTo(DefaultMaxLength)
	}
	return nil
}

// estimateResourceNodeSize bounds `resource.*` references in post-render validations,
// which inspect rendered Kubernetes objects rather than input schemas.
func estimateResourceNodeSize(path []string, t *types.Type) *checker.SizeEstimate {
	if isResourceAnnotations(path) {
		return sizeUpTo(uint64(limits.MaxAnnotationEntries))
	}
	if isResourceAnnotationValue(path) {
		return sizeUpTo(uint64(limits.MaxAnnotationValueLength))
	}
	if t != nil && (t.Kind() == types.ListKind || t.Kind() == types.MapKind || t.Kind() == types.DynKind) {
		return sizeUpTo(uint64(limits.DefaultDeclTypeMaxItems))
	}
	return sizeUpTo(assumedStringLength)
}

func isResourceAnnotations(path []string) bool {
	return len(path) == 3 && path[1] == "metadata" && path[2] == "annotations"
}

func isResourceAnnotationValue(path []string) bool {
	return len(path) == 4 && path[1] == "metadata" && path[2] == "annotations"
}

// estimateDynamicPlatformNodeSize bounds dynamic subtrees under externalRefs and applied,
// which hold arbitrary Kubernetes CR specs/statuses (up to 1.5 MiB etcd object ceiling).
// Strings/bytes use DefaultMaxLength (1.5 MiB); collections/dyn use DefaultDeclTypeMaxItems
// (2,500, matching resource.*) so O(N) field extraction stays within budget while O(N^2)
// comprehensions fail closed.
func estimateDynamicPlatformNodeSize(t *types.Type) *checker.SizeEstimate {
	if t != nil && (t.Kind() == types.StringKind || t.Kind() == types.BytesKind) {
		return sizeUpTo(DefaultMaxLength)
	}
	return sizeUpTo(uint64(limits.DefaultDeclTypeMaxItems))
}

func isDynDeclType(node *apiservercel.DeclType) bool {
	if node == nil {
		return false
	}
	if node == apiservercel.DynType {
		return true
	}
	ct := node.CelType()
	return ct != nil && ct.Kind() == types.DynKind
}

func estimateDeclTypeNodeSize(isSchemaRoot, isLoopVarLeaf bool, node *apiservercel.DeclType, elemType *types.Type) *checker.SizeEstimate {
	if node == nil {
		return nil
	}
	if node.MaxElements == limits.ExplicitZeroBound {
		return sizeUpTo(0)
	}
	if node.MaxElements > 0 {
		ceiling, hasCeiling := physicalMax(node, maxDeclaredObjectSizeBytes)
		return resolveExplicitBound(uint64(node.MaxElements), ceiling, hasCeiling)
	}
	if !isSchemaRoot && !isLoopVarLeaf {
		return estimatePlatformNodeSize(node)
	}
	if isDynDeclType(node) {
		if elemType != nil && (elemType.Kind() == types.StringKind || elemType.Kind() == types.BytesKind) {
			return sizeUpTo(DefaultMaxLength)
		}
		return nil
	}
	if isLoopVarLeaf && !isSchemaRoot {
		if ct := node.CelType(); ct != nil && (ct.Kind() == types.StringKind || ct.Kind() == types.BytesKind) {
			return sizeUpTo(DefaultMaxLength)
		}
		return nil
	}
	if maxItems, ok := physicalMax(node, MaxObjectSizeBytes); ok {
		return sizeUpTo(maxItems)
	}
	return nil
}

func resolveExplicitBound(declared, ceiling uint64, hasCeiling bool) *checker.SizeEstimate {
	if hasCeiling && declared > ceiling {
		return sizeUpTo(ceiling)
	}
	return sizeUpTo(declared)
}

func estimatePlatformNodeSize(node *apiservercel.DeclType) *checker.SizeEstimate {
	if node.MaxElements == limits.ExplicitZeroBound {
		return sizeUpTo(0)
	}
	if node.MaxElements > 0 {
		return sizeUpTo(uint64(node.MaxElements))
	}
	if ct := node.CelType(); ct != nil && (ct.Kind() == types.StringKind || ct.Kind() == types.BytesKind) {
		return sizeUpTo(assumedStringLength)
	}
	return nil
}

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
	switch segment {
	case pathSegItems, pathSegValues:
		if node.ElemType != nil {
			return node.ElemType
		}
		if isDynDeclType(node) {
			return apiservercel.DynType
		}
		return nil
	case pathSegKeys, "@indices":
		if node.KeyType != nil {
			return node.KeyType
		}
		if isDynDeclType(node) {
			return apiservercel.DynType
		}
		return nil
	default:
		if field, ok := node.Fields[segment]; ok && field != nil && field.Type != nil {
			return field.Type
		}
		if escaped, ok := apiservercel.Escape(segment); ok {
			if field, ok := node.Fields[escaped]; ok && field != nil && field.Type != nil {
				return field.Type
			}
		}
		if node.IsMap() {
			return node.ElemType
		}
		if isDynDeclType(node) {
			return apiservercel.DynType
		}
		return nil
	}
}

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
	case types.StringKind, types.BytesKind:
		return uint64(maxBytes - 2), true
	}
	return 0, false
}

func sizeUpTo(maxVal uint64) *checker.SizeEstimate {
	return &checker.SizeEstimate{Min: 0, Max: maxVal}
}

func maxItemsInObject(maxBytes, itemSize int64) uint64 {
	if itemSize <= 0 {
		itemSize = 1
	}
	items := (maxBytes - 2) / (itemSize + 1)
	if items < 0 {
		return 0
	}
	return uint64(items)
}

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
