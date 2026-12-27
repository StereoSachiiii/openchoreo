// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package schemautil

import (
	apiextschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel/model"
	apiservercel "k8s.io/apiserver/pkg/cel"

	"github.com/openriti-platform/openriti/internal/limits"
)

const (
	schemaTypeArray  = "array"
	schemaTypeObject = "object"
	schemaTypeString = "string"
)

// SchemaToDeclType converts a structural schema to an apiservercel.DeclType,
// applying OpenAPI composition bounds synthesis (oneOf/anyOf/allOf),
// object maxProperties map normalization, and structural bounds propagation.
// If schema is nil or unconvertible, it returns an empty ObjectType with typeName.
func SchemaToDeclType(schema *apiextschema.Structural, typeName string) *apiservercel.DeclType {
	if schema != nil {
		normalized := NormalizeForCEL(schema)
		if dt := model.SchemaDeclType(normalized, false); dt != nil {
			dt = cloneDynForComposition(normalized, dt)
			dt = dt.MaybeAssignTypeName(typeName)
			PropagateStructuralBounds(normalized, dt)
			return dt
		}
	}
	return apiservercel.NewObjectType(typeName, map[string]*apiservercel.DeclField{})
}

func isSharedSingletonDeclType(dt *apiservercel.DeclType) bool {
	return dt == apiservercel.AnyType ||
		dt == apiservercel.BoolType ||
		dt == apiservercel.BytesType ||
		dt == apiservercel.DateType ||
		dt == apiservercel.DoubleType ||
		dt == apiservercel.DurationType ||
		dt == apiservercel.DynType ||
		dt == apiservercel.IntType ||
		dt == apiservercel.ListType ||
		dt == apiservercel.MapType ||
		dt == apiservercel.NullType ||
		dt == apiservercel.QuantityDeclType ||
		dt == apiservercel.StringType ||
		dt == apiservercel.TimestampType ||
		dt == apiservercel.UintType
}

func encodeSchemaBound(v int64) int64 {
	if v < 0 {
		return 0
	}
	if v == 0 {
		return limits.ExplicitZeroBound
	}
	return v
}

// sanitizeBoundPtr returns nil (unbounded/fail-closed) for nil or negative bounds,
// preserving explicit non-negative bounds (including 0) as a fresh copy.
func sanitizeBoundPtr(p *int64) *int64 {
	if p == nil || *p < 0 {
		return nil
	}
	v := *p
	return &v
}

// PropagateStructuralBounds walks the Structural schema and corresponding DeclType tree,
// copying author-declared bounds (MaxProperties, MaxItems, MaxLength) onto DeclType.MaxElements.
// When a bound is omitted, MaxElements is reset to 0 so declTypeCostEstimator applies its
// 1.5 MiB physical fallback and records MissingBounds instead of inheriting SchemaDeclType's
// internal defaults.
func PropagateStructuralBounds(s *apiextschema.Structural, dt *apiservercel.DeclType) {
	// Never mutate shared package-level singletons.
	if s == nil || dt == nil || isSharedSingletonDeclType(dt) {
		return
	}
	applyNodeStructuralBounds(s, dt)
	propagateChildStructuralBounds(s, dt)
}

func hasOpenAdditionalProperties(ap *apiextschema.StructuralOrBool) bool {
	return ap != nil && (ap.Bool || ap.Structural != nil)
}

func applyNodeStructuralBounds(s *apiextschema.Structural, dt *apiservercel.DeclType) {
	vv := s.ValueValidation

	// List / Array bounds
	if dt.IsList() || s.Type == schemaTypeArray || s.Items != nil {
		if vv != nil && vv.MaxItems != nil {
			dt.MaxElements = encodeSchemaBound(*vv.MaxItems)
		} else {
			dt.MaxElements = 0
		}
	}

	// Map / Freeform Object / preserve-unknown-fields Object bounds.
	// Do NOT cap KeyType to 253 bytes here: OpenAPI v3 maxProperties caps entry count,
	// not JSON key length, so schema map keys can be up to 1.5 MiB.
	if dt.IsMap() || (s.Type == schemaTypeObject && (hasOpenAdditionalProperties(s.AdditionalProperties) || len(s.Properties) == 0 || s.Extensions.XPreserveUnknownFields)) {
		if vv != nil && vv.MaxProperties != nil {
			dt.MaxElements = encodeSchemaBound(*vv.MaxProperties)
		} else {
			dt.MaxElements = 0
		}
	}

	// String / format: byte / x-kubernetes-int-or-string bounds.
	// Preserve SchemaDeclType's tight bounds on enums and fixed-length formats (date, date-time, duration).
	if s.Type == schemaTypeString || (s.Extensions.XIntOrString && !hasCompositionValidation(vv)) {
		if vv != nil && vv.MaxLength != nil {
			dt.MaxElements = encodeSchemaBound(*vv.MaxLength)
		} else if vv == nil || (len(vv.Enum) == 0 && vv.Format != "date" && vv.Format != "date-time" && vv.Format != "duration") {
			dt.MaxElements = 0
		}
	}

	// Composition (oneOf / anyOf / allOf) nodes
	if hasCompositionValidation(vv) {
		applyCompositionNodeBounds(s, dt)
	}
}

func applyCompositionNodeBounds(s *apiextschema.Structural, dt *apiservercel.DeclType) {
	vv := s.ValueValidation
	if vv == nil {
		return
	}
	res := evalStructuralComposition(s)
	var bound *int64
	switch s.Type {
	case schemaTypeString:
		if res.maxLength != nil {
			bound = res.maxLength
		} else if len(vv.Enum) > 0 || vv.Format == "date" || vv.Format == "date-time" || vv.Format == "duration" {
			return
		}
	case schemaTypeArray:
		bound = res.maxItems
	case schemaTypeObject:
		bound = res.maxProperties
	default:
		// Untyped / dyn composition node: only set a finite bound when EVERY permitted
		// variable-length JSON kind (string, array, object) has a finite bound.
		if res.allPermittedKindsBounded() {
			if res.kinds.str && res.maxLength != nil {
				bound = maxNonNilInt64Ptr(bound, res.maxLength)
			}
			if res.kinds.arr && res.maxItems != nil {
				bound = maxNonNilInt64Ptr(bound, res.maxItems)
			}
			if res.kinds.obj && res.maxProperties != nil {
				bound = maxNonNilInt64Ptr(bound, res.maxProperties)
			}
		}
	}
	if bound == nil {
		dt.MaxElements = 0
	} else {
		dt.MaxElements = encodeSchemaBound(*bound)
	}
}

func propagateChildStructuralBounds(s *apiextschema.Structural, dt *apiservercel.DeclType) {
	if len(s.Properties) > 0 && len(dt.Fields) > 0 {
		for propName, propSchema := range s.Properties {
			key := propName
			if escaped, ok := apiservercel.Escape(propName); ok {
				key = escaped
			}
			f, ok := dt.Fields[key]
			if !ok {
				f, ok = dt.Fields[propName]
			}
			if !ok || f == nil || f.Type == nil {
				continue
			}
			f.Type = cloneDynForComposition(&propSchema, f.Type)
			PropagateStructuralBounds(&propSchema, f.Type)
		}
	}

	if s.AdditionalProperties != nil && s.AdditionalProperties.Structural != nil && dt.ElemType != nil {
		dt.ElemType = cloneDynForComposition(s.AdditionalProperties.Structural, dt.ElemType)
		PropagateStructuralBounds(s.AdditionalProperties.Structural, dt.ElemType)
	}

	if s.Items != nil && dt.ElemType != nil {
		dt.ElemType = cloneDynForComposition(s.Items, dt.ElemType)
		PropagateStructuralBounds(s.Items, dt.ElemType)
	}
}

// cloneDynForComposition returns a fresh copy of apiservercel.DynType when a composition
// schema (oneOf/anyOf/allOf) needs its own MaxElements without mutating the package singleton.
func cloneDynForComposition(s *apiextschema.Structural, dt *apiservercel.DeclType) *apiservercel.DeclType {
	if dt == apiservercel.DynType && s != nil && hasCompositionValidation(s.ValueValidation) {
		cp := *apiservercel.DynType
		return &cp
	}
	return dt
}

// NormalizeForCEL returns a shallow-cloned structural schema normalized so every OpenAPI v3
// construct (implicit arrays, arrays without items, additionalProperties: true, freeform objects,
// untyped {} schemas, and oneOf/anyOf/allOf at root or with nested properties/items/additionalProperties)
// converts cleanly to a bounded CEL DeclType.
func NormalizeForCEL(s *apiextschema.Structural) *apiextschema.Structural {
	if s == nil {
		return nil
	}
	out := *s
	if out.ValueValidation != nil {
		vvCopy := *out.ValueValidation
		out.ValueValidation = &vvCopy
	}

	// Implicit array or object/map (items/properties/additionalProperties/preserve-unknown-fields/embedded-resource without type)
	if out.Type == "" && out.Items != nil {
		out.Type = schemaTypeArray
	} else if out.Type == "" && (hasOpenAdditionalProperties(out.AdditionalProperties) || len(out.Properties) > 0 || out.Extensions.XPreserveUnknownFields || out.Extensions.XEmbeddedResource) {
		out.Type = schemaTypeObject
	}

	// OpenAPI composition (oneOf / anyOf / allOf) at any level (root or typed object/array)
	if hasCompositionValidation(out.ValueValidation) {
		synthesizeCompositionBounds(&out)
		if out.Type == "" && !out.Extensions.XIntOrString {
			// Mark as synthetic dyn (distinct from author-declared x-kubernetes-int-or-string)
			// so model.SchemaDeclType emits DynType without narrowing permitted JSON kinds.
			out.Extensions.XIntOrString = true
			out.Extensions.XPreserveUnknownFields = true
		}
	}

	// Untyped {} schema: model.SchemaDeclType returns nil for empty types unless XIntOrString is set,
	// which makes it emit DynType so CEL expressions can still compile against the field.
	if out.Type == "" && !out.Extensions.XIntOrString {
		out.Extensions.XIntOrString = true
		out.Extensions.XPreserveUnknownFields = true
	}

	// Array without items: model.SchemaDeclType returns nil for arrays lacking items;
	// attach synthetic XIntOrString items so it becomes ListType(dyn, maxItems).
	if out.Type == schemaTypeArray && out.Items == nil {
		out.Items = &apiextschema.Structural{
			Extensions: apiextschema.Extensions{
				XIntOrString: true,
			},
		}
	}

	// Boolean additionalProperties: true on a map-only object (no static properties):
	// model.SchemaDeclType ignores Bool-only additionalProperties, so attach a synthetic
	// XIntOrString Structural value to force MapType(string, dyn). When static properties
	// ARE declared alongside additionalProperties: true, leave Structural nil so
	// model.SchemaDeclType preserves the declared ObjectType fields and their bounds.
	if out.AdditionalProperties != nil && out.AdditionalProperties.Bool && out.AdditionalProperties.Structural == nil && len(out.Properties) == 0 {
		out.AdditionalProperties = &apiextschema.StructuralOrBool{
			Bool: true,
			Structural: &apiextschema.Structural{
				Extensions: apiextschema.Extensions{
					XIntOrString: true,
				},
			},
		}
	}

	// Freeform object (type: "object" with no static properties and no additionalProperties)
	hasExplicitMaxProps := out.ValueValidation != nil && out.ValueValidation.MaxProperties != nil
	if out.Type == schemaTypeObject && len(out.Properties) == 0 && out.AdditionalProperties == nil &&
		(hasExplicitMaxProps || out.Extensions.XPreserveUnknownFields || out.Extensions.XEmbeddedResource) {
		out.AdditionalProperties = &apiextschema.StructuralOrBool{
			Structural: &apiextschema.Structural{
				Extensions: apiextschema.Extensions{
					XIntOrString: true,
				},
			},
		}
	}

	if out.Items != nil {
		out.Items = NormalizeForCEL(out.Items)
	}

	if len(out.Properties) > 0 {
		props := make(map[string]apiextschema.Structural, len(out.Properties))
		for k, v := range out.Properties {
			normalized := NormalizeForCEL(&v)
			props[k] = *normalized
		}
		out.Properties = props
	}

	if out.AdditionalProperties != nil && out.AdditionalProperties.Structural != nil {
		ap := *out.AdditionalProperties
		ap.Structural = NormalizeForCEL(ap.Structural)
		out.AdditionalProperties = &ap
	}

	return &out
}

func hasCompositionValidation(v *apiextschema.ValueValidation) bool {
	return v != nil && (len(v.OneOf) > 0 || len(v.AnyOf) > 0 || len(v.AllOf) > 0)
}

const maxCompositionDepth = 16

type permittedKinds struct {
	str bool
	arr bool
	obj bool
}

func allKinds() permittedKinds {
	return permittedKinds{str: true, arr: true, obj: true}
}

func kindsForType(t string) permittedKinds {
	switch t {
	case schemaTypeString:
		return permittedKinds{str: true}
	case schemaTypeArray:
		return permittedKinds{arr: true}
	case schemaTypeObject:
		return permittedKinds{obj: true}
	default:
		// integer, number, boolean, null have no variable-length collection/string dimension.
		return permittedKinds{}
	}
}

func unionKinds(a, b permittedKinds) permittedKinds {
	return permittedKinds{
		str: a.str || b.str,
		arr: a.arr || b.arr,
		obj: a.obj || b.obj,
	}
}

func intersectKinds(a, b permittedKinds) permittedKinds {
	return permittedKinds{
		str: a.str && b.str,
		arr: a.arr && b.arr,
		obj: a.obj && b.obj,
	}
}

type compositionResult struct {
	kinds         permittedKinds
	hasConcrete   bool
	concreteType  string
	maxItems      *int64
	maxLength     *int64
	maxProperties *int64
	mergedProps   map[string]apiextschema.Structural
	mergedItems   *apiextschema.Structural
}

func (r compositionResult) allPermittedKindsBounded() bool {
	if r.kinds.str && r.maxLength == nil {
		return false
	}
	if r.kinds.arr && r.maxItems == nil {
		return false
	}
	if r.kinds.obj && r.maxProperties == nil {
		return false
	}
	return true
}

// synthesizeCompositionBounds computes sound worst-case bounds, inferred concrete type,
// array items, and merged object properties across OpenAPI composition keywords.
// Parent keywords are intersected (ANDed) with oneOf (union), anyOf (union), and allOf (intersection).
func synthesizeCompositionBounds(s *apiextschema.Structural) {
	if s == nil || s.ValueValidation == nil {
		return
	}
	res := evalStructuralComposition(s)

	if s.Type == "" && res.hasConcrete && res.concreteType != "" && !s.Extensions.XIntOrString {
		s.Type = res.concreteType
	}
	v := s.ValueValidation
	v.MaxItems = res.maxItems
	v.MaxLength = res.maxLength
	v.MaxProperties = res.maxProperties

	if s.Items == nil && res.mergedItems != nil && (s.Type == schemaTypeArray || res.concreteType == schemaTypeArray) {
		s.Items = res.mergedItems
	}
	if len(res.mergedProps) > 0 && (s.Type == schemaTypeObject || res.concreteType == schemaTypeObject) {
		s.Properties = res.mergedProps
	}
}

func evalStructuralComposition(s *apiextschema.Structural) compositionResult {
	res := parentBaseResult(s)
	v := s.ValueValidation
	if v == nil {
		return res
	}
	if len(v.OneOf) > 0 {
		res = intersectCompResults(res, evalUnion(v.OneOf, 0))
	}
	if len(v.AnyOf) > 0 {
		res = intersectCompResults(res, evalUnion(v.AnyOf, 0))
	}
	if len(v.AllOf) > 0 {
		res = intersectCompResults(res, evalAllOf(v.AllOf, 0))
	}
	return res
}

func parentBaseResult(s *apiextschema.Structural) compositionResult {
	res := compositionResult{
		kinds: allKinds(),
	}
	if s.Type != "" {
		res.kinds = kindsForType(s.Type)
		res.hasConcrete = true
		res.concreteType = s.Type
	} else if s.Extensions.XIntOrString && !s.Extensions.XPreserveUnknownFields {
		// Author-declared x-kubernetes-int-or-string allows only integer or string (never array or object).
		res.kinds = permittedKinds{str: true}
	}
	if v := s.ValueValidation; v != nil {
		res.maxItems = sanitizeBoundPtr(v.MaxItems)
		res.maxLength = sanitizeBoundPtr(v.MaxLength)
		res.maxProperties = sanitizeBoundPtr(v.MaxProperties)
		if len(v.Enum) > 0 {
			enumKinds, eStr, eArr, eObj := enumKindBounds(v.Enum)
			if s.Type == "" && !s.Extensions.XIntOrString {
				res.kinds = intersectKinds(res.kinds, enumKinds)
			}
			if eStr != nil {
				res.maxLength = minDeclaredBound(res.maxLength, eStr)
			}
			if eArr != nil {
				res.maxItems = minDeclaredBound(res.maxItems, eArr)
			}
			if eObj != nil {
				res.maxProperties = minDeclaredBound(res.maxProperties, eObj)
			}
		}
	}
	if len(s.Properties) > 0 {
		res.mergedProps = make(map[string]apiextschema.Structural, len(s.Properties))
		for k, prop := range s.Properties {
			res.mergedProps[k] = prop
		}
	}
	if s.Items != nil {
		cp := *s.Items
		res.mergedItems = &cp
	}
	return res
}

func evalBranch(b apiextschema.NestedValueValidation, depth int) compositionResult {
	if depth > maxCompositionDepth {
		return compositionResult{kinds: allKinds()}
	}

	res := compositionResult{kinds: allKinds()}
	branchType := b.ForbiddenGenerics.Type
	if branchType != "" {
		res.kinds = kindsForType(branchType)
		res.hasConcrete = true
		res.concreteType = branchType
	} else if b.ForbiddenExtensions.XIntOrString {
		res.kinds = permittedKinds{str: true}
	}

	res.maxItems = sanitizeBoundPtr(b.MaxItems)
	res.maxLength = sanitizeBoundPtr(b.MaxLength)
	res.maxProperties = sanitizeBoundPtr(b.MaxProperties)

	if len(b.Enum) > 0 {
		enumKinds, eStr, eArr, eObj := enumKindBounds(b.Enum)
		res.kinds = intersectKinds(res.kinds, enumKinds)
		if eStr != nil {
			res.maxLength = minDeclaredBound(res.maxLength, eStr)
		}
		if eArr != nil {
			res.maxItems = minDeclaredBound(res.maxItems, eArr)
		}
		if eObj != nil {
			res.maxProperties = minDeclaredBound(res.maxProperties, eObj)
		}
	}

	if len(b.Properties) > 0 {
		res.mergedProps = make(map[string]apiextschema.Structural, len(b.Properties))
		for k, prop := range b.Properties {
			res.mergedProps[k] = nestedToStructural(prop)
		}
	}
	if b.Items != nil {
		itemSt := nestedToStructural(*b.Items)
		res.mergedItems = &itemSt
	}

	if len(b.OneOf) > 0 {
		res = intersectCompResults(res, evalUnion(b.OneOf, depth+1))
	}
	if len(b.AnyOf) > 0 {
		res = intersectCompResults(res, evalUnion(b.AnyOf, depth+1))
	}
	if len(b.AllOf) > 0 {
		res = intersectCompResults(res, evalAllOf(b.AllOf, depth+1))
	}

	return res
}

func evalUnion(branches []apiextschema.NestedValueValidation, depth int) compositionResult {
	if depth > maxCompositionDepth {
		return compositionResult{kinds: allKinds()}
	}
	if len(branches) == 0 {
		return compositionResult{kinds: allKinds()}
	}

	results := make([]compositionResult, len(branches))
	for i, b := range branches {
		results[i] = evalBranch(b, depth+1)
	}

	out := compositionResult{
		hasConcrete:  results[0].hasConcrete,
		concreteType: results[0].concreteType,
	}

	var (
		unboundedStr, unboundedArr, unboundedObj bool
		propCounts                               map[string]int
		allHaveItems                             = true
		sawArrBranch                             bool
	)

	for _, br := range results {
		out.kinds = unionKinds(out.kinds, br.kinds)
		if !br.hasConcrete || br.concreteType != out.concreteType {
			out.hasConcrete = false
			out.concreteType = ""
		}

		if br.kinds.str {
			if br.maxLength == nil {
				unboundedStr = true
			} else if !unboundedStr {
				out.maxLength = maxNonNilInt64Ptr(out.maxLength, br.maxLength)
			}
		}
		if br.kinds.arr {
			sawArrBranch = true
			if br.maxItems == nil {
				unboundedArr = true
			} else if !unboundedArr {
				out.maxItems = maxNonNilInt64Ptr(out.maxItems, br.maxItems)
			}
			if br.mergedItems == nil {
				allHaveItems = false
			} else if out.mergedItems == nil {
				cp := *br.mergedItems
				out.mergedItems = &cp
			} else {
				merged := mergeStructural(*out.mergedItems, *br.mergedItems, mergeUnion)
				out.mergedItems = &merged
			}
		}
		if br.kinds.obj {
			if br.maxProperties == nil {
				unboundedObj = true
			} else if !unboundedObj {
				out.maxProperties = maxNonNilInt64Ptr(out.maxProperties, br.maxProperties)
			}
		}

		if len(br.mergedProps) > 0 {
			if out.mergedProps == nil {
				out.mergedProps = make(map[string]apiextschema.Structural, len(br.mergedProps))
				propCounts = make(map[string]int, len(br.mergedProps))
			}
			for propName, prop := range br.mergedProps {
				propCounts[propName]++
				if existing, exists := out.mergedProps[propName]; exists {
					out.mergedProps[propName] = mergeStructural(existing, prop, mergeUnion)
				} else {
					out.mergedProps[propName] = prop
				}
			}
		}
	}

	if unboundedStr {
		out.maxLength = nil
	}
	if unboundedArr {
		out.maxItems = nil
	}
	if unboundedObj {
		out.maxProperties = nil
	}
	if !sawArrBranch || !allHaveItems {
		out.mergedItems = nil
	}

	// Disjoint properties in oneOf/anyOf: in OpenAPI v3, a branch omitting property `x`
	// still permits an unconstrained `x` unless additionalProperties: false (which
	// NestedValueValidation does not preserve). Keep `x` for CEL field resolution, but
	// clear its bounds so sibling branches cannot be under-bounded.
	if len(branches) > 1 && len(out.mergedProps) > 0 {
		for propName, prop := range out.mergedProps {
			if propCounts[propName] < len(branches) {
				out.mergedProps[propName] = clearBoundsRecursive(prop)
			}
		}
	}

	return out
}

func evalAllOf(branches []apiextschema.NestedValueValidation, depth int) compositionResult {
	if depth > maxCompositionDepth {
		return compositionResult{kinds: allKinds()}
	}
	res := compositionResult{kinds: allKinds()}
	for _, b := range branches {
		res = intersectCompResults(res, evalBranch(b, depth+1))
	}
	return res
}

func intersectCompResults(a, b compositionResult) compositionResult {
	out := compositionResult{
		kinds:         intersectKinds(a.kinds, b.kinds),
		maxItems:      minDeclaredBound(a.maxItems, b.maxItems),
		maxLength:     minDeclaredBound(a.maxLength, b.maxLength),
		maxProperties: minDeclaredBound(a.maxProperties, b.maxProperties),
	}

	switch {
	case a.hasConcrete && b.hasConcrete:
		if a.concreteType == b.concreteType {
			out.hasConcrete = true
			out.concreteType = a.concreteType
		}
	case a.hasConcrete:
		out.hasConcrete = true
		out.concreteType = a.concreteType
	case b.hasConcrete:
		out.hasConcrete = true
		out.concreteType = b.concreteType
	}

	if len(a.mergedProps) > 0 || len(b.mergedProps) > 0 {
		out.mergedProps = mergeStructuralProperties(a.mergedProps, b.mergedProps, mergeIntersect)
	}
	out.mergedItems = mergeStructuralPtr(a.mergedItems, b.mergedItems, mergeIntersect)
	return out
}

func enumKindBounds(enums []apiextschema.JSON) (kinds permittedKinds, maxStr, maxArr, maxObj *int64) {
	for _, e := range enums {
		switch v := e.Object.(type) {
		case string:
			kinds.str = true
			l := int64(len(v))
			maxStr = maxNonNilInt64Ptr(maxStr, &l)
		case []any:
			kinds.arr = true
			l := int64(len(v))
			maxArr = maxNonNilInt64Ptr(maxArr, &l)
		case map[string]any:
			kinds.obj = true
			l := int64(len(v))
			maxObj = maxNonNilInt64Ptr(maxObj, &l)
		}
	}
	return kinds, maxStr, maxArr, maxObj
}

func clearBoundsRecursive(s apiextschema.Structural) apiextschema.Structural {
	out := s
	if out.ValueValidation != nil {
		vv := *out.ValueValidation
		vv.MaxItems = nil
		vv.MaxLength = nil
		vv.MaxProperties = nil
		vv.Enum = nil
		vv.Format = ""
		vv.AllOf = nil
		vv.OneOf = nil
		vv.AnyOf = nil
		vv.Not = nil
		out.ValueValidation = &vv
	}
	if out.Items != nil {
		cleared := clearBoundsRecursive(*out.Items)
		out.Items = &cleared
	}
	if out.AdditionalProperties != nil && out.AdditionalProperties.Structural != nil {
		ap := *out.AdditionalProperties
		cleared := clearBoundsRecursive(*ap.Structural)
		ap.Structural = &cleared
		out.AdditionalProperties = &ap
	}
	if len(out.Properties) > 0 {
		props := make(map[string]apiextschema.Structural, len(out.Properties))
		for k, v := range out.Properties {
			props[k] = clearBoundsRecursive(v)
		}
		out.Properties = props
	}
	return out
}

type mergeMode int

const (
	mergeUnion mergeMode = iota
	mergeIntersect
)

func (m mergeMode) combineBound(a, b *int64) *int64 {
	if m == mergeUnion {
		return maxInt64Ptr(a, b)
	}
	return minDeclaredBound(a, b)
}

func mergeStructural(a, b apiextschema.Structural, mode mergeMode) apiextschema.Structural {
	// Materialize nested composition bounds before combining branches so union
	// never leaks branch-specific allOf/oneOf/anyOf constraints onto an unbounded sibling.
	if mode == mergeUnion {
		if hasCompositionValidation(a.ValueValidation) {
			aCopy := a
			vv := *a.ValueValidation
			aCopy.ValueValidation = &vv
			synthesizeCompositionBounds(&aCopy)
			a = aCopy
		}
		if hasCompositionValidation(b.ValueValidation) {
			bCopy := b
			vv := *b.ValueValidation
			bCopy.ValueValidation = &vv
			synthesizeCompositionBounds(&bCopy)
			b = bCopy
		}

		// Conflicting or untyped branch types under oneOf/anyOf widen to dyn.
		if a.Extensions.XIntOrString || b.Extensions.XIntOrString || a.Type == "" || b.Type == "" || a.Type != b.Type {
			return apiextschema.Structural{
				Extensions: apiextschema.Extensions{
					XIntOrString: true,
				},
			}
		}
	}

	out := a
	if out.Type == "" {
		out.Type = b.Type
	}
	out.ValueValidation = mergeValueValidation(a.ValueValidation, b.ValueValidation, mode)
	out.Items = mergeStructuralPtr(a.Items, b.Items, mode)
	out.AdditionalProperties = mergeAdditionalProperties(a.AdditionalProperties, b.AdditionalProperties, mode)
	if len(b.Properties) > 0 {
		out.Properties = mergeStructuralProperties(a.Properties, b.Properties, mode)
	}
	return out
}

func effectiveMaxLength(v *apiextschema.ValueValidation) *int64 {
	if v == nil {
		return nil
	}
	if v.MaxLength != nil {
		return sanitizeBoundPtr(v.MaxLength)
	}
	if len(v.Enum) > 0 {
		_, eStr, _, _ := enumKindBounds(v.Enum)
		return eStr
	}
	return nil
}

func mergeValueValidation(a, b *apiextschema.ValueValidation, mode mergeMode) *apiextschema.ValueValidation {
	if a == nil && b == nil {
		return nil
	}
	var aItems, aLen, aProps *int64
	var bItems, bLen, bProps *int64
	if a != nil {
		aItems = sanitizeBoundPtr(a.MaxItems)
		aLen = effectiveMaxLength(a)
		aProps = sanitizeBoundPtr(a.MaxProperties)
	}
	if b != nil {
		bItems = sanitizeBoundPtr(b.MaxItems)
		bLen = effectiveMaxLength(b)
		bProps = sanitizeBoundPtr(b.MaxProperties)
	}

	if mode == mergeUnion {
		vv := apiextschema.ValueValidation{
			MaxItems:      mode.combineBound(aItems, bItems),
			MaxLength:     mode.combineBound(aLen, bLen),
			MaxProperties: mode.combineBound(aProps, bProps),
		}
		if a != nil && b != nil && a.Format != "" && a.Format == b.Format {
			vv.Format = a.Format
		}
		return &vv
	}

	// Intersection: preserve non-conflicting metadata from a (or b) and tighten bounds.
	var vv apiextschema.ValueValidation
	if a != nil {
		vv = *a
	} else if b != nil {
		vv = *b
	}
	vv.MaxItems = mode.combineBound(aItems, bItems)
	vv.MaxLength = mode.combineBound(aLen, bLen)
	vv.MaxProperties = mode.combineBound(aProps, bProps)
	return &vv
}

func mergeStructuralPtr(a, b *apiextschema.Structural, mode mergeMode) *apiextschema.Structural {
	if a != nil && b != nil {
		merged := mergeStructural(*a, *b, mode)
		return &merged
	}
	if mode == mergeUnion {
		// If one branch omits items/additionalProperties while the other constrains it,
		// the union permits unconstrained values.
		return nil
	}
	if a != nil {
		cp := *a
		return &cp
	}
	if b != nil {
		cp := *b
		return &cp
	}
	return nil
}

func isUnconstrainedAdditionalProps(ap *apiextschema.StructuralOrBool) bool {
	if ap == nil {
		return true
	}
	if ap.Bool && ap.Structural == nil {
		return true
	}
	if ap.Structural != nil && (ap.Structural.Extensions.XIntOrString || (ap.Structural.Type == "" && len(ap.Structural.Properties) == 0 && ap.Structural.Items == nil && ap.Structural.AdditionalProperties == nil)) {
		return true
	}
	return false
}

func mergeAdditionalProperties(a, b *apiextschema.StructuralOrBool, mode mergeMode) *apiextschema.StructuralOrBool {
	if a == nil && b == nil {
		return nil
	}
	if mode == mergeUnion {
		if isUnconstrainedAdditionalProps(a) || isUnconstrainedAdditionalProps(b) {
			return &apiextschema.StructuralOrBool{
				Bool: true,
				Structural: &apiextschema.Structural{
					Extensions: apiextschema.Extensions{
						XIntOrString: true,
					},
				},
			}
		}
		return &apiextschema.StructuralOrBool{
			Bool:       a.Bool || b.Bool,
			Structural: mergeStructuralPtr(a.Structural, b.Structural, mode),
		}
	}
	if a == nil {
		cp := *b
		return &cp
	}
	if b == nil {
		cp := *a
		return &cp
	}
	return &apiextschema.StructuralOrBool{
		Bool:       a.Bool && b.Bool,
		Structural: mergeStructuralPtr(a.Structural, b.Structural, mode),
	}
}

func mergeStructuralProperties(a, b map[string]apiextschema.Structural, mode mergeMode) map[string]apiextschema.Structural {
	cloned := make(map[string]apiextschema.Structural, len(a)+len(b))
	for k, ap := range a {
		cloned[k] = ap
	}
	for k, bp := range b {
		if ap, exists := cloned[k]; exists {
			cloned[k] = mergeStructural(ap, bp, mode)
		} else {
			cloned[k] = bp
		}
	}
	return cloned
}

func nestedToStructural(n apiextschema.NestedValueValidation) apiextschema.Structural {
	vv := n.ValueValidation
	st := apiextschema.Structural{
		Generic:         n.ForbiddenGenerics,
		Extensions:      n.ForbiddenExtensions,
		ValueValidation: &vv,
	}
	if st.Type == "" && n.Items != nil {
		st.Type = schemaTypeArray
	}
	if st.Type == "" && len(n.Properties) > 0 {
		st.Type = schemaTypeObject
	}
	if n.Items != nil {
		itemSt := nestedToStructural(*n.Items)
		st.Items = &itemSt
	}
	if len(n.Properties) > 0 {
		st.Properties = make(map[string]apiextschema.Structural, len(n.Properties))
		for k, v := range n.Properties {
			st.Properties[k] = nestedToStructural(v)
		}
	}
	if n.AdditionalProperties != nil {
		apSt := nestedToStructural(*n.AdditionalProperties)
		st.AdditionalProperties = &apiextschema.StructuralOrBool{Structural: &apSt}
	}
	return st
}

func minDeclaredBound(current, declared *int64) *int64 {
	d := sanitizeBoundPtr(declared)
	c := sanitizeBoundPtr(current)
	if d == nil {
		return c
	}
	if c == nil || *d < *c {
		return d
	}
	return c
}

func maxNonNilInt64Ptr(a, b *int64) *int64 {
	va := sanitizeBoundPtr(a)
	vb := sanitizeBoundPtr(b)
	if va == nil {
		return vb
	}
	if vb == nil {
		return va
	}
	if *vb > *va {
		return vb
	}
	return va
}

func maxInt64Ptr(a, b *int64) *int64 {
	va := sanitizeBoundPtr(a)
	vb := sanitizeBoundPtr(b)
	if va == nil || vb == nil {
		return nil
	}
	if *vb > *va {
		return vb
	}
	return va
}
