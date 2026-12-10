// Copyright 2025 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package schema

import (
	"encoding/json"
	"fmt"
	"strings"

	apiext "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	extv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"

	"github.com/openchoreo/openchoreo/internal/limits"
)

// OpenAPIV3ToStructural resolves $refs, applies platform defaults if enabled, and converts an openAPIV3Schema to a
// Kubernetes structural schema. Used by webhooks and pipeline for validation and defaulting.
func OpenAPIV3ToStructural(rawSchema map[string]any, cfg limits.SchemaDefaults) (*apiextschema.Structural, error) {
	eff, err := NewBoundedSchema(rawSchema, cfg)
	if err != nil {
		return nil, err
	}
	if eff == nil {
		return nil, nil
	}
	return eff.Structural()
}

// OpenAPIV3ToJSONSchema resolves $refs, applies platform defaults if enabled, and converts an openAPIV3Schema to
// v1 JSONSchemaProps for API responses.
func OpenAPIV3ToJSONSchema(rawSchema map[string]any, cfg limits.SchemaDefaults) (*extv1.JSONSchemaProps, error) {
	eff, err := NewBoundedSchema(rawSchema, cfg)
	if err != nil {
		return nil, err
	}
	if eff == nil {
		return nil, nil
	}
	return eff.JSONSchema()
}

// OpenAPIV3ToResolvedSchema resolves $refs, applies platform defaults if enabled, and removes $defs,
// returning the resolved schema as a raw map. Preserves vendor extensions (x-*).
func OpenAPIV3ToResolvedSchema(rawSchema map[string]any, cfg limits.SchemaDefaults) (map[string]any, error) {
	eff, err := NewBoundedSchema(rawSchema, cfg)
	if err != nil {
		return nil, err
	}
	if eff == nil {
		return nil, nil
	}
	return eff.Raw(), nil
}

// OpenAPIV3ToStructuralAndJSONSchema returns both structural and JSON schema formats
// from an openAPIV3Schema in one pass using the single BoundedSchema entry point.
func OpenAPIV3ToStructuralAndJSONSchema(rawSchema map[string]any, cfg limits.SchemaDefaults) (*apiextschema.Structural, *extv1.JSONSchemaProps, error) {
	eff, err := NewBoundedSchema(rawSchema, cfg)
	if err != nil {
		return nil, nil, err
	}
	if eff == nil {
		return nil, nil, nil
	}

	st, err := eff.Structural()
	if err != nil {
		return nil, nil, err
	}

	js, err := eff.JSONSchema()
	if err != nil {
		return nil, nil, err
	}

	return st, js, nil
}

// mapToInternalJSONSchema marshals a map to JSON and unmarshals into internal JSONSchemaProps.
func mapToInternalJSONSchema(schema map[string]any) (*apiext.JSONSchemaProps, error) {
	// Marshal to v1 first (has proper JSON tags), then convert to internal
	v1Schema, err := mapToV1JSONSchema(schema)
	if err != nil {
		return nil, err
	}

	internalSchema := new(apiext.JSONSchemaProps)
	if err := extv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(v1Schema, internalSchema, nil); err != nil {
		return nil, fmt.Errorf("failed to convert schema to internal type: %w", err)
	}
	return internalSchema, nil
}

// mapToV1JSONSchema marshals a map to JSON and unmarshals into v1 JSONSchemaProps.
func mapToV1JSONSchema(schema map[string]any) (*extv1.JSONSchemaProps, error) {
	data, err := json.Marshal(schema)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal schema: %w", err)
	}

	v1Schema := new(extv1.JSONSchemaProps)
	if err := json.Unmarshal(data, v1Schema); err != nil {
		return nil, fmt.Errorf("failed to unmarshal schema to JSONSchemaProps: %w", err)
	}
	return v1Schema, nil
}

// StripVendorExtensions recursively removes vendor extension keys (x-*) from a schema tree,
// but preserves x-kubernetes-* keys which are supported by Kubernetes structural schemas.
func StripVendorExtensions(schema map[string]any) map[string]any {
	if schema == nil {
		return nil
	}

	result := make(map[string]any, len(schema))
	for k, v := range schema {
		if len(k) > 2 && k[0] == 'x' && k[1] == '-' && !strings.HasPrefix(k, "x-kubernetes-") {
			continue
		}
		result[k] = stripVendorExtensionsValue(v)
	}
	return result
}

// stripVendorExtensionsValue recursively strips vendor extensions from any value.
func stripVendorExtensionsValue(v any) any {
	switch val := v.(type) {
	case map[string]any:
		return StripVendorExtensions(val)
	case []any:
		result := make([]any, len(val))
		for i, item := range val {
			result[i] = stripVendorExtensionsValue(item)
		}
		return result
	default:
		return v
	}
}
