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
			PropagateStructuralBounds(normalized, dt)
			return dt.MaybeAssignTypeName(typeName)
		}
	}
	return apiservercel.NewObjectType(typeName, map[string]*apiservercel.DeclField{})
}

// PropagateStructuralBounds walks the Structural schema and corresponding DeclType tree,
// propagating author-declared bounds (MaxProperties, MaxItems, MaxLength) onto DeclType.MaxElements.
func PropagateStructuralBounds(s *apiextschema.Structural, dt *apiservercel.DeclType) {
	if s == nil || dt == nil || dt == apiservercel.StringType || dt == apiservercel.BytesType || dt == apiservercel.DynType {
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

	// 1. List / Array bounds
	if dt.IsList() || s.Type == schemaTypeArray || s.Items != nil {
		if vv != nil && vv.MaxItems != nil {
			dt.MaxElements = *vv.MaxItems
		} else {
			dt.MaxElements = 0
		}
	}

	// 2. Map / Freeform Object bounds
	if dt.IsMap() || (s.Type == schemaTypeObject && (hasOpenAdditionalProperties(s.AdditionalProperties) || len(s.Properties) == 0)) {
		if vv != nil && vv.MaxProperties != nil {
			dt.MaxElements = *vv.MaxProperties
		} else {
			dt.MaxElements = 0
		}
		if dt.KeyType != nil && dt.KeyType.MaxElements == 0 {
			dt.KeyType = decltype.StringTypeWithLimit(limits.MaxKubernetesNameLength)
		}
	}

	// 3. String / format: byte / x-kubernetes-int-or-string bounds
	if s.Type == schemaTypeString || (s.Extensions.XIntOrString && !hasCompositionValidation(vv)) {
		if vv != nil && vv.MaxLength != nil {
			dt.MaxElements = *vv.MaxLength
		} else if vv == nil || (len(vv.Enum) == 0 && vv.Format != "date" && vv.Format != "date-time" && vv.Format != "duration") {
			dt.MaxElements = 0
		}
	}

	// 4. Composition (oneOf / anyOf / allOf) dyn nodes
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
		for _, p := range []*int64{vv.MaxItems, vv.MaxProperties, vv.MaxLength} {
			if p != nil && *p > maxBound {
				maxBound = *p
			}
		}
	}
	if maxBound > 0 {
		dt.MaxElements = maxBound
	}
	if len(s.Properties) > 0 && len(dt.Fields) == 0 {
		dt.Fields = make(map[string]*apiservercel.DeclField, len(s.Properties))
		for propName, propSchema := range s.Properties {
			propCopy := propSchema
			dt.Fields[propName] = apiservercel.NewDeclField(propName, SchemaToDeclType(&propCopy, propName), false, nil, nil)
		}
	}
}

func propagateChildStructuralBounds(s *apiextschema.Structural, dt *apiservercel.DeclType) {
	if len(s.Properties) > 0 && len(dt.Fields) > 0 {
		for propName, propSchema := range s.Properties {
			f, ok := dt.Fields[propName]
			if !ok || f == nil || f.Type == nil {
				continue
			}
			PropagateStructuralBounds(&propSchema, f.Type)
		}
	}

	if s.AdditionalProperties != nil && s.AdditionalProperties.Structural != nil && dt.ElemType != nil {
		PropagateStructuralBounds(s.AdditionalProperties.Structural, dt.ElemType)
	}

	if s.Items != nil && dt.ElemType != nil {
		PropagateStructuralBounds(s.Items, dt.ElemType)
	}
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

	// 1. Implicit array or object/map (items/properties/additionalProperties set without type)
	if out.Type == "" && out.Items != nil {
		out.Type = schemaTypeArray
	} else if out.Type == "" && (hasOpenAdditionalProperties(out.AdditionalProperties) || len(out.Properties) > 0) {
		out.Type = schemaTypeObject
	}

	// 2. OpenAPI composition (oneOf / anyOf / allOf) at any level (root or typed object/array)
	if hasCompositionValidation(out.ValueValidation) {
		if out.Type == "" {
			out.Extensions.XIntOrString = true
		}
		synthesizeCompositionBounds(&out)
	}

	// 3. Untyped {} schema (Type == "" with no composition, properties, items, or additionalProperties)
	if out.Type == "" && !out.Extensions.XIntOrString {
		out.Extensions.XIntOrString = true
		out.Extensions.XPreserveUnknownFields = true
	}

	// 4. Boolean additionalProperties: true -> convert to Structural with XIntOrString: true so SchemaDeclType builds a MapType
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

	// 5. Freeform object (type: "object" with no static properties and no additionalProperties)
	hasExplicitMaxProps := out.ValueValidation != nil && out.ValueValidation.MaxProperties != nil
	if out.Type == schemaTypeObject && len(out.Properties) == 0 && out.AdditionalProperties == nil &&
		(hasExplicitMaxProps || out.Extensions.XPreserveUnknownFields) {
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
	acc.maxLength, acc.hasUnboundedLength = accumulateBranchBound(
		acc.maxLength, acc.hasUnboundedLength, b.MaxLength,
		branchType == schemaTypeString && len(b.Enum) == 0,
	)
	acc.maxProperties, acc.hasUnboundedProps = accumulateBranchBound(
		acc.maxProperties, acc.hasUnboundedProps, b.MaxProperties,
		branchType == schemaTypeObject && len(b.Properties) == 0,
	)
	acc.mergeBranchProperties(b.Properties)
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
		if branchType == schemaTypeObject && len(b.Properties) == 0 {
			hasFreeformObj = true
		}
		minItems = minDeclaredBound(minItems, b.MaxItems)
		minLength = minDeclaredBound(minLength, b.MaxLength)
		minProps = minDeclaredBound(minProps, b.MaxProperties)
		acc.mergeAllOfProperties(b.Properties)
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

func intersectBranchBound(
	current *int64,
	unbounded bool,
	minDeclared *int64,
	applies bool,
) (*int64, bool) {
	if minDeclared != nil {
		if current == nil || *minDeclared < *current {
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

func (acc *compositionBoundsAcc) mergeBranchProperties(props map[string]apiextschema.NestedValueValidation) {
	for propName, nestedProp := range props {
		branchProp := nestedToStructural(nestedProp)
		if acc.mergedProps == nil {
			acc.mergedProps = make(map[string]apiextschema.Structural)
		}
		if existing, exists := acc.mergedProps[propName]; exists {
			acc.mergedProps[propName] = mergeStructuralSupremum(existing, branchProp)
		} else {
			acc.mergedProps[propName] = branchProp
		}
	}
}

func (acc *compositionBoundsAcc) mergeAllOfProperties(props map[string]apiextschema.NestedValueValidation) {
	for propName, nestedProp := range props {
		branchProp := nestedToStructural(nestedProp)
		if acc.mergedProps == nil {
			acc.mergedProps = make(map[string]apiextschema.Structural)
		}
		if existing, exists := acc.mergedProps[propName]; exists {
			acc.mergedProps[propName] = mergeStructuralInfimum(existing, branchProp)
		} else {
			acc.mergedProps[propName] = branchProp
		}
	}
}

func mergeStructuralInfimum(a, b apiextschema.Structural) apiextschema.Structural {
	out := a
	if out.Type == "" {
		out.Type = b.Type
	}
	if a.ValueValidation != nil || b.ValueValidation != nil {
		var vv apiextschema.ValueValidation
		if a.ValueValidation != nil {
			vv = *a.ValueValidation
		}
		if b.ValueValidation != nil {
			vv.MaxItems = minDeclaredBound(vv.MaxItems, b.ValueValidation.MaxItems)
			vv.MaxLength = minDeclaredBound(vv.MaxLength, b.ValueValidation.MaxLength)
			vv.MaxProperties = minDeclaredBound(vv.MaxProperties, b.ValueValidation.MaxProperties)
		}
		out.ValueValidation = &vv
	}
	if a.Items != nil && b.Items != nil {
		merged := mergeStructuralInfimum(*a.Items, *b.Items)
		out.Items = &merged
	} else if out.Items == nil && b.Items != nil {
		cp := *b.Items
		out.Items = &cp
	}
	if len(b.Properties) > 0 {
		cloned := make(map[string]apiextschema.Structural, len(a.Properties)+len(b.Properties))
		for k, ap := range a.Properties {
			cloned[k] = ap
		}
		for k, bp := range b.Properties {
			if ap, exists := cloned[k]; exists {
				cloned[k] = mergeStructuralInfimum(ap, bp)
			} else {
				cloned[k] = bp
			}
		}
		out.Properties = cloned
	}
	return out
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

func mergeStructuralSupremum(a, b apiextschema.Structural) apiextschema.Structural {
	out := a
	if a.ValueValidation != nil || b.ValueValidation != nil {
		var vv apiextschema.ValueValidation
		if a.ValueValidation != nil {
			vv = *a.ValueValidation
		}
		if b.ValueValidation != nil {
			vv.MaxItems = maxInt64Ptr(vv.MaxItems, b.ValueValidation.MaxItems)
			vv.MaxLength = maxInt64Ptr(vv.MaxLength, b.ValueValidation.MaxLength)
			vv.MaxProperties = maxInt64Ptr(vv.MaxProperties, b.ValueValidation.MaxProperties)
		}
		out.ValueValidation = &vv
	}
	if a.Items != nil && b.Items != nil {
		merged := mergeStructuralSupremum(*a.Items, *b.Items)
		out.Items = &merged
	}
	if len(b.Properties) > 0 {
		cloned := make(map[string]apiextschema.Structural, len(a.Properties)+len(b.Properties))
		for k, ap := range a.Properties {
			cloned[k] = ap
		}
		for k, bp := range b.Properties {
			if ap, exists := cloned[k]; exists {
				cloned[k] = mergeStructuralSupremum(ap, bp)
			} else {
				cloned[k] = bp
			}
		}
		out.Properties = cloned
	}
	return out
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
