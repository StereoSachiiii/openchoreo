// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package schema

import (
	"fmt"
	"sync"

	extv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"

	"github.com/openchoreo/openchoreo/api/v1alpha1"
	"github.com/openchoreo/openchoreo/internal/clone"
	"github.com/openchoreo/openchoreo/internal/limits"
)

// Effective encapsulates the single materialized schema representation for a given raw schema.
// All consumer projections (Raw, JSONSchema, Structural) project on demand from the same
// underlying resolved and optionally defaulted schema map.
type Effective struct {
	raw     map[string]any
	applied []AppliedDefaultBound

	mu         sync.Mutex
	jsonSchema *extv1.JSONSchemaProps
	structural *apiextschema.Structural
}

// NewEffective constructs an Effective schema from a raw schema map.
// It resolves $refs (inlining $defs) and optionally injects default bounds if cfg.Enabled is true.
func NewEffective(rawSchema map[string]any, cfg limits.SchemaDefaults) (*Effective, error) {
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

	return &Effective{
		raw:     resolved,
		applied: applied,
	}, nil
}

// NewEffectiveSection constructs an Effective schema from a CRD SchemaSection.
// Returns nil if section or its OpenAPIV3Schema is empty.
func NewEffectiveSection(section *v1alpha1.SchemaSection, cfg limits.SchemaDefaults) (*Effective, error) {
	fields, err := unmarshalSectionSchema(section)
	if err != nil {
		return nil, err
	}
	if fields == nil {
		return nil, nil
	}
	return NewEffective(fields, cfg)
}

// Raw returns a deep copy of the resolved raw schema map (preserving vendor extensions x-*).
func (e *Effective) Raw() map[string]any {
	if e == nil || e.raw == nil {
		return nil
	}
	return clone.DeepCopyMap(e.raw)
}

// Applied returns a slice of default bounds injected into this schema.
func (e *Effective) Applied() []AppliedDefaultBound {
	if e == nil {
		return nil
	}
	return e.applied
}

// JSONSchema returns the extv1.JSONSchemaProps representation, lazily built from the resolved map.
func (e *Effective) JSONSchema() (*extv1.JSONSchemaProps, error) {
	if e == nil || e.raw == nil {
		return nil, nil
	}

	e.mu.Lock()
	defer e.mu.Unlock()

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

// Structural returns the Kubernetes *apiextschema.Structural representation, lazily built from the resolved map.
// Vendor extensions (x-*) are stripped as required by Kubernetes structural schemas.
func (e *Effective) Structural() (*apiextschema.Structural, error) {
	if e == nil || e.raw == nil {
		return nil, nil
	}

	e.mu.Lock()
	defer e.mu.Unlock()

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
