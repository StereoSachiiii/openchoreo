// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package schema

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"unicode/utf8"

	extv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"

	"github.com/openriti-platform/openriti/api/v1alpha1"
	"github.com/openriti-platform/openriti/internal/clone"
	"github.com/openriti-platform/openriti/internal/limits"
)

var validJSONSchemaPropsKeys = buildValidJSONSchemaPropsKeys()

func buildValidJSONSchemaPropsKeys() map[string]bool {
	t := reflect.TypeFor[extv1.JSONSchemaProps]()
	keys := make(map[string]bool, t.NumField())
	for i := 0; i < t.NumField(); i++ {
		tag := t.Field(i).Tag.Get("json")
		if tag == "" || tag == "-" {
			continue
		}
		name, _, _ := strings.Cut(tag, ",")
		if name != "" {
			keys[name] = true
		}
	}
	return keys
}

// DefaultBoundsRejectionSuffix is appended to release validation errors when
// platform default bounds were injected into the template schema.
const DefaultBoundsRejectionSuffix = " (includes platform default bounds where omitted in the template schema)"

// BoundedSchema encapsulates the single materialized schema representation for a given raw schema.
// All consumer projections (Raw, JSONSchema, Structural) project on demand from the same
// underlying resolved and optionally defaulted schema map.
type BoundedSchema struct {
	raw     map[string]any
	cfg     limits.SchemaDefaults
	applied []AppliedDefaultBound

	jsonSchema *extv1.JSONSchemaProps
	structural *apiextschema.Structural
}

// NewBoundedSchema constructs a BoundedSchema from a raw schema map.
// It resolves $refs (inlining $defs) and optionally injects default bounds if cfg.Enabled is true.
func NewBoundedSchema(rawSchema map[string]any, cfg limits.SchemaDefaults) (*BoundedSchema, error) {
	if rawSchema == nil {
		return nil, nil
	}

	resolved, err := ResolveRefs(rawSchema)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve $ref: %w", err)
	}

	var applied []AppliedDefaultBound
	if cfg.Enabled {
		applied = InjectDefaultBounds(resolved, cfg)
	}

	return &BoundedSchema{
		raw:     resolved,
		cfg:     cfg,
		applied: applied,
	}, nil
}

// NewBoundedSection constructs a BoundedSchema from a CRD SchemaSection.
// Returns nil if section or its OpenAPIV3Schema is empty.
func NewBoundedSection(section *v1alpha1.SchemaSection, cfg limits.SchemaDefaults) (*BoundedSchema, error) {
	fields, err := unmarshalSectionSchema(section)
	if err != nil {
		return nil, err
	}
	if fields == nil {
		return nil, nil
	}
	return NewBoundedSchema(fields, cfg)
}

// Raw returns a deep copy of the resolved raw schema map (preserving vendor extensions x-*).
func (e *BoundedSchema) Raw() map[string]any {
	if e == nil || e.raw == nil {
		return nil
	}
	return clone.DeepCopyMap(e.raw)
}

// Applied returns a slice of default bounds injected into this schema.
func (e *BoundedSchema) Applied() []AppliedDefaultBound {
	if e == nil {
		return nil
	}
	return e.applied
}

// JSONSchema returns the extv1.JSONSchemaProps representation, lazily built from the resolved map.
func (e *BoundedSchema) JSONSchema() (*extv1.JSONSchemaProps, error) {
	if e == nil || e.raw == nil {
		return nil, nil
	}
	if e.jsonSchema != nil {
		return e.jsonSchema, nil
	}

	v1Schema, err := mapToV1JSONSchema(e.raw)
	if err != nil {
		return nil, err
	}
	sortRequiredFields(v1Schema)
	e.jsonSchema = v1Schema
	return e.jsonSchema, nil
}

// ValidateStrictFields checks that the resolved schema contains no unknown JSONSchemaProps
// fields (including recursively inside items and additionalProperties) and no negative bounds
// (including inside not) after stripping vendor extensions (x-*). Reuses the already-resolved
// map so callers do not re-unmarshal or re-run ResolveRefs.
func (e *BoundedSchema) ValidateStrictFields() error {
	if e == nil || e.raw == nil {
		return nil
	}
	stripped := StripVendorExtensions(e.raw)
	var errs []error
	if err := validateKnownSchemaFields(stripped, ""); err != nil {
		errs = append(errs, err)
	}
	data, err := json.Marshal(stripped)
	if err != nil {
		return fmt.Errorf("failed to marshal schema for field validation: %w", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()

	var props extv1.JSONSchemaProps
	if strictErr := decoder.Decode(&props); strictErr != nil {
		if len(errs) == 0 {
			errs = append(errs, strictErr)
		}
		props = extv1.JSONSchemaProps{}
		if err := json.Unmarshal(data, &props); err != nil {
			errs = append(errs, err)
			return errors.Join(errs...)
		}
	}
	if err := validateNonNegativeSchemaBounds(&props, ""); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// ValidateNonNegativeBounds checks that the resolved schema contains no negative bounds
// (maxItems, minItems, maxProperties, minProperties, maxLength, minLength) anywhere in the tree.
// Used by strict old-schema extraction during UPDATE ratchets so malformed stored schemas
// fail closed instead of clamping negative bounds to unbounded (0).
func (e *BoundedSchema) ValidateNonNegativeBounds() error {
	if e == nil || e.raw == nil {
		return nil
	}
	props, err := e.JSONSchema()
	if err != nil {
		return err
	}
	return validateNonNegativeSchemaBounds(props, "")
}

func validateKnownSchemaFields(raw map[string]any, path string) error {
	if len(raw) == 0 {
		return nil
	}
	keys := make([]string, 0, len(raw))
	for k := range raw {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	var errs []error
	for _, k := range keys {
		if !validJSONSchemaPropsKeys[k] {
			if path != "" {
				errs = append(errs, fmt.Errorf("%s: json: unknown field %q", path, k))
			} else {
				errs = append(errs, fmt.Errorf("json: unknown field %q", k))
			}
			continue
		}
		v := raw[k]
		switch k {
		case "properties", "patternProperties", "definitions":
			if m, ok := v.(map[string]any); ok {
				propNames := make([]string, 0, len(m))
				for pn := range m {
					propNames = append(propNames, pn)
				}
				slices.Sort(propNames)
				for _, pn := range propNames {
					if sub, ok := m[pn].(map[string]any); ok {
						if err := validateKnownSchemaFields(sub, joinSchemaPath(path, pn)); err != nil {
							errs = append(errs, err)
						}
					}
				}
			}
		case "dependencies":
			if m, ok := v.(map[string]any); ok {
				depNames := make([]string, 0, len(m))
				for dn := range m {
					depNames = append(depNames, dn)
				}
				slices.Sort(depNames)
				for _, dn := range depNames {
					if sub, ok := m[dn].(map[string]any); ok {
						if err := validateKnownSchemaFields(sub, joinSchemaPath(path, dn)); err != nil {
							errs = append(errs, err)
						}
					}
				}
			}
		case "items":
			switch it := v.(type) {
			case map[string]any:
				if err := validateKnownSchemaFields(it, path+"[]"); err != nil {
					errs = append(errs, err)
				}
			case []any:
				for i, elem := range it {
					if sub, ok := elem.(map[string]any); ok {
						if err := validateKnownSchemaFields(sub, fmt.Sprintf("%s[%d]", path, i)); err != nil {
							errs = append(errs, err)
						}
					}
				}
			}
		case "additionalProperties", "additionalItems", "not":
			if sub, ok := v.(map[string]any); ok {
				if err := validateKnownSchemaFields(sub, joinSchemaPath(path, k)); err != nil {
					errs = append(errs, err)
				}
			}
		case "allOf", "oneOf", "anyOf":
			if arr, ok := v.([]any); ok {
				for i, elem := range arr {
					if sub, ok := elem.(map[string]any); ok {
						if err := validateKnownSchemaFields(sub, fmt.Sprintf("%s.%s[%d]", path, k, i)); err != nil {
							errs = append(errs, err)
						}
					}
				}
			}
		}
	}
	return errors.Join(errs...)
}

func validateNonNegativeSchemaBounds(p *extv1.JSONSchemaProps, path string) error {
	if p == nil {
		return nil
	}
	check := func(val *int64, keyword string) error {
		if val != nil && *val < 0 {
			if path != "" {
				return fmt.Errorf("%s.%s must be non-negative, got %d", path, keyword, *val)
			}
			return fmt.Errorf("%s must be non-negative, got %d", keyword, *val)
		}
		return nil
	}
	for _, c := range []struct {
		v *int64
		k string
	}{
		{p.MaxItems, "maxItems"},
		{p.MinItems, "minItems"},
		{p.MaxProperties, "maxProperties"},
		{p.MinProperties, "minProperties"},
		{p.MaxLength, "maxLength"},
		{p.MinLength, "minLength"},
	} {
		if err := check(c.v, c.k); err != nil {
			return err
		}
	}
	for name, prop := range p.Properties {
		propCopy := prop
		if err := validateNonNegativeSchemaBounds(&propCopy, joinSchemaPath(path, name)); err != nil {
			return err
		}
	}
	if p.Items != nil {
		if err := validateNonNegativeSchemaBounds(p.Items.Schema, path+"[]"); err != nil {
			return err
		}
		for i := range p.Items.JSONSchemas {
			if err := validateNonNegativeSchemaBounds(&p.Items.JSONSchemas[i], fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
	}
	if p.AdditionalProperties != nil && p.AdditionalProperties.Schema != nil {
		if err := validateNonNegativeSchemaBounds(p.AdditionalProperties.Schema, joinSchemaPath(path, "additionalProperties")); err != nil {
			return err
		}
	}
	if p.AdditionalItems != nil && p.AdditionalItems.Schema != nil {
		if err := validateNonNegativeSchemaBounds(p.AdditionalItems.Schema, joinSchemaPath(path, "additionalItems")); err != nil {
			return err
		}
	}
	if p.Not != nil {
		if err := validateNonNegativeSchemaBounds(p.Not, joinSchemaPath(path, "not")); err != nil {
			return err
		}
	}
	for name, prop := range p.PatternProperties {
		propCopy := prop
		if err := validateNonNegativeSchemaBounds(&propCopy, joinSchemaPath(path, name)); err != nil {
			return err
		}
	}
	for name, prop := range p.Definitions {
		propCopy := prop
		if err := validateNonNegativeSchemaBounds(&propCopy, joinSchemaPath(path, name)); err != nil {
			return err
		}
	}
	for name, dep := range p.Dependencies {
		if dep.Schema != nil {
			if err := validateNonNegativeSchemaBounds(dep.Schema, joinSchemaPath(path, name)); err != nil {
				return err
			}
		}
	}
	for i := range p.AllOf {
		if err := validateNonNegativeSchemaBounds(&p.AllOf[i], fmt.Sprintf("%s.allOf[%d]", path, i)); err != nil {
			return err
		}
	}
	for i := range p.OneOf {
		if err := validateNonNegativeSchemaBounds(&p.OneOf[i], fmt.Sprintf("%s.oneOf[%d]", path, i)); err != nil {
			return err
		}
	}
	for i := range p.AnyOf {
		if err := validateNonNegativeSchemaBounds(&p.AnyOf[i], fmt.Sprintf("%s.anyOf[%d]", path, i)); err != nil {
			return err
		}
	}
	return nil
}

// Structural returns the Kubernetes *apiextschema.Structural representation, lazily built from the resolved map.
// Vendor extensions (x-*) are stripped as required by Kubernetes structural schemas.
func (e *BoundedSchema) Structural() (*apiextschema.Structural, error) {
	if e == nil || e.raw == nil {
		return nil, nil
	}
	if e.structural != nil {
		return e.structural, nil
	}

	stripped := StripVendorExtensions(e.raw)
	internalSchema, err := mapToInternalJSONSchema(stripped)
	if err != nil {
		return nil, err
	}

	structural, err := apiextschema.NewStructural(internalSchema)
	if err != nil {
		return nil, fmt.Errorf("failed to build structural schema: %w", err)
	}

	e.structural = structural
	return e.structural, nil
}

// ValidatePayload validates a decoded parameter/config map against the bounded JSONSchema
// and, when SchemaDefaults is enabled, recursively enforces default bounds inside undeclared
// subtrees under x-kubernetes-preserve-unknown-fields: true.
func (e *BoundedSchema) ValidatePayload(params map[string]any) error {
	if e == nil || e.raw == nil {
		return nil
	}
	jsonSchema, err := e.JSONSchema()
	if err != nil {
		return err
	}
	if err := ValidateWithJSONSchema(params, jsonSchema); err != nil {
		return err
	}
	if e.cfg.Enabled {
		return validatePreserveUnknownBounds(params, e.raw, e.cfg, "")
	}
	return nil
}

func validatePreserveUnknownBounds(v any, s map[string]any, cfg limits.SchemaDefaults, path string) error {
	if s == nil {
		return nil
	}

	// Recurse into composition branches so x-kubernetes-preserve-unknown-fields inside
	// allOf/oneOf/anyOf enforces recursive default bounds on matching values.
	if allOf, ok := s["allOf"].([]any); ok {
		for _, b := range allOf {
			if bm, ok := b.(map[string]any); ok {
				if err := validatePreserveUnknownBounds(v, bm, cfg, path); err != nil {
					return err
				}
			}
		}
	}
	for _, kw := range []string{"oneOf", "anyOf"} {
		if branches, ok := s[kw].([]any); ok {
			for _, b := range branches {
				if bm, ok := b.(map[string]any); ok && branchTypeCompatible(v, bm) {
					if err := validatePreserveUnknownBounds(v, bm, cfg, path); err != nil {
						return err
					}
				}
			}
		}
	}

	preserveUnknown, _ := s["x-kubernetes-preserve-unknown-fields"].(bool)
	switch x := v.(type) {
	case map[string]any:
		props, _ := s["properties"].(map[string]any)
		addProps, hasAddPropsMap := s["additionalProperties"].(map[string]any)
		for k, child := range x {
			childPath := joinSchemaPath(path, k)
			if p, ok := props[k].(map[string]any); ok {
				if err := validatePreserveUnknownBounds(child, p, cfg, childPath); err != nil {
					return err
				}
			} else if hasAddPropsMap && len(addProps) > 0 && !(preserveUnknown && isEmptyOrUntypedSchema(addProps)) {
				if err := validatePreserveUnknownBounds(child, addProps, cfg, childPath); err != nil {
					return err
				}
			} else if preserveUnknown {
				if err := validateRecursiveDefaultBounds(child, cfg, childPath); err != nil {
					return err
				}
			}
		}
	case []any:
		switch items := s["items"].(type) {
		case map[string]any:
			if preserveUnknown && isEmptyOrUntypedSchema(items) {
				return validateRecursiveDefaultBounds(x, cfg, path)
			}
			for i, child := range x {
				if err := validatePreserveUnknownBounds(child, items, cfg, fmt.Sprintf("%s[%d]", path, i)); err != nil {
					return err
				}
			}
		case []any:
			addItems, hasAddItemsMap := s["additionalItems"].(map[string]any)
			for i, child := range x {
				childPath := fmt.Sprintf("%s[%d]", path, i)
				if i < len(items) {
					if itemMap, ok := items[i].(map[string]any); ok {
						if err := validatePreserveUnknownBounds(child, itemMap, cfg, childPath); err != nil {
							return err
						}
					}
				} else if hasAddItemsMap {
					if err := validatePreserveUnknownBounds(child, addItems, cfg, childPath); err != nil {
						return err
					}
				} else if preserveUnknown {
					if err := validateRecursiveDefaultBounds(child, cfg, childPath); err != nil {
						return err
					}
				}
			}
		default:
			if preserveUnknown {
				return validateRecursiveDefaultBounds(x, cfg, path)
			}
		}
	case string:
		if preserveUnknown {
			return validateRecursiveDefaultBounds(x, cfg, path)
		}
	}
	return nil
}

func branchTypeCompatible(v any, branch map[string]any) bool {
	t, _ := branch["type"].(string)
	if t == "" {
		return true
	}
	switch v.(type) {
	case map[string]any:
		return t == typeObject
	case []any:
		return t == typeArray
	case string:
		return t == typeString
	default:
		return false
	}
}

func isEmptyOrUntypedSchema(s map[string]any) bool {
	if len(s) == 0 {
		return true
	}
	if _, hasType := s["type"]; hasType {
		return false
	}
	for _, k := range []string{"properties", "items", "additionalProperties", "allOf", "oneOf", "anyOf"} {
		if _, ok := s[k]; ok {
			return false
		}
	}
	return true
}

func validateRecursiveDefaultBounds(v any, cfg limits.SchemaDefaults, path string) error {
	switch x := v.(type) {
	case map[string]any:
		if cfg.MaxProperties > 0 && int64(len(x)) > cfg.MaxProperties {
			return fmt.Errorf("%s: object has %d properties, exceeding limit %d", path, len(x), cfg.MaxProperties)
		}
		for k, child := range x {
			if err := validateRecursiveDefaultBounds(child, cfg, joinSchemaPath(path, k)); err != nil {
				return err
			}
		}
	case []any:
		if cfg.MaxItems > 0 && int64(len(x)) > cfg.MaxItems {
			return fmt.Errorf("%s: array has %d items, exceeding limit %d", path, len(x), cfg.MaxItems)
		}
		for i, child := range x {
			if err := validateRecursiveDefaultBounds(child, cfg, fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
	case string:
		runeLen := int64(utf8.RuneCountInString(x))
		if cfg.MaxLength > 0 && runeLen > cfg.MaxLength {
			return fmt.Errorf("%s: string has %d characters, exceeding limit %d", path, runeLen, cfg.MaxLength)
		}
	}
	return nil
}
