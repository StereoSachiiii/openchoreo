// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package schema

import (
	"bytes"
	"encoding/json"
	"fmt"

	extv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"

	"github.com/openchoreo/openchoreo/api/v1alpha1"
	"github.com/openchoreo/openchoreo/internal/clone"
	"github.com/openchoreo/openchoreo/internal/limits"
)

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
// fields after stripping vendor extensions (x-*). Reuses the already-resolved map so callers
// do not re-unmarshal or re-run ResolveRefs.
func (e *BoundedSchema) ValidateStrictFields() error {
	if e == nil || e.raw == nil {
		return nil
	}
	stripped := StripVendorExtensions(e.raw)
	data, err := json.Marshal(stripped)
	if err != nil {
		return fmt.Errorf("failed to marshal schema for field validation: %w", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()

	var props extv1.JSONSchemaProps
	if err := decoder.Decode(&props); err != nil {
		return err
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
	preserveUnknown, _ := s["x-kubernetes-preserve-unknown-fields"].(bool)
	switch x := v.(type) {
	case map[string]any:
		props, _ := s["properties"].(map[string]any)
		addProps, _ := s["additionalProperties"].(map[string]any)
		for k, child := range x {
			childPath := joinSchemaPath(path, k)
			if p, ok := props[k].(map[string]any); ok {
				if err := validatePreserveUnknownBounds(child, p, cfg, childPath); err != nil {
					return err
				}
			} else if addProps != nil {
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
		if items, ok := s["items"].(map[string]any); ok {
			for i, child := range x {
				if err := validatePreserveUnknownBounds(child, items, cfg, fmt.Sprintf("%s[%d]", path, i)); err != nil {
					return err
				}
			}
		}
	}
	return nil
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
		if cfg.MaxLength > 0 && int64(len(x)) > cfg.MaxLength {
			return fmt.Errorf("%s: string has %d bytes, exceeding limit %d", path, len(x), cfg.MaxLength)
		}
	}
	return nil
}
