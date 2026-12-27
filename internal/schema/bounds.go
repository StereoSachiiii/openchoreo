// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package schema

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/openriti-platform/openriti/internal/limits"
)

func satAddInt64(a, b int64) int64 {
	if b > 0 && a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

func formatInt64(n int64) string {
	if n < 0 {
		return "-" + formatInt64(-n)
	}
	s := strconv.FormatInt(n, 10)
	if len(s) <= 3 {
		return s
	}
	var b strings.Builder
	rem := len(s) % 3
	if rem > 0 {
		b.WriteString(s[:rem])
	}
	for i := rem; i < len(s); i += 3 {
		if b.Len() > 0 {
			b.WriteByte(',')
		}
		b.WriteString(s[i : i+3])
	}
	return b.String()
}

const (
	typeArray  = "array"
	typeObject = "object"
	typeString = "string"
)

// AppliedDefaultBound records a default bound injected into an OpenAPI v3 schema.
type AppliedDefaultBound struct {
	Path    string // Schema path where the bound was applied, e.g. "properties.tags"
	Keyword string // "maxItems", "maxProperties", or "maxLength"
	Value   int64  // Injected integer limit
}

// WarningMessage returns a formatted warning string for the admission review response.
func (b AppliedDefaultBound) WarningMessage(sectionPath string) string {
	var loc string
	if b.Path != "" {
		loc = fmt.Sprintf("%s.openAPIV3Schema.%s", sectionPath, b.Path)
	} else {
		loc = fmt.Sprintf("%s.openAPIV3Schema", sectionPath)
	}
	return fmt.Sprintf("%s (%s=%s)", loc, b.Keyword, formatInt64(b.Value))
}

// InjectDefaultBounds walks a raw OpenAPI v3 schema map (after $ref resolution) in place,
// injecting default maxItems, maxProperties, and maxLength wherever omitted by the author.
// It returns the list of applied defaults (used for admission warnings).
//
// Rules enforced:
//  1. Default bounds are injected at the owning node level.
//  2. If any member of an allOf already declares the bound, the owning node
//     is treated as bounded and no default bound is injected, preventing sibling narrowing.
//  3. Sub-branches of allOf are NOT injected with top-level default bounds (to avoid sibling narrowing);
//     oneOf/anyOf branches ARE bounded individually because union semantics require every branch to be bounded.
//  4. Hybrid objects (properties + additionalProperties) receive maxProperties = cfg.MaxProperties + len(properties).
//  5. Untyped {} nodes receive maxItems, maxProperties, and maxLength defaults.
func InjectDefaultBounds(s map[string]any, cfg limits.SchemaDefaults) []AppliedDefaultBound {
	if s == nil || !cfg.Enabled {
		return nil
	}
	var applied []AppliedDefaultBound
	injectBoundsRecursive(s, "", cfg, &applied)
	return applied
}

func injectBoundsRecursive(
	s map[string]any,
	path string,
	cfg limits.SchemaDefaults,
	applied *[]AppliedDefaultBound,
) {
	if s == nil {
		return
	}

	injectNodeBounds(s, path, cfg, applied)
	injectChildrenBounds(s, path, cfg, applied)
}

type nodeMeta struct {
	nodeType        string
	hasItems        bool
	numProps        int
	hasAddProps     bool
	hasPatternProps bool
	preserveUnknown bool
	intOrStr        bool
	numEnum         int
	fixedFormat     bool
	hasComposition  bool
	isUntyped       bool
	allOfArray      bool
	allOfMap        bool
	allOfString     bool
}

func isFixedLengthFormat(s map[string]any) bool {
	f, _ := s["format"].(string)
	return f == "date" || f == "date-time" || f == "duration"
}

func extractNodeMeta(s map[string]any) nodeMeta {
	t, _ := s["type"].(string)
	_, hasItems := s["items"]
	props, _ := s["properties"].(map[string]any)
	patternProps, _ := s["patternProperties"].(map[string]any)
	addPropsVal, hasAddPropsKey := s["additionalProperties"]
	hasAddProps := hasAddPropsKey && addPropsVal != false
	preserveUnknown, _ := s["x-kubernetes-preserve-unknown-fields"].(bool)
	intOrStr, _ := s["x-kubernetes-int-or-string"].(bool)
	enumSlice, _ := s["enum"].([]any)
	_, hasOneOf := s["oneOf"]
	_, hasAnyOf := s["anyOf"]
	_, hasAllOf := s["allOf"]
	hasComp := hasOneOf || hasAnyOf || hasAllOf
	// In JSON Schema, omitting "type" permits any JSON kind even when array/object-only
	// keywords (items, properties, additionalProperties, patternProperties) are present.
	isUntyped := t == "" && !intOrStr && !hasComp && len(enumSlice) == 0

	m := nodeMeta{
		nodeType:        t,
		hasItems:        hasItems,
		numProps:        len(props),
		hasAddProps:     hasAddProps,
		hasPatternProps: len(patternProps) > 0,
		preserveUnknown: preserveUnknown,
		intOrStr:        intOrStr,
		numEnum:         len(enumSlice),
		fixedFormat:     isFixedLengthFormat(s),
		hasComposition:  hasComp,
		isUntyped:       isUntyped,
	}
	if hasAllOf {
		populateAllOfMeta(s, &m)
	}
	return m
}

func populateAllOfMeta(s map[string]any, m *nodeMeta) {
	branches, _ := s["allOf"].([]any)
	for _, b := range branches {
		if bm, ok := b.(map[string]any); ok {
			mergeAllOfBranchMeta(bm, m)
			if _, hasNestedAllOf := bm["allOf"]; hasNestedAllOf {
				populateAllOfMeta(bm, m)
			}
		}
	}
}

func mergeAllOfBranchMeta(bm map[string]any, m *nodeMeta) {
	bt, _ := bm["type"].(string)
	_, bItems := bm["items"]
	bProps, _ := bm["properties"].(map[string]any)
	bPatternProps, _ := bm["patternProperties"].(map[string]any)
	bAddProps, bHasAddKey := bm["additionalProperties"]
	bOpenAdd := bHasAddKey && bAddProps != false
	bClosedAdd := bHasAddKey && bAddProps == false
	bPreserveUnknown, _ := bm["x-kubernetes-preserve-unknown-fields"].(bool)
	bEnum, _ := bm["enum"].([]any)

	if bt == typeArray || bItems {
		m.allOfArray = true
	}
	if bOpenAdd || bPreserveUnknown || len(bPatternProps) > 0 || (bt == typeObject && len(bProps) == 0 && !bClosedAdd) {
		m.allOfMap = true
	}
	if bt == typeString && len(bEnum) == 0 && !isFixedLengthFormat(bm) {
		m.allOfString = true
	}
}

func readInt64Bound(s map[string]any, key string) (int64, bool) {
	switch v := s[key].(type) {
	case float64:
		return int64(v), true
	case int64:
		return v, true
	case int:
		return int64(v), true
	default:
		return 0, false
	}
}

func maxMinBound(s map[string]any, key string, floor int64) int64 {
	if v, ok := readInt64Bound(s, key); ok && v > floor {
		floor = v
	}
	branches, _ := s["allOf"].([]any)
	for _, b := range branches {
		if bm, ok := b.(map[string]any); ok {
			floor = maxMinBound(bm, key, floor)
		}
	}
	return floor
}

type inheritedBounds struct {
	hasMaxItems      bool
	hasMaxProperties bool
	hasMaxLength     bool
	hasParentType    bool
}

func injectNodeBounds(
	s map[string]any,
	path string,
	cfg limits.SchemaDefaults,
	applied *[]AppliedDefaultBound,
) {
	injectNodeBoundsWithInherited(s, path, cfg, inheritedBounds{}, applied)
}

func injectNodeBoundsWithInherited(
	s map[string]any,
	path string,
	cfg limits.SchemaDefaults,
	inherited inheritedBounds,
	applied *[]AppliedDefaultBound,
) {
	meta := extractNodeMeta(s)
	// A predicate-only union branch (e.g. {minLength: 5}, {required: ["a"]}) under a typed
	// parent refines the parent's type and is not an untyped {} schema.
	if inherited.hasParentType {
		meta.isUntyped = false
	}
	if !inherited.hasMaxItems {
		injectArrayBounds(s, path, meta, cfg, applied)
	}
	if !inherited.hasMaxProperties {
		injectMapBounds(s, path, meta, cfg, applied)
	}
	if !inherited.hasMaxLength {
		injectStringBounds(s, path, meta, cfg, applied)
	}
}

func injectArrayBounds(
	s map[string]any,
	path string,
	meta nodeMeta,
	cfg limits.SchemaDefaults,
	applied *[]AppliedDefaultBound,
) {
	if (meta.nodeType == typeArray || meta.hasItems || meta.isUntyped || meta.allOfArray) && s["maxItems"] == nil && cfg.MaxItems > 0 {
		if !hasAllOfBound(s, "maxItems") && !hasUnionExplicitBound(s, "maxItems") {
			v := cfg.MaxItems
			// Only clamp tuple-style items ([]any) to len(items) when additionalItems is explicitly false;
			// variadic tuples (omitted or schema additionalItems) keep cfg.MaxItems.
			if itemsSlice, ok := s["items"].([]any); ok && len(itemsSlice) > 0 {
				if addItems, isBool := s["additionalItems"].(bool); isBool && !addItems {
					v = int64(len(itemsSlice))
				}
			}
			v = maxMinBound(s, "minItems", v)
			s["maxItems"] = v
			*applied = append(*applied, AppliedDefaultBound{Path: path, Keyword: "maxItems", Value: v})
		}
	}
}

func injectMapBounds(
	s map[string]any,
	path string,
	meta nodeMeta,
	cfg limits.SchemaDefaults,
	applied *[]AppliedDefaultBound,
) {
	// Closed objects (additionalProperties: false) only allow fixed keys, so no maxProperties bound is needed.
	if addProps, ok := s["additionalProperties"].(bool); ok && !addProps {
		return
	}
	// Open maps, preserve-unknown-fields objects, patternProperties objects, and freeform objects
	// (including those refined by composition predicates like required/allOf/anyOf/oneOf) need maxProperties.
	isMapOrFreeform := meta.hasAddProps || meta.allOfMap || meta.preserveUnknown || meta.hasPatternProps ||
		(meta.nodeType == typeObject && meta.numProps == 0 && !hasCompositionDeclaringProperties(s))
	if (isMapOrFreeform || meta.isUntyped) && s["maxProperties"] == nil && cfg.MaxProperties > 0 {
		if !hasAllOfBound(s, "maxProperties") && !hasUnionExplicitBound(s, "maxProperties") {
			v := maxMinBound(s, "minProperties", satAddInt64(cfg.MaxProperties, int64(meta.numProps)))
			s["maxProperties"] = v
			*applied = append(*applied, AppliedDefaultBound{Path: path, Keyword: "maxProperties", Value: v})
		}
	}
}

func injectStringBounds(
	s map[string]any,
	path string,
	meta nodeMeta,
	cfg limits.SchemaDefaults,
	applied *[]AppliedDefaultBound,
) {
	if (meta.nodeType == typeString || meta.intOrStr || meta.isUntyped || meta.allOfString) &&
		s["maxLength"] == nil && meta.numEnum == 0 && !meta.fixedFormat && cfg.MaxLength > 0 {
		if !hasAllOfBound(s, "maxLength") && !hasAllOfEnumOrFixedFormat(s) && !hasUnionExplicitBound(s, "maxLength") {
			v := maxMinBound(s, "minLength", cfg.MaxLength)
			s["maxLength"] = v
			*applied = append(*applied, AppliedDefaultBound{Path: path, Keyword: "maxLength", Value: v})
		}
	}
}

func injectChildrenBounds(
	s map[string]any,
	path string,
	cfg limits.SchemaDefaults,
	applied *[]AppliedDefaultBound,
) {
	injectChildrenBoundsWithInherited(s, path, cfg, inheritedBounds{}, applied)
}

func injectChildrenBoundsWithInherited(
	s map[string]any,
	path string,
	cfg limits.SchemaDefaults,
	inherited inheritedBounds,
	applied *[]AppliedDefaultBound,
) {
	injectPropertyBounds(s, path, cfg, applied)
	injectPatternPropertyBounds(s, path, cfg, applied)
	injectItemBounds(s, path, cfg, applied)
	if addPropsMap, ok := s["additionalProperties"].(map[string]any); ok {
		injectBoundsRecursive(addPropsMap, joinSchemaPath(path, "additionalProperties"), cfg, applied)
	}
	injectCompositionBoundsWithInherited(s, path, cfg, inherited, applied)
}

func injectPatternPropertyBounds(
	s map[string]any,
	path string,
	cfg limits.SchemaDefaults,
	applied *[]AppliedDefaultBound,
) {
	pprops, _ := s["patternProperties"].(map[string]any)
	if len(pprops) == 0 {
		return
	}
	keys := make([]string, 0, len(pprops))
	for k := range pprops {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if propMap, ok := pprops[k].(map[string]any); ok {
			injectBoundsRecursive(propMap, joinSchemaPath(path, "patternProperties."+k), cfg, applied)
		}
	}
}

// injectPropertyBounds recurses into object properties in sorted key order so
// admission warnings are emitted deterministically.
func injectPropertyBounds(
	s map[string]any,
	path string,
	cfg limits.SchemaDefaults,
	applied *[]AppliedDefaultBound,
) {
	props, _ := s["properties"].(map[string]any)
	if len(props) == 0 {
		return
	}
	keys := make([]string, 0, len(props))
	for k := range props {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if propMap, ok := props[k].(map[string]any); ok {
			injectBoundsRecursive(propMap, joinSchemaPath(path, "properties."+k), cfg, applied)
		}
	}
}

// injectItemBounds recurses into single-schema items or tuple array items.
func injectItemBounds(
	s map[string]any,
	path string,
	cfg limits.SchemaDefaults,
	applied *[]AppliedDefaultBound,
) {
	switch items := s["items"].(type) {
	case map[string]any:
		injectBoundsRecursive(items, joinSchemaPath(path, "items"), cfg, applied)
	case []any:
		for i, item := range items {
			if itemMap, ok := item.(map[string]any); ok {
				injectBoundsRecursive(itemMap, joinSchemaPath(path, fmt.Sprintf("items[%d]", i)), cfg, applied)
			}
		}
	}
}

// injectCompositionBoundsWithInherited recurses into oneOf/anyOf (union: bound each branch
// without narrowing bounds already declared on the owning or enclosing node) and allOf
// (intersection: bound inner children only to avoid sibling narrowing). Canonical
// x-kubernetes-int-or-string anyOf branches are left untouched so Kubernetes structural schema
// validation stays valid.
func injectCompositionBoundsWithInherited(
	s map[string]any,
	path string,
	cfg limits.SchemaDefaults,
	parentInherited inheritedBounds,
	applied *[]AppliedDefaultBound,
) {
	parentType, _ := s["type"].(string)
	inherited := inheritedBounds{
		hasMaxItems:      parentInherited.hasMaxItems || s["maxItems"] != nil || hasAllOfBound(s, "maxItems"),
		hasMaxProperties: parentInherited.hasMaxProperties || s["maxProperties"] != nil || hasAllOfBound(s, "maxProperties"),
		hasMaxLength:     parentInherited.hasMaxLength || s["maxLength"] != nil || hasAllOfBound(s, "maxLength"),
		hasParentType:    parentInherited.hasParentType || parentType != "",
	}
	if intOrStr, _ := s["x-kubernetes-int-or-string"].(bool); !intOrStr {
		for _, compKey := range []string{"oneOf", "anyOf"} {
			branches, _ := s[compKey].([]any)
			for i, b := range branches {
				if branchMap, ok := b.(map[string]any); ok {
					branchPath := joinSchemaPath(path, fmt.Sprintf("%s[%d]", compKey, i))
					injectNodeBoundsWithInherited(branchMap, branchPath, cfg, inherited, applied)
					injectChildrenBoundsWithInherited(branchMap, branchPath, cfg, inherited, applied)
				}
			}
		}
	}
	allOfBranches, _ := s["allOf"].([]any)
	for i, b := range allOfBranches {
		if branchMap, ok := b.(map[string]any); ok {
			injectChildrenBoundsWithInherited(branchMap, joinSchemaPath(path, fmt.Sprintf("allOf[%d]", i)), cfg, inherited, applied)
		}
	}
}

// hasAllOfBound checks whether any member of an allOf declares keyword.
// allOf enforces intersection (AND) semantics, so an explicit bound on any branch protects the owning node.
// oneOf/anyOf enforce union (OR) semantics, so unbounded branches must still be bounded individually.
func hasAllOfBound(s map[string]any, keyword string) bool {
	if branches, ok := s["allOf"].([]any); ok {
		for _, b := range branches {
			if bm, ok := b.(map[string]any); ok {
				if bm[keyword] != nil {
					return true
				}
				if hasAllOfBound(bm, keyword) {
					return true
				}
			}
		}
	}
	return false
}

func hasAllOfEnumOrFixedFormat(s map[string]any) bool {
	if branches, ok := s["allOf"].([]any); ok {
		for _, b := range branches {
			if bm, ok := b.(map[string]any); ok {
				if enumSlice, _ := bm["enum"].([]any); len(enumSlice) > 0 || isFixedLengthFormat(bm) {
					return true
				}
				if hasAllOfEnumOrFixedFormat(bm) {
					return true
				}
			}
		}
	}
	return false
}

func hasUnionExplicitBound(s map[string]any, keyword string) bool {
	for _, compKey := range []string{"oneOf", "anyOf"} {
		if branches, ok := s[compKey].([]any); ok {
			for _, b := range branches {
				if bm, ok := b.(map[string]any); ok {
					if bm[keyword] != nil || hasAllOfBound(bm, keyword) {
						return true
					}
				}
			}
		}
	}
	return false
}

func hasCompositionDeclaringProperties(s map[string]any) bool {
	for _, compKey := range []string{"oneOf", "anyOf", "allOf"} {
		if branches, ok := s[compKey].([]any); ok {
			for _, b := range branches {
				if bm, ok := b.(map[string]any); ok {
					if props, _ := bm["properties"].(map[string]any); len(props) > 0 {
						return true
					}
				}
			}
		}
	}
	return false
}

func joinSchemaPath(prefix, segment string) string {
	if prefix == "" {
		return segment
	}
	return prefix + "." + segment
}
