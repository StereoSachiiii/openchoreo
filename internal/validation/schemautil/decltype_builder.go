// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package schemautil

import (
	apiextschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel/model"
	apiservercel "k8s.io/apiserver/pkg/cel"

	"github.com/openchoreo/openchoreo/internal/limits"
	"github.com/openchoreo/openchoreo/internal/validation/decltype"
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
			dt = dt.MaybeAssignTypeName(typeName)
			PropagateStructuralBounds(normalized, dt)
			return dt
		}
	}
	return apiservercel.NewObjectType(typeName, map[string]*apiservercel.DeclField{})
}

func isSharedSingletonDeclType(dt *apiservercel.DeclType) bool {
	return dt == apiservercel.StringType ||
		dt == apiservercel.BytesType ||
		dt == apiservercel.DynType ||
		dt == apiservercel.IntType ||
		dt == apiservercel.UintType ||
		dt == apiservercel.BoolType ||
		dt == apiservercel.DoubleType ||
		dt == apiservercel.NullType ||
		dt == apiservercel.TimestampType ||
		dt == apiservercel.DurationType ||
		dt == apiservercel.AnyType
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
			dt.MaxElements = *vv.MaxItems
		} else {
			dt.MaxElements = 0
		}
	}

	// Map / Freeform Object / preserve-unknown-fields Object bounds
	if dt.IsMap() || (s.Type == schemaTypeObject && (hasOpenAdditionalProperties(s.AdditionalProperties) || len(s.Properties) == 0 || s.Extensions.XPreserveUnknownFields)) {
		if vv != nil && vv.MaxProperties != nil {
			dt.MaxElements = *vv.MaxProperties
		} else {
			dt.MaxElements = 0
		}
		if dt.KeyType != nil && dt.KeyType.MaxElements == 0 {
			dt.KeyType = decltype.StringTypeWithLimit(limits.MaxKubernetesNameLength)
		}
	}

	// String / format: byte / x-kubernetes-int-or-string bounds.
	// Preserve SchemaDeclType's tight bounds on enums and fixed-length formats (date, date-time, duration).
	if s.Type == schemaTypeString || (s.Extensions.XIntOrString && !hasCompositionValidation(vv)) {
		if vv != nil && vv.MaxLength != nil {
			dt.MaxElements = *vv.MaxLength
		} else if vv == nil || (len(vv.Enum) == 0 && vv.Format != "date" && vv.Format != "date-time" && vv.Format != "duration") {
			dt.MaxElements = 0
		}
	}

	// Composition (oneOf / anyOf / allOf) dyn nodes
	if hasCompositionValidation(vv) {
		applyCompositionNodeBounds(s, dt)
	}
}

func applyCompositionNodeBounds(s *apiextschema.Structural, dt *apiservercel.DeclType) {
	vv := s.ValueValidation
	if vv == nil {
		return
	}
	var maxBound int64
	switch s.Type {
	case schemaTypeString:
		if vv.MaxLength != nil {
			maxBound = *vv.MaxLength
		}
	case schemaTypeArray:
		if vv.MaxItems != nil {
			maxBound = *vv.MaxItems
		}
	case schemaTypeObject:
		if vv.MaxProperties != nil {
			maxBound = *vv.MaxProperties
		}
	default:
		if hasUnboundedCompositionBranch(vv) {
			maxBound = 0
		} else {
			for _, p := range []*int64{vv.MaxItems, vv.MaxProperties, vv.MaxLength} {
				if p != nil && *p > maxBound {
					maxBound = *p
				}
			}
		}
	}
	dt.MaxElements = maxBound
	if len(s.Properties) > 0 && len(dt.Fields) == 0 {
		dt.Fields = make(map[string]*apiservercel.DeclField, len(s.Properties))
		for propName, propSchema := range s.Properties {
			propCopy := propSchema
			dt.Fields[propName] = apiservercel.NewDeclField(propName, SchemaToDeclType(&propCopy, propName), false, nil, nil)
		}
	}
}

func hasUnboundedCompositionBranch(vv *apiextschema.ValueValidation) bool {
	if vv == nil {
		return false
	}
	var acc compositionBoundsAcc
	for _, b := range vv.OneOf {
		acc.mergeBranch(b)
	}
	for _, b := range vv.AnyOf {
		acc.mergeBranch(b)
	}
	return acc.hasUnboundedItems || acc.hasUnboundedLength || acc.hasUnboundedProps
}

func propagateChildStructuralBounds(s *apiextschema.Structural, dt *apiservercel.DeclType) {
	if len(s.Properties) > 0 && len(dt.Fields) > 0 {
		for propName, propSchema := range s.Properties {
			f, ok := dt.Fields[propName]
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
// construct (implicit arrays, additionalProperties: true, freeform objects, untyped {} schemas,
// and oneOf/anyOf/allOf at root or with nested properties/items/additionalProperties) converts
// cleanly to a bounded CEL DeclType.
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
		if out.Type == "" {
			out.Extensions.XIntOrString = true
		}
		synthesizeCompositionBounds(&out)
	}

	// Untyped {} schema: model.SchemaDeclType returns nil for empty types unless XIntOrString is set,
	// which makes it emit DynType so CEL expressions can still compile against the field.
	if out.Type == "" && !out.Extensions.XIntOrString {
		out.Extensions.XIntOrString = true
		out.Extensions.XPreserveUnknownFields = true
	}

	// Boolean additionalProperties: true: model.SchemaDeclType ignores Bool-only additionalProperties,
	// so attach a synthetic XIntOrString Structural value to force a MapType(string, dyn).
	if out.AdditionalProperties != nil && out.AdditionalProperties.Bool && out.AdditionalProperties.Structural == nil {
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

type compositionBoundsAcc struct {
	maxItems           *int64
	maxLength          *int64
	maxProperties      *int64
	hasUnboundedItems  bool
	hasUnboundedLength bool
	hasUnboundedProps  bool
	mergedProps        map[string]apiextschema.Structural
}

// synthesizeCompositionBounds computes worst-case bounds across OpenAPI composition keywords:
// oneOf/anyOf takes the maximum bound across branches (unbounded if any branch omits a bound),
// while allOf takes the tightest (minimum) bound across branches. Nested object properties are
// also merged so CEL can type-check field accesses inside composed schemas.
func synthesizeCompositionBounds(s *apiextschema.Structural) {
	if s == nil || s.ValueValidation == nil {
		return
	}
	v := s.ValueValidation
	var acc compositionBoundsAcc
	if len(s.Properties) > 0 {
		acc.mergedProps = make(map[string]apiextschema.Structural, len(s.Properties))
		for k, prop := range s.Properties {
			acc.mergedProps[k] = prop
		}
	}

	for _, b := range v.OneOf {
		acc.mergeBranch(b)
	}
	for _, b := range v.AnyOf {
		acc.mergeBranch(b)
	}
	if len(v.AllOf) > 0 {
		acc.mergeAllOf(v.AllOf)
	}

	if v.MaxItems == nil && acc.maxItems != nil && !acc.hasUnboundedItems {
		v.MaxItems = acc.maxItems
	}
	if v.MaxLength == nil && acc.maxLength != nil && !acc.hasUnboundedLength {
		v.MaxLength = acc.maxLength
	}
	if v.MaxProperties == nil && acc.maxProperties != nil && !acc.hasUnboundedProps {
		v.MaxProperties = acc.maxProperties
	}
	if len(acc.mergedProps) > 0 {
		s.Properties = acc.mergedProps
	}
}

func (acc *compositionBoundsAcc) mergeBranch(b apiextschema.NestedValueValidation) {
	branchType := b.ForbiddenGenerics.Type
	acc.maxItems, acc.hasUnboundedItems = accumulateBranchBound(
		acc.maxItems, acc.hasUnboundedItems, b.MaxItems,
		branchType == schemaTypeArray || b.Items != nil,
	)
	branchMaxLen := b.MaxLength
	if branchMaxLen == nil && branchType == schemaTypeString && len(b.Enum) > 0 {
		if maxEnumLen, ok := maxEnumStringLength(b.Enum); ok {
			branchMaxLen = &maxEnumLen
		}
	}
	acc.maxLength, acc.hasUnboundedLength = accumulateBranchBound(
		acc.maxLength, acc.hasUnboundedLength, branchMaxLen,
		branchType == schemaTypeString,
	)
	acc.maxProperties, acc.hasUnboundedProps = accumulateBranchBound(
		acc.maxProperties, acc.hasUnboundedProps, b.MaxProperties,
		branchType == schemaTypeObject && (b.AdditionalProperties != nil || len(b.Properties) == 0),
	)
	acc.mergeProperties(b.Properties, maxInt64Ptr)
}

// mergeAllOf intersects bounds across allOf branches: any explicitly declared bound constrains the
// intersection, so the minimum declared bound wins (and is not loosened by sibling branches that omit it).
func (acc *compositionBoundsAcc) mergeAllOf(branches []apiextschema.NestedValueValidation) {
	var (
		minItems, minLength, minProps       *int64
		hasArray, hasString, hasFreeformObj bool
	)
	for _, b := range branches {
		branchType := b.ForbiddenGenerics.Type
		if branchType == schemaTypeArray || b.Items != nil {
			hasArray = true
		}
		if branchType == schemaTypeString && len(b.Enum) == 0 {
			hasString = true
		}
		if branchType == schemaTypeObject && (b.AdditionalProperties != nil || len(b.Properties) == 0) {
			hasFreeformObj = true
		}
		minItems = minDeclaredBound(minItems, b.MaxItems)
		minLength = minDeclaredBound(minLength, b.MaxLength)
		minProps = minDeclaredBound(minProps, b.MaxProperties)
		acc.mergeProperties(b.Properties, minDeclaredBound)
	}

	acc.maxItems, acc.hasUnboundedItems = intersectBranchBound(acc.maxItems, acc.hasUnboundedItems, minItems, hasArray)
	acc.maxLength, acc.hasUnboundedLength = intersectBranchBound(acc.maxLength, acc.hasUnboundedLength, minLength, hasString)
	acc.maxProperties, acc.hasUnboundedProps = intersectBranchBound(acc.maxProperties, acc.hasUnboundedProps, minProps, hasFreeformObj)
}

func minDeclaredBound(current, declared *int64) *int64 {
	if declared == nil {
		return current
	}
	if current == nil || *declared < *current {
		val := *declared
		return &val
	}
	return current
}

func maxEnumStringLength(enums []apiextschema.JSON) (int64, bool) {
	var maxLen int64
	found := false
	for _, e := range enums {
		if s, ok := e.Object.(string); ok {
			found = true
			if int64(len(s)) > maxLen {
				maxLen = int64(len(s))
			}
		}
	}
	return maxLen, found
}

func intersectBranchBound(
	current *int64,
	unbounded bool,
	minDeclared *int64,
	applies bool,
) (*int64, bool) {
	if minDeclared != nil {
		if unbounded || current == nil || *minDeclared < *current {
			val := *minDeclared
			current = &val
		}
		return current, false
	}
	if applies && current == nil {
		return nil, true
	}
	return current, unbounded
}

func accumulateBranchBound(
	current *int64,
	unbounded bool,
	declared *int64,
	applies bool,
) (*int64, bool) {
	if declared == nil && applies {
		unbounded = true
	}
	if declared != nil && (current == nil || *declared > *current) {
		val := *declared
		current = &val
	}
	return current, unbounded
}

func (acc *compositionBoundsAcc) mergeProperties(
	props map[string]apiextschema.NestedValueValidation,
	combine func(a, b *int64) *int64,
) {
	for propName, nestedProp := range props {
		branchProp := nestedToStructural(nestedProp)
		if acc.mergedProps == nil {
			acc.mergedProps = make(map[string]apiextschema.Structural)
		}
		if existing, exists := acc.mergedProps[propName]; exists {
			acc.mergedProps[propName] = mergeStructural(existing, branchProp, combine)
		} else {
			acc.mergedProps[propName] = branchProp
		}
	}
}

func mergeStructural(a, b apiextschema.Structural, combine func(a, b *int64) *int64) apiextschema.Structural {
	out := a
	if out.Type == "" {
		out.Type = b.Type
	}
	out.ValueValidation = mergeValueValidation(a.ValueValidation, b.ValueValidation, combine)
	out.Items = mergeStructuralPtr(a.Items, b.Items, combine)
	out.AdditionalProperties = mergeAdditionalProperties(a.AdditionalProperties, b.AdditionalProperties, combine)
	if len(b.Properties) > 0 {
		out.Properties = mergeStructuralProperties(a.Properties, b.Properties, combine)
	}
	return out
}

func mergeValueValidation(
	a, b *apiextschema.ValueValidation,
	combine func(a, b *int64) *int64,
) *apiextschema.ValueValidation {
	if a == nil && b == nil {
		return nil
	}
	var vv apiextschema.ValueValidation
	if a != nil {
		vv = *a
	}
	var bItems, bLen, bProps *int64
	if b != nil {
		bItems, bLen, bProps = b.MaxItems, b.MaxLength, b.MaxProperties
	}
	vv.MaxItems = combine(vv.MaxItems, bItems)
	vv.MaxLength = combine(vv.MaxLength, bLen)
	vv.MaxProperties = combine(vv.MaxProperties, bProps)
	return &vv
}

func mergeStructuralPtr(
	a, b *apiextschema.Structural,
	combine func(a, b *int64) *int64,
) *apiextschema.Structural {
	if a != nil && b != nil {
		merged := mergeStructural(*a, *b, combine)
		return &merged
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

func mergeAdditionalProperties(
	a, b *apiextschema.StructuralOrBool,
	combine func(a, b *int64) *int64,
) *apiextschema.StructuralOrBool {
	if a == nil && b == nil {
		return nil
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
		Bool:       a.Bool || b.Bool,
		Structural: mergeStructuralPtr(a.Structural, b.Structural, combine),
	}
}

func mergeStructuralProperties(
	a, b map[string]apiextschema.Structural,
	combine func(a, b *int64) *int64,
) map[string]apiextschema.Structural {
	cloned := make(map[string]apiextschema.Structural, len(a)+len(b))
	for k, ap := range a {
		cloned[k] = ap
	}
	for k, bp := range b {
		if ap, exists := cloned[k]; exists {
			cloned[k] = mergeStructural(ap, bp, combine)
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

func maxInt64Ptr(a, b *int64) *int64 {
	if a == nil || b == nil {
		return nil
	}
	val := *a
	if *b > val {
		val = *b
	}
	return &val
}
