// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package cost

import (
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/checker"
	celast "github.com/google/cel-go/common/ast"
	"github.com/google/cel-go/common/operators"
	"github.com/google/cel-go/common/types"
	apiservercel "k8s.io/apiserver/pkg/cel"

	"github.com/openchoreo/openchoreo/internal/limits"
)

// declTypeCostEstimator supplies OpenChoreo's schema and platform size bounds to cel-go's
// checker.Cost estimator. During env.EstimateCost, cel-go walks the compiled AST and calls:
//
//   - EstimateSize to get the maximum length or element count of a list, map, or string.
//   - EstimateCallCost to get the cost and maximum return size of a function or operator call.
//
// Every top-level CEL variable in rootTypes belongs to one of two groups:
//
//  1. Schema roots: parameters, environmentConfigs, and forEach loop variables derived from them.
//     Their bounds come from the author's openAPIV3Schema keywords (maxItems, maxProperties,
//     maxLength). When a bound is omitted, this estimator falls back to the 1.5 MiB etcd
//     object limit and records a MissingBound with the YAML path to update.
//
//  2. Platform roots: metadata, workload, configurations, dataplane, externalRefs, applied,
//     and resource. Their bounds come from Go struct reflection in decltype/reflect.go and
//     internal/limits. Authors cannot edit these schemas, so no openAPIV3Schema remediation
//     hints are recorded for them. Annotations use Kubernetes's 256 KiB entry limit
//     (limits.MaxAnnotationEntries = 52,428). Workflow metadata.labels has MaxElements = 0
//     and returns nil so cel-go treats iteration over it as unbounded (math.MaxUint64).
type declTypeCostEstimator struct {
	// rootTypes maps each CEL variable name to its DeclType tree.
	rootTypes map[string]*apiservercel.DeclType
	// schemaRootPaths maps forEach loop variables derived from parameters or environmentConfigs
	// to their originating schema path, such as "svc" to ["parameters", "svcs", "@items"].
	// This keeps the 1.5 MiB fallback and MissingBounds YAML paths accurate inside loop bodies.
	schemaRootPaths map[string][]string
	// recorder collects missing schema bounds encountered during size estimation when non-nil.
	recorder *missingBoundsRecorder
	// iterVarStringBounds maps comprehension iteration variable names to their worst-case
	// string element byte length resolved from the enclosing comprehension's IterRange.
	iterVarStringBounds map[string]uint64
	// iterVarTypes maps comprehension iteration variable names to their element DeclType
	// when IterRange resolves to a known list/map in rootTypes (e.g. ep in workload.endpoints).
	iterVarTypes map[string]*apiservercel.DeclType
	// listsRangeLimit is the configured runtime cap for lists.range(N).
	listsRangeLimit int64
}

type missingBoundsRecorder struct {
	seen   map[string]bool
	bounds []MissingBound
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

	// assumedStringLength is the fallback length for a platform string without a declared
	// maxLength, equal to a 253-character Kubernetes DNS subdomain name.
	assumedStringLength uint64 = uint64(limits.MaxKubernetesNameLength)

	dnsLabelMaxLength uint64 = uint64(limits.MaxDNSLabelLength)

	pathSegItems           = "@items"
	pathSegValues          = "@values"
	rootResource           = "resource"
	yamlSegAdditionalProps = ".additionalProperties"
	fnDyn                  = "dyn"
	fnValue                = "value"
)

// newDeclTypeCostEstimator creates a size and cost estimator backed by the registered DeclTypes.
func newDeclTypeCostEstimator(roots map[string]*apiservercel.DeclType) *declTypeCostEstimator {
	return &declTypeCostEstimator{rootTypes: roots}
}

// withRootType returns a copy of the estimator with one added or overridden root type.
// Callers use it to bind a forEach loop variable. When schemaPath is non-empty, the variable
// is treated as a schema root anchored at that path for MissingBounds reporting.
func (e *declTypeCostEstimator) withRootType(name string, t *apiservercel.DeclType, schemaPath []string) *declTypeCostEstimator {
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
		}
	}
	return &declTypeCostEstimator{rootTypes: roots, schemaRootPaths: sPaths, recorder: e.recorder, listsRangeLimit: e.listsRangeLimit}
}

// withRecorder returns a copy of the estimator with a fresh missing bounds recorder.
func (e *declTypeCostEstimator) withRecorder() (*declTypeCostEstimator, *missingBoundsRecorder) {
	rec := &missingBoundsRecorder{seen: make(map[string]bool)}
	est := &declTypeCostEstimator{
		rootTypes:       e.rootTypes,
		schemaRootPaths: e.schemaRootPaths,
		recorder:        rec,
		listsRangeLimit: e.listsRangeLimit,
	}
	return est, rec
}

func (e *declTypeCostEstimator) isSchemaRoot(root string) bool {
	return root == rootParameters || root == rootEnvironmentConfigs || len(e.schemaRootPaths[root]) > 0
}

func (e *declTypeCostEstimator) resolveNodePath(node checker.AstNode) []string {
	path := node.Path()
	if len(path) == 0 || (path[0] != rootResource && e.rootTypes[path[0]] == nil) {
		if recovered := extractExprPath(node.Expr()); len(recovered) > 0 &&
			(recovered[0] == rootResource || e.rootTypes[recovered[0]] != nil) {
			return recovered
		}
	}
	return path
}

func (e *declTypeCostEstimator) resolveSchemaRecordPath(root string, path []string, rootType *apiservercel.DeclType) (string, []string, *apiservercel.DeclType) {
	prefix := e.schemaRootPaths[root]
	if len(prefix) == 0 {
		return root, path, rootType
	}
	suffix := path[1:]
	// Map forEach binds the loop variable to a MapEntry{key, value} wrapper from
	// internal/validation/component/foreach_types.go. Strip "value" so the recorded
	// OpenAPI path points to additionalProperties, and skip "key" because keys have no schema path.
	if prefix[len(prefix)-1] == pathSegValues && len(suffix) > 0 {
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
// or nil when the size is unbounded (which cel-go charges as math.MaxUint64).
//
// cel-go attaches a path slice to most variable and field accesses, such as
// ["parameters", "routes"] for parameters.routes. Resolution runs in five steps:
//
//  1. Path recovery. When cel-go provides an empty path (chained optional selects) or a
//     truncated path whose first segment is not a known root (for example, dyn(parameters).hosts
//     produces ["hosts"]), resolveNodePath walks element.Expr() with extractExprPath.
//  2. Unpathed node. Intermediate results from comprehensions or function calls use
//     estimateUnpathedNodeSize.
//  3. resource.* root. Post-render validations inspect rendered Kubernetes manifests, which
//     have no input schema, and use estimateResourceNodeSize (2,500 for collections, 253 for strings).
//  4. Dynamic subtrees under externalRefs and applied. Platform-bounded maps with untyped dyn
//     payloads such as applied["db"].status.conditions use estimateDynamicPlatformNodeSize (100).
//  5. DeclType tree walk. Walk e.rootTypes[root] with walkDeclType, compute the bound with
//     estimateDeclTypeNodeSize, and record MissingBounds when a schema field lacks a bound.
func (e *declTypeCostEstimator) EstimateSize(element checker.AstNode) *checker.SizeEstimate {
	if element == nil {
		return nil
	}

	// Step 1: recover the full path when cel-go dropped or truncated it.
	path := e.resolveNodePath(element)
	// Step 2: handle unpathed intermediate results.
	if len(path) == 0 {
		return estimateUnpathedNodeSize(element)
	}

	// Step 3: post-render resource.* inspects rendered manifests rather than input schemas.
	root := path[0]
	if root == rootResource {
		return estimateResourceNodeSize(path, element.Type())
	}

	rootType := e.rootTypes[root]
	if rootType == nil {
		return stringSizeOrNil(element.Type())
	}

	// Step 4: walk the DeclType tree and handle dynamic subtrees under externalRefs and applied.
	targetNode := walkDeclType(rootType, path[1:])
	if (root == "externalRefs" || root == "applied") && isDynDeclType(targetNode) {
		return estimateDynamicPlatformNodeSize(element.Type())
	}

	// Step 5: resolve bounds for parameters, environmentConfigs, workload, metadata, and dataplane.
	schemaRoot := e.isSchemaRoot(root)
	size := estimateDeclTypeNodeSize(schemaRoot, targetNode, element.Type())
	if e.recorder != nil && size != nil && schemaRoot {
		if recRoot, recPath, recRootType := e.resolveSchemaRecordPath(root, path, rootType); len(recPath) > 0 {
			recordMissingBounds(e.recorder, recRoot, recPath, recRootType, targetNode, element.Type(), size.Max)
		}
	}
	return size
}

// estimateUnpathedNodeSize handles AST nodes that have no variable path.
//   - If cel-go already set ComputedSize, such as from .filter() or .map(), return it.
//   - If the node is a string, return assumedStringLength (253 characters).
//   - For any other unpathed list or map without ComputedSize, such as oc_merge over an
//     unbounded map or cel.bind(a, metadata.annotations, a), return nil so cel-go charges
//     math.MaxUint64 instead of capping an unbounded collection at 2,500.
func estimateUnpathedNodeSize(element checker.AstNode) *checker.SizeEstimate {
	if cs := element.ComputedSize(); cs != nil {
		return cs
	}
	return stringSizeOrNil(element.Type())
}

// estimateResourceNodeSize bounds `resource.*` references in post-render validations,
// which inspect rendered Kubernetes objects rather than input schemas.
// Annotations use Kubernetes's 256 KiB entry/value ceilings; other collections use
// DefaultDeclTypeMaxItems (2,500) so 1D checks pass while O(N^2) loops are rejected.
func estimateResourceNodeSize(path []string, t *types.Type) *checker.SizeEstimate {
	if isResourceAnnotations(path) {
		return sizeUpTo(uint64(limits.MaxAnnotationEntries))
	}
	if isResourceAnnotationValue(path) {
		return sizeUpTo(uint64(limits.MaxAnnotationValueLength))
	}
	if size := stringSizeOrNil(t); size != nil {
		return size
	}
	return sizeUpTo(uint64(limits.DefaultDeclTypeMaxItems))
}

func isResourceAnnotations(path []string) bool {
	return len(path) == 3 && path[1] == "metadata" && path[2] == "annotations"
}

func isResourceAnnotationValue(path []string) bool {
	return len(path) >= 4 && path[1] == "metadata" && path[2] == "annotations"
}

// estimateDynamicPlatformNodeSize bounds dynamic fields inside platform-bounded objects,
// such as externalRefs['id'].spec.data or applied['id'].status.conditions.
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

// estimateDeclTypeNodeSize converts a DeclType node into a SizeEstimate using four rules:
//
//  1. Explicit bound (node.MaxElements > 0). Use the declared bound clamped to
//     maxDeclaredObjectSizeBytes (3 MiB, kube-apiserver's request body limit). Single
//     annotation values also use this branch because reflect.go sets their ElemType to
//     MaxAnnotationValueLength (256 KiB).
//  2. Platform root with no bound. Strings default to 253 characters, while unbounded
//     maps and lists such as Workflow metadata.labels return nil so cel-go charges math.MaxUint64.
//  3. Schema root of DynType (untyped object or additionalProperties: true). If CEL typed
//     the access as string, return DefaultMaxLength (1.5 MiB) instead of 253 bytes.
//     Otherwise return nil.
//  4. Schema root with omitted bound (MaxElements == 0). Return the maximum number of
//     elements or characters that fit in a 1.5 MiB etcd object (MaxObjectSizeBytes).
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

	if isDynDeclType(node) && elemType == types.StringType {
		return sizeUpTo(DefaultMaxLength)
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

// walkDeclType follows path from node and returns the resolved type, or nil if any segment
// cannot be resolved. Segments are object field names or synthetic collection markers.
func walkDeclType(node *apiservercel.DeclType, path []string) *apiservercel.DeclType {
	for _, segment := range path {
		node = stepDeclType(node, segment)
		if node == nil {
			return nil
		}
	}
	return node
}

// stepDeclType advances one path segment down a DeclType tree:
//   - DynType stays DynType for any child access, such as untypedObj.a.b.
//   - "@items" and "@values" step into a list's element type or a map's value type.
//   - "@keys" and "@indices" step into a map's key type.
//   - Any other segment looks up a named field first, and falls back to ElemType when
//     stepping into a map with a literal string key such as metadata.annotations["foo"].
func stepDeclType(node *apiservercel.DeclType, segment string) *apiservercel.DeclType {
	if node == nil {
		return nil
	}
	if isDynDeclType(node) {
		return node
	}
	switch segment {
	case pathSegItems, pathSegValues:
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
	rootType *apiservercel.DeclType,
	node *apiservercel.DeclType,
	elemType *types.Type,
	assumed uint64,
) {
	if node == nil || node.MaxElements > 0 {
		return
	}
	fieldPath, yamlPath, limitName := formatPathsAndLimit(root, path, rootType, node, elemType)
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

func formatPathsAndLimit(root string, path []string, rootType, node *apiservercel.DeclType, elemType *types.Type) (string, string, string) {
	fieldPath := root
	yamlPath := fmt.Sprintf("spec.%s.openAPIV3Schema", root)
	cur := rootType
	for _, seg := range path[1:] {
		var ok bool
		fieldPath, yamlPath, ok = appendSchemaPathSegment(cur, seg, fieldPath, yamlPath)
		if !ok {
			return "", "", ""
		}
		cur = stepDeclType(cur, seg)
	}
	return fieldPath, yamlPath, limitNameForDeclType(node, elemType)
}

func appendSchemaPathSegment(cur *apiservercel.DeclType, seg, fieldPath, yamlPath string) (string, string, bool) {
	switch seg {
	case pathSegItems:
		if cur != nil && cur.IsMap() {
			return fieldPath + "[]", yamlPath + yamlSegAdditionalProps, true
		}
		return fieldPath + "[]", yamlPath + ".items", true
	case pathSegValues:
		return fieldPath + "[]", yamlPath + yamlSegAdditionalProps, true
	case "@keys", "@indices":
		// Synthetic map-key / list-index segments have no corresponding OpenAPI schema path.
		return "", "", false
	default:
		if cur != nil && cur.IsMap() {
			return fieldPath + "[]", yamlPath + yamlSegAdditionalProps, true
		}
		return fieldPath + "." + seg, yamlPath + ".properties." + seg, true
	}
}

func limitNameForDeclType(node *apiservercel.DeclType, elemType *types.Type) string {
	celType := node.CelType()
	if isDynDeclType(node) && elemType != nil {
		celType = elemType
	}
	if celType == nil {
		return ""
	}
	switch celType.Kind() {
	case types.ListKind:
		return limitMaxItems
	case types.MapKind:
		return limitMaxProperties
	case types.StringKind:
		return limitMaxLength
	default:
		return ""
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

// cel-go's own pricing constant, mirrored so custom function estimates stay consistent.
const stringTraversalCostFactor = 0.1 // cost units per byte of string traversed

// maxStringExprDepth caps recursion in exprStringBytes / listElemStringBytes.
const maxStringExprDepth = 16

const fnOrValue = "orValue"

// EstimateCallCost computes costs for OpenChoreo oc_* functions, optional helpers, and add_string.
// Standard cel-go extension functions are handled by cel-go's built-in estimators.
func (e *declTypeCostEstimator) EstimateCallCost(function, overloadID string, target *checker.AstNode, args []checker.AstNode) *checker.CallEstimate {
	switch function {
	case "oc_hash":
		return e.ocHashEstimate(args)

	case "join":
		return e.estimateJoinCall(target, args)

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
		return e.estimateStringConcat(overloadID, args)

	case operators.OptSelect:
		return e.estimateOptionalSelect(args)

	case operators.OptIndex:
		return e.estimateOptionalIndex(args)

	case fnOrValue:
		return estimateOrValue(target, args)

	case "or":
		return estimateOrValue(target, args)

	case fnValue:
		return estimateOptionalValue(target)

	case "string":
		return e.estimateStringConv(args)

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

// estimateOptionalSelect computes the cost and result size of optional field access `a.?b`.
// Without this hook, cel-go returns ResultSize = nil for `_?._`, so
// `parameters.?items.orValue([]).map(...)` would lose the schema bound on parameters.items.
// This method reconstructs basePath + fieldName, looks up its size with EstimateSize,
// and attaches that ResultSize for downstream .orValue() and .map() calls.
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
	sz := e.EstimateSize(pathAstNode{pathParts: fullPath})
	if sz == nil && e.isSchemaRoot(basePath[0]) {
		if cs := args[0].ComputedSize(); cs != nil {
			sz = cs
		} else {
			sz = e.EstimateSize(pathAstNode{pathParts: basePath})
		}
	}
	return &checker.CallEstimate{
		CostEstimate: checker.FixedCostEstimate(1),
		ResultSize:   sz,
	}
}

// estimateOptionalIndex prices optional indexing `a[?k]` (operator `_[?_]`), including
// `workload.toEndpointResources(k)` which expands to `derived.endpointResources[?k]`.
// Without this hook, cel-go drops ResultSize to nil so downstream .value()/.orValue([])
// loses the map/list element bound (e.g. MaxEndpointResourcesPerEp = 256).
func (e *declTypeCostEstimator) estimateOptionalIndex(args []checker.AstNode) *checker.CallEstimate {
	if len(args) != 2 {
		return nil
	}
	basePath := e.resolveNodePath(args[0])
	if len(basePath) == 0 {
		return nil
	}
	elemPath := append(append([]string(nil), basePath...), pathSegItems)
	sz := e.EstimateSize(pathAstNode{pathParts: elemPath})
	return &checker.CallEstimate{
		CostEstimate: checker.FixedCostEstimate(1),
		ResultSize:   sz,
	}
}

// estimateOrValue computes the cost and result size of `opt.orValue(fallback)`.
// The result size is max(opt, fallback). When the optional target has unknown size (nil),
// ResultSize stays nil so `orValue([])` cannot reduce an unbounded collection to 0.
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

func isTypeVal(arg checker.AstNode) bool {
	return arg.Type() != nil && arg.Type().Kind() == types.TypeKind
}

// estimateStringConv prices `string(x)` when `x` is a dyn node (e.g. a bounded oneOf union).
// cel-go's built-in sizeOrUnknown skips EstimateSize for dyn arguments, causing BytesToString
// to charge math.MaxUint64/10 even when the schema bounds x. If EstimateSize returns nil,
// we return nil so cel-go fails closed.
func (e *declTypeCostEstimator) estimateStringConv(args []checker.AstNode) *checker.CallEstimate {
	if len(args) != 1 || args[0].Type() == nil {
		return nil
	}
	switch args[0].Type().Kind() {
	case types.IntKind, types.UintKind, types.BoolKind, types.DoubleKind:
		return callEstimate(1, 0, 24)
	case types.DynKind:
	default:
		return nil
	}
	sz := e.EstimateSize(args[0])
	if sz == nil {
		return nil
	}
	return callEstimate(satAdd(1, traversalCost(sz.Max)), 0, sz.Max)
}

// estimateOptionalValue computes the cost of `opt.value()`, which optMap and optFlatMap
// also emit, and forwards the target's ComputedSize to downstream comprehensions.
func estimateOptionalValue(target *checker.AstNode) *checker.CallEstimate {
	if target == nil {
		return nil
	}
	return &checker.CallEstimate{
		CostEstimate: checker.FixedCostEstimate(1),
		ResultSize:   (*target).ComputedSize(),
	}
}

// estimateMerge computes the cost of `oc_merge(a, b)`. Variadic calls expand into nested
// binary calls. At runtime, oc_merge copies every key from both maps, costing 1 + len(a) + len(b).
// If either operand has unknown size or is not a map, this returns math.MaxUint64 and nil ResultSize.
func estimateMerge(args []checker.AstNode) *checker.CallEstimate {
	if len(args) < 2 || !isBoundedMapArg(args[0]) || !isBoundedMapArg(args[1]) {
		return &checker.CallEstimate{
			CostEstimate: checker.CostEstimate{Min: 1, Max: math.MaxUint64},
		}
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

// estimateStringConcat computes the cost of string concatenation `a + b` (add_string).
// Unknown operands fall back to DefaultMaxLength. The result size satAdd(a, b) is not
// clamped to 1.5 MiB so repeated doubling chains grow past the expression cost limit.
func (e *declTypeCostEstimator) estimateStringConcat(overloadID string, args []checker.AstNode) *checker.CallEstimate {
	if overloadID != "add_string" {
		return nil
	}
	a := e.argStringSizeMax(args, 0, DefaultMaxLength)
	b := e.argStringSizeMax(args, 1, DefaultMaxLength)
	resSize := satAdd(a, b)
	return callEstimate(satAdd(1, traversalCost(resSize)), 0, resSize)
}

func (e *declTypeCostEstimator) argStringSizeMax(args []checker.AstNode, idx int, fallback uint64) uint64 {
	if idx < len(args) {
		if sz := args[idx].ComputedSize(); sz != nil {
			return sz.Max
		}
		if expr := args[idx].Expr(); expr != nil && expr.Kind() == celast.IdentKind {
			if b, ok := e.iterVarStringBounds[expr.AsIdent()]; ok {
				return b
			}
		}
	}
	return fallback
}

// nameCallEstimate computes the cost of oc_generate_name and oc_dns_label.
// The call traverses its input once and truncates the result to maxResult.
// List arguments resolve each element's schema or platform byte bound.
func (e *declTypeCostEstimator) nameCallEstimate(args []checker.AstNode, maxResult uint64) *checker.CallEstimate {
	bytes := e.nameInputBytes(args)
	return callEstimate(satAdd(satAdd(1, bytes), traversalCost(bytes)), 0, min(bytes, maxResult))
}

// estimateJoinCall computes the cost of list.join(sep).
// It charges 1 + traversalCost(resSize) and sets ResultSize to resSize so downstream calls
// such as oc_hash(tags.join(",")) receive the worst-case joined string length.
func (e *declTypeCostEstimator) estimateJoinCall(target *checker.AstNode, args []checker.AstNode) *checker.CallEstimate {
	if target == nil {
		return nil
	}
	bytes := e.listArgStringBytes(*target)
	if len(args) == 1 && args[0].ComputedSize() != nil {
		if elemCount := (*target).ComputedSize(); elemCount != nil {
			sepTotal := satMul(elemCount.Max, args[0].ComputedSize().Max)
			bytes = satAdd(bytes, sepTotal)
		} else {
			return &checker.CallEstimate{
				CostEstimate: checker.CostEstimate{Min: 1, Max: math.MaxUint64},
			}
		}
	}
	return callEstimate(satAdd(satAdd(1, bytes), traversalCost(bytes)), 0, bytes)
}

// ocHashEstimate computes the cost of oc_hash, which hashes every byte of its input
// and returns an 8-byte hex string.
func (e *declTypeCostEstimator) ocHashEstimate(args []checker.AstNode) *checker.CallEstimate {
	bytes := DefaultMaxLength
	if len(args) > 0 {
		bytes = e.stringArgBytes(args[0])
	}
	return callEstimate(1+traversalCost(bytes), 8, 8)
}

func (e *declTypeCostEstimator) nameInputBytes(args []checker.AstNode) uint64 {
	var total uint64
	for _, arg := range args {
		if isListNode(arg) {
			total = satAdd(total, e.listArgStringBytes(arg))
			continue
		}
		total = satAdd(total, e.stringArgBytes(arg))
	}
	return total
}

func isListNode(arg checker.AstNode) bool {
	return arg.Type() != nil && arg.Type().Kind() == types.ListKind
}

func (e *declTypeCostEstimator) stringArgBytes(arg checker.AstNode) uint64 {
	if b, ok := e.estimatePathStringBytes(e.resolveNodePath(arg)); ok {
		return b
	}
	if expr := arg.Expr(); expr != nil && expr.Kind() == celast.IdentKind {
		if b, ok := e.iterVarStringBounds[expr.AsIdent()]; ok {
			return b
		}
	}
	if expr := arg.Expr(); expr != nil && expr.Kind() == celast.CallKind {
		return e.stringArgCallBytes(arg, expr.AsCall())
	}
	if sz := arg.ComputedSize(); sz != nil {
		return sz.Max
	}
	return e.exprStringBytes(arg.Expr(), nil, 0)
}

// collectIterVarBounds walks an expression AST and records the worst-case string byte bound
// for each comprehension iteration variable from its IterRange. When the same variable name
// appears in multiple comprehensions, it keeps the larger bound.
func (e *declTypeCostEstimator) collectIterVarBounds(expr celast.Expr) {
	if expr == nil {
		return
	}
	switch expr.Kind() {
	case celast.ComprehensionKind:
		comp := expr.AsComprehension()
		elemBytes := e.listElemStringBytes(comp.IterRange(), 0)
		if comp.IterVar2() != "" {
			e.recordIterVarBound(comp.IterVar(), min(elemBytes, assumedStringLength))
			e.recordIterVarBound(comp.IterVar2(), elemBytes)
			e.recordIterVarType(comp.IterVar2(), comp.IterRange())
		} else {
			e.recordIterVarBound(comp.IterVar(), elemBytes)
			e.recordIterVarType(comp.IterVar(), comp.IterRange())
		}
		e.collectIterVarBounds(comp.IterRange())
		e.collectIterVarBounds(comp.AccuInit())
		e.collectIterVarBounds(comp.LoopCondition())
		e.collectIterVarBounds(comp.LoopStep())
		e.collectIterVarBounds(comp.Result())
	case celast.CallKind:
		call := expr.AsCall()
		e.collectIterVarBounds(call.Target())
		for _, a := range call.Args() {
			e.collectIterVarBounds(a)
		}
	case celast.SelectKind:
		e.collectIterVarBounds(expr.AsSelect().Operand())
	case celast.ListKind:
		for _, el := range expr.AsList().Elements() {
			e.collectIterVarBounds(el)
		}
	case celast.MapKind:
		for _, entry := range expr.AsMap().Entries() {
			me := entry.AsMapEntry()
			e.collectIterVarBounds(me.Key())
			e.collectIterVarBounds(me.Value())
		}
	}
}

func (e *declTypeCostEstimator) recordIterVarBound(varName string, elemBytes uint64) {
	if varName == "" {
		return
	}
	if e.iterVarStringBounds == nil {
		e.iterVarStringBounds = make(map[string]uint64)
	}
	if prev, ok := e.iterVarStringBounds[varName]; !ok || elemBytes > prev {
		e.iterVarStringBounds[varName] = elemBytes
	}
}

func (e *declTypeCostEstimator) stringArgCallBytes(arg checker.AstNode, call celast.CallExpr) uint64 {
	if call.FunctionName() == "join" {
		if sz := arg.ComputedSize(); sz != nil {
			return sz.Max
		}
		return DefaultMaxLength
	}
	return e.exprCallStringBytes(arg.Expr(), nil, 0)
}

func (e *declTypeCostEstimator) recordIterVarType(varName string, iterRange celast.Expr) {
	if varName == "" || iterRange == nil {
		return
	}
	path := extractExprPath(unwrapElementPreserving(iterRange))
	if len(path) == 0 {
		return
	}
	rootType := e.rootTypes[path[0]]
	if rootType == nil {
		return
	}
	node := walkDeclType(rootType, path[1:])
	if node == nil || node.ElemType == nil {
		return
	}
	if e.iterVarTypes == nil {
		e.iterVarTypes = make(map[string]*apiservercel.DeclType)
	}
	e.iterVarTypes[varName] = node.ElemType
}

func (e *declTypeCostEstimator) estimatePathStringBytes(path []string) (uint64, bool) {
	if len(path) == 0 {
		return 0, false
	}
	if iterDT := e.iterVarTypes[path[0]]; iterDT != nil && len(path) > 1 {
		target := walkDeclType(iterDT, path[1:])
		if sz := estimateDeclTypeNodeSize(false, target, types.StringType); sz != nil {
			return sz.Max, true
		}
	}
	if !e.isKnownRoot(path[0]) {
		return 0, false
	}
	sz := e.EstimateSize(pathAstNode{pathParts: path, nodeType: types.StringType})
	if sz == nil {
		return 0, false
	}
	return sz.Max, true
}

func (e *declTypeCostEstimator) isKnownRoot(root string) bool {
	return root == rootResource || e.rootTypes[root] != nil
}

// listArgStringBytes computes the worst-case total string bytes across a list passed to
// oc_generate_name, oc_dns_label, or join:
//   - For a list literal such as [metadata.name, parameters.suffix], it sums each element's
//     string bound with exprStringBytes.
//   - For a non-literal list, it reads the element count from ComputedSize or EstimateSize
//     (returning math.MaxUint64 if unbounded) and multiplies by listElemStringBytes.
func (e *declTypeCostEstimator) listArgStringBytes(arg checker.AstNode) uint64 {
	if expr := arg.Expr(); expr != nil && expr.Kind() == celast.ListKind {
		var sum uint64
		for _, el := range expr.AsList().Elements() {
			sum = satAdd(sum, e.exprStringBytes(el, nil, 0))
		}
		return sum
	}
	elemCount, ok := e.listArgCount(arg)
	if !ok {
		return math.MaxUint64
	}
	return satMul(elemCount, e.listElemStringBytes(arg.Expr(), 0))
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

func (e *declTypeCostEstimator) listElemStringBytes(expr celast.Expr, depth int) uint64 {
	if expr == nil || depth > maxStringExprDepth {
		return DefaultMaxLength
	}
	unwrapped := unwrapElementPreserving(expr)
	if unwrapped == nil {
		return DefaultMaxLength
	}
	if path := extractExprPath(unwrapped); len(path) > 0 {
		return e.itemPathStringBytes(path)
	}
	return e.derivedListElemStringBytes(unwrapped, depth)
}

func (e *declTypeCostEstimator) itemPathStringBytes(path []string) uint64 {
	itemPath := append(slices.Clone(path), pathSegItems)
	if b, ok := e.estimatePathStringBytes(itemPath); ok {
		return b
	}
	return DefaultMaxLength
}

func (e *declTypeCostEstimator) derivedListElemStringBytes(expr celast.Expr, depth int) uint64 {
	if expr.Kind() == celast.ComprehensionKind {
		return e.mapElemStringBytes(expr.AsComprehension(), depth)
	}
	if expr.Kind() == celast.CallKind {
		call := expr.AsCall()
		if isSplitMemberCall(call) {
			return e.exprStringBytes(call.Target(), nil, depth+1)
		}
		if call.FunctionName() == operators.Add && len(call.Args()) == 2 {
			return max(
				e.listElemStringBytes(call.Args()[0], depth+1),
				e.listElemStringBytes(call.Args()[1], depth+1),
			)
		}
	}
	return DefaultMaxLength
}

func isSplitMemberCall(call celast.CallExpr) bool {
	return call.IsMemberFunction() && call.FunctionName() == "split"
}

func (e *declTypeCostEstimator) mapElemStringBytes(comp celast.ComprehensionExpr, depth int) uint64 {
	if comp.AccuInit().Kind() != celast.ListKind {
		return DefaultMaxLength
	}
	elemExpr, ok := mapLoopStepElem(comp.LoopStep(), comp.AccuVar())
	if !ok {
		return DefaultMaxLength
	}
	iterBytes := e.listElemStringBytes(comp.IterRange(), depth+1)
	return e.exprStringBytes(elemExpr, map[string]uint64{comp.IterVar(): iterBytes}, depth+1)
}

func mapLoopStepElem(step celast.Expr, accuVar string) (celast.Expr, bool) {
	if step == nil || step.Kind() != celast.CallKind {
		return nil, false
	}
	call := step.AsCall()
	if call.FunctionName() == operators.Conditional {
		return conditionalMapElem(call.Args(), accuVar)
	}
	return singleAppendElem(step, accuVar)
}

func conditionalMapElem(args []celast.Expr, accuVar string) (celast.Expr, bool) {
	if len(args) != 3 || !isIdent(args[2], accuVar) {
		return nil, false
	}
	return singleAppendElem(args[1], accuVar)
}

func singleAppendElem(expr celast.Expr, accuVar string) (celast.Expr, bool) {
	if expr == nil || expr.Kind() != celast.CallKind {
		return nil, false
	}
	call := expr.AsCall()
	args := call.Args()
	if call.FunctionName() != operators.Add || len(args) != 2 {
		return nil, false
	}
	return appendRHS(args, accuVar)
}

func appendRHS(args []celast.Expr, accuVar string) (celast.Expr, bool) {
	if !isIdent(args[0], accuVar) || args[1].Kind() != celast.ListKind {
		return nil, false
	}
	elems := args[1].AsList().Elements()
	if len(elems) != 1 {
		return nil, false
	}
	return elems[0], true
}

func isIdent(expr celast.Expr, name string) bool {
	return expr != nil && expr.Kind() == celast.IdentKind && expr.AsIdent() == name
}

func (e *declTypeCostEstimator) exprStringBytes(expr celast.Expr, varBytes map[string]uint64, depth int) uint64 {
	if expr == nil || depth > maxStringExprDepth {
		return DefaultMaxLength
	}
	if expr.Kind() == celast.IdentKind {
		return e.identStringBytes(expr.AsIdent(), varBytes)
	}
	return e.exprNonIdentStringBytes(expr, varBytes, depth)
}

func (e *declTypeCostEstimator) exprNonIdentStringBytes(expr celast.Expr, varBytes map[string]uint64, depth int) uint64 {
	if expr.Kind() == celast.LiteralKind {
		return literalStringBytes(expr)
	}
	if b, ok := e.estimatePathStringBytes(extractExprPath(expr)); ok {
		return b
	}
	if expr.Kind() == celast.CallKind {
		return e.exprCallStringBytes(expr, varBytes, depth)
	}
	return DefaultMaxLength
}

func (e *declTypeCostEstimator) identStringBytes(name string, varBytes map[string]uint64) uint64 {
	if b, ok := varBytes[name]; ok {
		return b
	}
	if b, ok := e.iterVarStringBounds[name]; ok {
		return b
	}
	if b, ok := e.estimatePathStringBytes([]string{name}); ok {
		return b
	}
	return DefaultMaxLength
}

func literalStringBytes(expr celast.Expr) uint64 {
	if s, ok := expr.AsLiteral().Value().(string); ok {
		return uint64(len(s))
	}
	return DefaultMaxLength
}

func (e *declTypeCostEstimator) exprCallStringBytes(expr celast.Expr, varBytes map[string]uint64, depth int) uint64 {
	call := expr.AsCall()
	args := call.Args()
	switch call.FunctionName() {
	case operators.Conditional:
		return e.conditionalStringBytes(args, varBytes, depth)
	case operators.Add:
		return e.addStringBytes(args, varBytes, depth)
	case fnOrValue:
		return e.orValueStringBytes(call, args, varBytes, depth)
	case "lowerAscii", "upperAscii", "trim", "reverse":
		if call.IsMemberFunction() && call.Target() != nil {
			return e.exprStringBytes(call.Target(), varBytes, depth+1)
		}
		return DefaultMaxLength
	case "strings.quote":
		if len(args) == 1 {
			return satAdd(satMul(e.exprStringBytes(args[0], varBytes, depth+1), 2), 2)
		}
		return DefaultMaxLength
	case "string":
		if len(args) == 1 {
			return e.exprStringBytes(args[0], varBytes, depth+1)
		}
		return DefaultMaxLength
	case "size":
		return 24
	default:
		return fixedOutputStringBytes(call.FunctionName())
	}
}

func (e *declTypeCostEstimator) conditionalStringBytes(args []celast.Expr, varBytes map[string]uint64, depth int) uint64 {
	if len(args) != 3 {
		return DefaultMaxLength
	}
	return max(
		e.exprStringBytes(args[1], varBytes, depth+1),
		e.exprStringBytes(args[2], varBytes, depth+1),
	)
}

func (e *declTypeCostEstimator) addStringBytes(args []celast.Expr, varBytes map[string]uint64, depth int) uint64 {
	if len(args) != 2 {
		return DefaultMaxLength
	}
	return satAdd(
		e.exprStringBytes(args[0], varBytes, depth+1),
		e.exprStringBytes(args[1], varBytes, depth+1),
	)
}

func (e *declTypeCostEstimator) orValueStringBytes(call celast.CallExpr, args []celast.Expr, varBytes map[string]uint64, depth int) uint64 {
	if !call.IsMemberFunction() || len(args) != 1 {
		return DefaultMaxLength
	}
	return max(
		e.exprStringBytes(call.Target(), varBytes, depth+1),
		e.exprStringBytes(args[0], varBytes, depth+1),
	)
}

func fixedOutputStringBytes(fn string) uint64 {
	switch fn {
	case "oc_hash":
		return 8
	case "oc_dns_label":
		return dnsLabelMaxLength
	case "oc_generate_name", "oc_generate_name_limit":
		return assumedStringLength
	default:
		return DefaultMaxLength
	}
}

// extractExprPath recovers a DeclType root path from a raw celast.Expr by walking from the
// outermost AST node to the root identifier and reversing the collected segments.
//
// It handles two cases where checker.AstNode.Path() is missing or truncated:
//   - Raw AST elements inside list literals have no AstNode wrapper.
//   - Call wrappers break cel-go's path tracking. For example, dyn(parameters).hosts has a
//     truncated path ["hosts"], and chained optional selects such as parameters.?nested.?items
//     have an empty path.
//
// Supported AST shapes (any other shape returns nil):
//   - Ident (`parameters`) returns ["parameters"].
//   - Select (`a.b`) appends "b" and continues into `a`.
//   - Non-member `dyn(x)` unwraps `dyn` and continues into `x`.
//   - Optional select (`a.?b`) appends literal "b" and continues into `a`.
//   - Index or optional index (`a[k]`, `a[?k]`) appends a string literal key, or appends
//     "@items" for an integer or dynamic index.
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

// isEmptyOrLiteralFallback reports whether an orValue(fallback) call's fallback is a scalar
// literal or an empty map/list literal, so unwrapping call.Target() cannot undercount a larger
// fallback collection.
func isEmptyOrLiteralFallback(args []celast.Expr) bool {
	if len(args) != 1 || args[0] == nil {
		return false
	}
	switch args[0].Kind() {
	case celast.LiteralKind:
		return true
	case celast.MapKind:
		return args[0].AsMap().Size() == 0
	case celast.ListKind:
		return args[0].AsList().Size() == 0
	default:
		return false
	}
}

// callEstimate builds an estimate costing between 1 and maxCost whose result is
// between minResult and maxResult in size.
func callEstimate(maxCost, minResult, maxResult uint64) *checker.CallEstimate {
	return &checker.CallEstimate{
		CostEstimate: checker.CostEstimate{Min: 1, Max: maxCost},
		ResultSize:   &checker.SizeEstimate{Min: minResult, Max: maxResult},
	}
}

// traversalCost returns cel-go's charge for traversing n bytes of a string, ceil(0.1 * n).
func traversalCost(n uint64) uint64 {
	return uint64(math.Ceil(float64(n) * stringTraversalCostFactor))
}

// EnvOptions returns a cel.EnvOption that installs static cost overrides for list_distinct,
// list_join, and list_join_string. Apply it after ext.Lists and ext.Strings on the cel.Env.
type declTypeEstimatorUnwrapper interface {
	declTypeEstimator() *declTypeCostEstimator
}

func (e *declTypeCostEstimator) declTypeEstimator() *declTypeCostEstimator {
	return e
}

func EnvOptions() cel.EnvOption {
	return cel.CostEstimatorOptions(
		distinctCostOption(),
		joinCostOption("list_join"),
		joinCostOption("list_join_string"),
		splitLimitCostOption(),
		flattenCostOption("list_flatten"),
		sortByStringCostOption(),
		listsRangeCostOption(),
	)
}

func listsRangeCostOption() checker.CostOption {
	return checker.OverloadCostEstimate("lists_range", func(estimator checker.CostEstimator, _ *checker.AstNode, args []checker.AstNode) *checker.CallEstimate {
		if len(args) != 1 || args[0].Expr() == nil || args[0].Expr().Kind() != celast.LiteralKind {
			return nil
		}
		n, ok := args[0].Expr().AsLiteral().Value().(int64)
		if !ok {
			return nil
		}
		if u, ok := estimator.(declTypeEstimatorUnwrapper); ok {
			if dce := u.declTypeEstimator(); dce != nil && dce.listsRangeLimit > 0 && n > dce.listsRangeLimit {
				return &checker.CallEstimate{
					CostEstimate: checker.CostEstimate{Min: 1, Max: math.MaxUint64},
				}
			}
		}
		return nil
	})
}

// flattenCostOption overrides ext.Lists's list_flatten for comprehensions that emit a small
// literal list per iteration (e.g. workload.endpoints.transformList(..., cond ? [name] : []).flatten()),
// where cel-go's default estimator loses the inner list size and returns unbounded.
func flattenCostOption(overloadID string) checker.CostOption {
	return checker.OverloadCostEstimate(overloadID, func(estimator checker.CostEstimator, target *checker.AstNode, _ []checker.AstNode) *checker.CallEstimate {
		if target == nil || (*target).Expr() == nil {
			return nil
		}
		sz := (*target).ComputedSize()
		if sz == nil {
			sz = estimator.EstimateSize(*target)
		}
		if sz == nil {
			return nil
		}
		var innerMax uint64
		if (*target).Expr().Kind() == celast.ComprehensionKind {
			comp := (*target).Expr().AsComprehension()
			elemExpr, ok := mapLoopStepElem(comp.LoopStep(), comp.AccuVar())
			if !ok {
				return nil
			}
			var okLen bool
			innerMax, okLen = maxLiteralListLen(elemExpr)
			if !okLen {
				return nil
			}
		} else if u, ok := estimator.(declTypeEstimatorUnwrapper); ok {
			dce := u.declTypeEstimator()
			if dce == nil {
				return nil
			}
			path := dce.resolveNodePath(*target)
			if len(path) == 0 {
				return nil
			}
			itemSz := dce.EstimateSize(pathAstNode{pathParts: append(slices.Clone(path), pathSegItems)})
			if itemSz == nil {
				return nil
			}
			innerMax = itemSz.Max
		} else {
			return nil
		}
		outMax := satMul(sz.Max, innerMax)
		return callEstimate(satAdd(1, outMax), 0, outMax)
	})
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

// listElemStringLen returns the worst-case byte length of string/bytes elements in target,
// falling back to assumedStringLength when the path or element bound is unavailable.
func listElemStringLen(estimator checker.CostEstimator, target *checker.AstNode) uint64 {
	if target != nil {
		if u, ok := estimator.(declTypeEstimatorUnwrapper); ok {
			if dce := u.declTypeEstimator(); dce != nil {
				if path := dce.resolveNodePath(*target); len(path) > 0 {
					if b, ok := dce.estimatePathStringBytes(append(slices.Clone(path), pathSegItems)); ok {
						return b
					}
				}
			}
		}
	}
	return assumedStringLength
}

// sortByStringCostOption overrides ext.Lists's list_string_sortByAssociatedKeys estimator,
// matching cel-go@v0.31.0's quadratic runtime tracker (n^2 * (2 + string traversal)).
func sortByStringCostOption() checker.CostOption {
	return checker.OverloadCostEstimate("list_string_sortByAssociatedKeys", func(estimator checker.CostEstimator, target *checker.AstNode, _ []checker.AstNode) *checker.CallEstimate {
		if target == nil {
			return nil
		}
		sz := (*target).ComputedSize()
		if sz == nil {
			sz = estimator.EstimateSize(*target)
		}
		if sz == nil {
			return nil
		}
		n := sz.Max
		perCmp := satAdd(2, traversalCost(listElemStringLen(estimator, target)))
		cost := satAdd(11, satMul(satMul(n, n), perCmp))
		return &checker.CallEstimate{
			CostEstimate: checker.FixedCostEstimate(cost),
			ResultSize:   &checker.SizeEstimate{Min: 0, Max: n},
		}
	})
}

// splitLimitCostOption overrides ext.Strings's string_split_string_int estimator so a positive
// literal limit caps the returned list's ResultSize.Max to min(len+1, limit) and includes
// list allocation and traversal overhead.
func splitLimitCostOption() checker.CostOption {
	return checker.OverloadCostEstimate("string_split_string_int", func(estimator checker.CostEstimator, target *checker.AstNode, args []checker.AstNode) *checker.CallEstimate {
		if target == nil || len(args) != 2 || args[1].Expr() == nil || args[1].Expr().Kind() != celast.LiteralKind {
			return nil
		}
		limitVal, ok := args[1].Expr().AsLiteral().Value().(int64)
		if !ok || limitVal < 0 {
			return nil
		}
		sz := (*target).ComputedSize()
		if sz == nil {
			sz = estimator.EstimateSize(*target)
		}
		if sz == nil {
			return nil
		}
		resMax := min(satAdd(sz.Max, 1), uint64(limitVal))
		cost := satAdd(11, satAdd(traversalCost(sz.Max), resMax))
		return callEstimate(cost, 0, resMax)
	})
}

// joinCostOption overrides ext.Strings's list_join and list_join_string estimators, which
// assume every list element has length 1. Joins instead run through
// declTypeCostEstimator.estimateJoinCall so downstream calls such as oc_hash receive actual
// element byte bounds.
func joinCostOption(overloadID string) checker.CostOption {
	return checker.OverloadCostEstimate(overloadID, func(estimator checker.CostEstimator, target *checker.AstNode, args []checker.AstNode) *checker.CallEstimate {
		return estimator.EstimateCallCost("join", overloadID, target, args)
	})
}

// distinctCostOption overrides ext.Lists's list_distinct estimator so bounded intermediate
// lists such as [a, b].filter(...).map(...).distinct() use their ComputedSize instead of
// saturating to MaxUint64. Lists with unknown size return nil.
func distinctCostOption() checker.CostOption {
	return checker.OverloadCostEstimate("list_distinct", func(estimator checker.CostEstimator, target *checker.AstNode, _ []checker.AstNode) *checker.CallEstimate {
		if target == nil {
			return nil
		}
		sz := (*target).ComputedSize()
		if sz == nil {
			sz = estimator.EstimateSize(*target)
		}
		if sz == nil {
			return nil
		}
		n := sz.Max
		perCmp := satAdd(2, traversalCost(listElemStringLen(estimator, target)))
		if (*target).Type() != nil && len((*target).Type().Parameters()) == 1 {
			elemT := (*target).Type().Parameters()[0]
			if elemT.Kind() != types.StringKind && elemT.Kind() != types.BytesKind && elemT.Kind() != types.DynKind {
				perCmp = 2
			}
		}
		cost := satAdd(11, satMul(satMul(n, n), perCmp))
		return &checker.CallEstimate{
			CostEstimate: checker.FixedCostEstimate(cost),
			ResultSize:   &checker.SizeEstimate{Min: 0, Max: n},
		}
	})
}
