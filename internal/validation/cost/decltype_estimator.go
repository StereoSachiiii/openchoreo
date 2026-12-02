// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package cost

import (
	"fmt"

	"github.com/google/cel-go/checker"
	"github.com/google/cel-go/common/types"
	apiservercel "k8s.io/apiserver/pkg/cel"

	"github.com/openchoreo/openchoreo/internal/limits"
)

// declTypeCostEstimator answers the two questions cel-go's static cost checker asks:
//
//   - EstimateSize:     how big can this collection or string be? (in this file)
//   - EstimateCallCost: how much does this function call cost? (in call_cost.go)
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
	// MaxObjectSizeBytes is the assumed ceiling on any one stored object: 1.5 MiB, etcd's default
	// request limit. Nothing a user submits can be larger, so it caps every collection and
	// string, whatever the schema says. It is deliberately tighter than the apiserver's 3 MiB
	// request limit, which the Kubernetes CEL library applies to unbounded fields.
	MaxObjectSizeBytes int64 = 3 * 1024 * 1024 / 2

	// DefaultMaxLength bounds a string: the object ceiling minus its enclosing "".
	DefaultMaxLength uint64 = uint64(MaxObjectSizeBytes - 2)

	// DefaultMaxProperties bounds a map/object: the object ceiling divided by the
	// smallest possible JSON entry (`"":"",` = 5 bytes).
	DefaultMaxProperties uint64 = uint64((MaxObjectSizeBytes - 2) / 5)

	// assumedStringLength is the size given to a platform string that has no declared maxLength
	// (a Kubernetes DNS-subdomain name, 253 chars).
	assumedStringLength uint64 = uint64(limits.MaxKubernetesNameLength)

	dnsLabelMaxLength uint64 = uint64(limits.MaxDNSLabelLength)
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

	schemaRoot := e.isSchemaRoot(root)
	size := estimateDeclTypeNodeSize(schemaRoot, targetNode, element.Type())
	if e.recorder != nil && size != nil && (root == rootParameters || root == rootEnvironmentConfigs) {
		recordMissingBounds(e.recorder, root, path, targetNode, size.Max)
	}
	return size
}

const intermediateListFallbackMaxItems = uint64(limits.DefaultSchemaMaxItems)

// estimateUnpathedNodeSize bounds intermediate AST expressions that have no variable path
// (for example, the output of a .filter() comprehension before .map() or .distinct()).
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

	switch element.Type().Kind() {
	case types.ListKind, types.MapKind:
		return sizeUpTo(intermediateListFallbackMaxItems)
	}
	return nil
}

// estimateResourceNodeSize bounds `resource.*` references in post-render validations,
// which inspect rendered Kubernetes objects rather than input schemas.
func estimateResourceNodeSize(t *types.Type) *checker.SizeEstimate {
	if size := stringSizeOrNil(t); size != nil {
		return size
	}
	return sizeUpTo(maxItemsInObject(minCELItemSize(t)))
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

	ceiling, hasCeiling := physicalMax(node)
	if node.MaxElements > 0 {
		return resolveExplicitBound(uint64(node.MaxElements), ceiling, hasCeiling)
	}

	if !isSchemaRoot {
		return estimatePlatformNodeSize(node)
	}

	if isDynDeclType(node) {
		if size := stringSizeOrNil(elemType); size != nil {
			return size
		}
	}

	if hasCeiling {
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
	case "@items", "@values":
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
// MaxObjectSizeBytes (1.5 MiB). Types that are not collections or strings have no such ceiling.
func physicalMax(node *apiservercel.DeclType) (uint64, bool) {
	celType := node.CelType()
	if celType == nil {
		return 0, false
	}
	switch celType.Kind() {
	case types.ListKind:
		return maxItemsInObject(minCELItemSize(celType)), true
	case types.MapKind:
		return DefaultMaxProperties, true
	case types.StringKind:
		return DefaultMaxLength, true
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

// maxItemsInObject is how many elements of at least itemSize bytes fit in one 1.5 MiB object.
// Each element also costs one byte for its separating comma.
func maxItemsInObject(itemSize int64) uint64 {
	if itemSize <= 0 {
		itemSize = 1
	}
	items := (MaxObjectSizeBytes - 2) / (itemSize + 1) // the 2 is the enclosing []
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
		case "@items":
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
