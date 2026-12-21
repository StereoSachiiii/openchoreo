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

// declTypeCostEstimator plugs OpenChoreo's schema and platform size bounds into cel-go's
// static cost checker (checker.Cost). During env.EstimateCost, cel-go walks the compiled AST
// and asks this estimator two questions:
//
//   - EstimateSize(node):     what is the largest length/count this list, map, or string can have?
//   - EstimateCallCost(...):  how many cost units does this function/operator call take, and how
//     big can its return value be?
//
// Every top-level CEL variable in rootTypes falls into one of two groups:
//
//  1. Schema roots (parameters, environmentConfigs, plus any forEach loop variable derived from them):
//     Their bounds come from the template author's openAPIV3Schema (maxItems, maxProperties, maxLength).
//     If the author omits a bound, we fall back to the 1.5 MiB physical ceiling (etcd's default
//     object size limit) and record a MissingBound so the admission message tells the author
//     which YAML path needs a limit.
//
//  2. Platform roots (metadata, workload, configurations, dataplane, externalRefs, applied, resource):
//     Their bounds come from Go struct reflection + embedded Workload CRD markers (decltype/reflect.go)
//     and internal/limits. Authors cannot edit their schemas, so we never emit openAPIV3Schema
//     remediation hints for them. Annotations use Kubernetes's 256 KiB physical entry ceiling
//     (limits.MaxAnnotationEntries = 52,428), while Workflow metadata.labels has MaxElements = 0
//     and returns nil here so cel-go treats iteration over it as unbounded (math.MaxUint64).
type declTypeCostEstimator struct {
	// rootTypes maps each CEL variable (parameters, environmentConfigs, ...) to its type tree.
	rootTypes map[string]*apiservercel.DeclType
	// schemaRootPaths maps forEach loop variables derived from parameters/environmentConfigs
	// to their originating schema path (e.g. "svc" -> ["parameters", "svcs", "@items"]) so
	// unbounded fields inside forEach bodies both use the 1.5 MiB schema fallback and report
	// accurate openAPIV3Schema MissingBounds paths.
	schemaRootPaths map[string][]string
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

	pathSegItems           = "@items"
	pathSegValues          = "@values"
	rootResource           = "resource"
	yamlSegAdditionalProps = ".additionalProperties"
)

// newDeclTypeCostEstimator creates a size and cost estimator backed by the registered DeclTypes.
func newDeclTypeCostEstimator(roots map[string]*apiservercel.DeclType) *declTypeCostEstimator {
	return &declTypeCostEstimator{rootTypes: roots}
}

// withRootType returns a copy of the estimator with one extra (or overridden) root type.
// It is used to bind a forEach loop variable; when schemaPath is non-empty, the variable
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
	return &declTypeCostEstimator{rootTypes: roots, schemaRootPaths: sPaths, recorder: e.recorder}
}

// withRecorder returns a copy of the estimator with a fresh missing bounds recorder.
func (e *declTypeCostEstimator) withRecorder() (*declTypeCostEstimator, *missingBoundsRecorder) {
	rec := &missingBoundsRecorder{seen: make(map[string]bool)}
	est := &declTypeCostEstimator{
		rootTypes:       e.rootTypes,
		schemaRootPaths: e.schemaRootPaths,
		recorder:        rec,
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
	// Map forEach binds the loop variable to a synthetic MapEntry{key, value} wrapper
	// (internal/validation/component/foreach_types.go). Strip the wrapper's "value" segment
	// so the recorded OpenAPI path lands under additionalProperties; skip "key" (no schema path).
	if prefix[len(prefix)-1] == pathSegValues && len(suffix) > 0 {
		switch suffix[0] {
		case "key":
			return "", nil, nil
		case "value":
			suffix = suffix[1:]
		}
	}
	full := make([]string, 0, len(prefix)+len(suffix))
	full = append(full, prefix...)
	full = append(full, suffix...)
	return full[0], full, e.rootTypes[full[0]]
}

// EstimateSize returns the worst-case size (element count or character length) of the AST node,
// or nil to tell cel-go "size is unknown / unbounded" (which cel-go prices as math.MaxUint64).
//
// cel-go attaches a path slice to most variable/field accesses — for example, parameters.routes
// arrives as ["parameters", "routes"]. Resolution runs in 5 steps:
//
//  1. Path recovery: when cel-go gives an empty path (e.g. chained optional selects) or a
//     truncated path whose first segment is not a known root (e.g. cel-go turns
//     dyn(parameters).hosts into ["hosts"] because dyn() drops the operand path), we walk
//     element.Expr() with extractExprPath to recover the real root path.
//  2. Unpathed node (still len(path) == 0): intermediate expression results like .filter()/.map()
//     outputs or unpathed function calls -> estimateUnpathedNodeSize.
//  3. resource.* root: rendered Kubernetes manifests in post-render validations, which have no
//     input schema -> estimateResourceNodeSize (2,500 for collections, 253 for strings).
//  4. externalRefs.* / applied.* dynamic subtrees: platform-bounded maps whose inner payload is
//     untyped dyn (e.g. applied["db"].status.conditions) -> estimateDynamicPlatformNodeSize (100).
//  5. DeclType tree walk: walks e.rootTypes[root] with walkDeclType, resolves the bound via
//     estimateDeclTypeNodeSize, and records MissingBounds if a schema field lacked a bound.
func (e *declTypeCostEstimator) EstimateSize(element checker.AstNode) *checker.SizeEstimate {
	if element == nil {
		return nil
	}

	// Step 1: recover the full path when cel-go dropped or truncated it (e.g. dyn(parameters).hosts).
	path := e.resolveNodePath(element)
	// Step 2: no variable path at all (intermediate comprehension or function call result).
	if len(path) == 0 {
		return estimateUnpathedNodeSize(element)
	}

	// Step 3: post-render resource.* inspects rendered manifests, not input schemas.
	root := path[0]
	if root == rootResource {
		return estimateResourceNodeSize(path, element.Type())
	}

	rootType := e.rootTypes[root]
	if rootType == nil {
		return stringSizeOrNil(element.Type())
	}

	// Step 4: walk the DeclType tree; handle dynamic subtrees under externalRefs / applied.
	targetNode := walkDeclType(rootType, path[1:])
	if (root == "externalRefs" || root == "applied") && isDynDeclType(targetNode) {
		return estimateDynamicPlatformNodeSize(element.Type())
	}

	// Step 5: common path for parameters.*, environmentConfigs.*, workload.*, metadata.*, dataplane.*.
	schemaRoot := e.isSchemaRoot(root)
	size := estimateDeclTypeNodeSize(schemaRoot, targetNode, element.Type())
	if e.recorder != nil && size != nil && schemaRoot {
		if recRoot, recPath, recRootType := e.resolveSchemaRecordPath(root, path, rootType); len(recPath) > 0 {
			recordMissingBounds(e.recorder, recRoot, recPath, recRootType, targetNode, element.Type(), size.Max)
		}
	}
	return size
}

// estimateUnpathedNodeSize handles AST nodes that have no variable path (len(path) == 0):
//   - If cel-go already propagated a ComputedSize (for example, .filter() and .map() both have
//     AccuInit = [] so cel-go's costComprehension sets ComputedSize = rangeCnt), return it as-is.
//   - If the node is a string, fall back to assumedStringLength (253 chars).
//   - For any other unpathed list or map with no ComputedSize (such as oc_merge over an unbounded
//     map, or cel.bind(a, metadata.annotations, a)), return nil so cel-go fails closed to
//     math.MaxUint64 instead of shrinking an unbounded collection to 2,500.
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

// estimateDeclTypeNodeSize turns a resolved DeclType node into a SizeEstimate using 4 rules:
//
//  1. Explicit bound (node.MaxElements > 0): use the declared bound, clamped to the 3 MiB
//     kube-apiserver request body limit (maxDeclaredObjectSizeBytes) so absurd schema values
//     like maxItems: 999999999 stay physically grounded. Single annotation values also hit
//     this branch because reflect.go sets their ElemType to MaxAnnotationValueLength (256 KiB).
//  2. Platform root with no bound (!isSchemaRoot): strings default to 253 chars (Kubernetes
//     name length); unbounded maps/lists (e.g. Workflow metadata.labels) return nil so cel-go
//     prices iteration as math.MaxUint64.
//  3. Schema root that is DynType (untyped {} or additionalProperties: true): if the CEL
//     expression typed the access as string, assume the 1.5 MiB string ceiling (DefaultMaxLength)
//     instead of shrinking to 253 bytes; otherwise return nil (fail closed).
//  4. Schema root with omitted bound (MaxElements == 0): assume the worst-case number of
//     elements/characters that can physically fit inside a 1.5 MiB etcd object (MaxObjectSizeBytes).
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

// stepDeclType advances one path segment down a DeclType tree:
//   - DynType stays DynType for any child access (e.g. untypedObj.a.b).
//   - "@items" / "@values" step into a list's element type or a map's value type (synthetic
//     segments inserted by cel-go for indexing and comprehensions, or by extractExprPath).
//   - "@keys" / "@indices" step into a map's key type.
//   - Any other segment looks up a named struct/object field first, and falls back to ElemType
//     when stepping into a map with a literal string key (e.g. metadata.annotations["foo"]).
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

// EstimateCallCost prices the OpenChoreo oc_* functions and add_string fallback.
// Standard cel-go/ext functions (distinct, flatten, split, join, sort, sets.*, etc.)
// are priced by cel-go's built-in extension estimators via env.EstimateCost.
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
		return estimateStringConcat(overloadID, args)

	case operators.OptSelect:
		return e.estimateOptionalSelect(args)

	case fnOrValue:
		return estimateOrValue(target, args)
	}

	return nil
}

// estimateOptionalSelect prices optional field access `a.?b` (operator `_?._`).
// Without this hook, cel-go treats `_?._` as a generic call with ResultSize = nil, so
// `parameters.?items.orValue([]).map(...)` would lose `parameters.items`'s schema bound.
// We reconstruct the full path (basePath + fieldName), look up its real size via EstimateSize,
// and attach that as ResultSize so downstream .orValue() and .map() see the true bound.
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
	return &checker.CallEstimate{
		CostEstimate: checker.FixedCostEstimate(1),
		ResultSize:   sz,
	}
}

// estimateOrValue prices `opt.orValue(fallback)`.
// The result can be as large as whichever branch is bigger: max(opt, fallback).
// If the optional target itself has unknown size (nil), we intentionally leave ResultSize nil
// so `orValue([])` can never shrink an unbounded optional collection down to 0.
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

// estimateMerge prices `oc_merge(a, b)` (variadic calls expand into nested binary calls).
// At runtime, oc_merge copies every key from both maps, costing 1 + len(a) + len(b).
// If either operand has unknown size (nil), we explicitly charge math.MaxUint64 (and leave
// ResultSize nil) so cel-go fails closed instead of falling back to its O(1) custom-call default.
func estimateMerge(args []checker.AstNode) *checker.CallEstimate {
	if len(args) < 2 || args[0].ComputedSize() == nil || args[1].ComputedSize() == nil {
		return &checker.CallEstimate{
			CostEstimate: checker.CostEstimate{Min: 1, Max: math.MaxUint64},
		}
	}
	sum := satAdd(args[0].ComputedSize().Max, args[1].ComputedSize().Max)
	return callEstimate(satAdd(1, sum), 0, sum)
}

// estimateStringConcat prices string concatenation `a + b` (overload `add_string`).
// Unknown operands fall back to DefaultMaxLength (1.5 MiB - 2). The result size
// `resSize = satAdd(a, b)` is not clamped back to 1.5 MiB so exponential doubling chains
// (s1 = s + s, s2 = s1 + s1, ...) keep growing and breach the expression cost limit.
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

// estimateJoinCall prices list.join(sep): joins list elements with sep, charging
// 1 + traversalCost(resSize) and propagating resSize so downstream oc_hash(tags.join(","))
// sees the worst-case joined string length.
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
	return callEstimate(satAdd(1, traversalCost(bytes)), 0, bytes)
}

// ocHashEstimate prices oc_hash: hashes every byte of its input; the result is a fixed 8 bytes.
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
	if expr := arg.Expr(); expr != nil && expr.Kind() == celast.CallKind {
		return e.stringArgCallBytes(arg, expr.AsCall())
	}
	if sz := arg.ComputedSize(); sz != nil {
		return sz.Max
	}
	return e.exprStringBytes(arg.Expr(), nil, 0)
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

func (e *declTypeCostEstimator) estimatePathStringBytes(path []string) (uint64, bool) {
	if len(path) == 0 || !e.isKnownRoot(path[0]) {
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
// oc_generate_name / oc_dns_label / join:
//   - List literal (e.g. `[metadata.name, parameters.suffix]`, including variadic macro expansion):
//     sums each element's exact string bound via exprStringBytes.
//   - Non-literal list: resolves the list's max element count from ComputedSize() or EstimateSize()
//     (failing closed to math.MaxUint64 if unbounded) and multiplies by listElemStringBytes.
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
	if expr.Kind() == celast.CallKind && isSplitMemberCall(expr.AsCall()) {
		return e.exprStringBytes(expr.AsCall().Target(), nil, depth+1)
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

// extractExprPath recovers a DeclType root path from a raw celast.Expr by walking backwards
// from the outermost AST node to the root identifier and reversing the collected segments.
//
// It exists for two situations where cel-go's checker.AstNode.Path() is missing or incomplete:
//   - Raw AST elements inside list literals (exprStringBytes) have no AstNode wrapper at all.
//   - Call wrappers break cel-go's built-in path tracking: for example, `dyn(parameters).hosts`
//     arrives from cel-go with a truncated path `["hosts"]`, and chained optional selects like
//     `parameters.?nested.?items` arrive with an empty path.
//
// Supported AST shapes (anything else returns nil so the caller fails closed):
//   - Ident (`parameters`)                 -> ["parameters"]
//   - Select (`a.b`)                       -> appends "b", continues into `a`
//   - `dyn(x)` (non-member call)           -> transparent unwrap, continues into `x`
//   - Optional select (`a.?b`)             -> appends literal "b", continues into `a`
//   - Index / optional index (`a[k]`, `a[?k]`):
//     string literal key -> appends that key (works for both object fields and map lookups);
//     integer or dynamic index -> appends "@items" (steps into ElemType in stepDeclType).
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

// EnvOptions returns the cel.EnvOption installing static cost overrides (list_distinct,
// list_join, list_join_string) that must be applied after ext.Lists and ext.Strings on the cel.Env.
func EnvOptions() cel.EnvOption {
	return cel.CostEstimatorOptions(
		distinctCostOption(),
		joinCostOption("list_join"),
		joinCostOption("list_join_string"),
	)
}

// joinCostOption overrides ext.Strings's list_join / list_join_string estimators, which assume
// every list element has length 1, so joins route through declTypeCostEstimator.estimateJoinCall
// and propagate real element byte bounds to downstream calls such as oc_hash.
func joinCostOption(overloadID string) checker.CostOption {
	return checker.OverloadCostEstimate(overloadID, func(estimator checker.CostEstimator, target *checker.AstNode, args []checker.AstNode) *checker.CallEstimate {
		return estimator.EstimateCallCost("join", overloadID, target, args)
	})
}

// distinctCostOption overrides ext.Lists's list_distinct estimator so bounded intermediate lists
// (e.g. [a, b].filter(...).map(...).distinct()) use their propagated ComputedSize instead of
// saturating to MaxUint64; unknown-size lists return nil to fail closed.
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
		cost := satAdd(11, satMul(satMul(n, n), 2))
		return &checker.CallEstimate{
			CostEstimate: checker.FixedCostEstimate(cost),
			ResultSize:   &checker.SizeEstimate{Min: 0, Max: n},
		}
	})
}
