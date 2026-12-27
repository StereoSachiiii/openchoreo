// Copyright 2025 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package schema

import (
	"encoding/json"
	"fmt"
	"strings"

	apiext "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	extv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"

	"github.com/openriti-platform/openriti/internal/limits"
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

// StripVendorExtensions recursively removes vendor extension keys (x-*) from schema object
// nodes in a schema tree, preserving x-kubernetes-* keys, user-defined property/definition
// names (under properties, patternProperties, definitions, $defs, dependencies), and literal
// payload keywords (default, enum, example).
func StripVendorExtensions(schema map[string]any) map[string]any {
	if schema == nil {
		return nil
	}

	result := make(map[string]any, len(schema))
	for k, v := range schema {
		if len(k) > 2 && k[0] == 'x' && k[1] == '-' && !strings.HasPrefix(k, "x-kubernetes-") {
			continue
		}
		switch k {
		case "properties", "patternProperties", "definitions", "$defs":
			result[k] = stripVendorExtensionsSchemaMap(v)
		case "dependencies":
			result[k] = stripVendorExtensionsDependencies(v)
		case "items":
			result[k] = stripVendorExtensionsSchemaOrSlice(v)
		case "additionalProperties", "additionalItems", "not":
			if sub, ok := v.(map[string]any); ok {
				result[k] = StripVendorExtensions(sub)
			} else {
				result[k] = v
			}
		case "allOf", "oneOf", "anyOf":
			result[k] = stripVendorExtensionsSchemaSlice(v)
		default:
			// Preserve literal values (default, enum, example, etc.) verbatim without
			// deleting user keys that happen to start with "x-".
			result[k] = v
		}
	}
	return result
}

func stripVendorExtensionsSchemaMap(v any) any {
	m, ok := v.(map[string]any)
	if !ok {
		return v
	}
	result := make(map[string]any, len(m))
	for name, sub := range m {
		if subMap, ok := sub.(map[string]any); ok {
			result[name] = StripVendorExtensions(subMap)
		} else {
			result[name] = sub
		}
	}
	return result
}

func stripVendorExtensionsDependencies(v any) any {
	m, ok := v.(map[string]any)
	if !ok {
		return v
	}
	result := make(map[string]any, len(m))
	for name, dep := range m {
		if subMap, ok := dep.(map[string]any); ok {
			result[name] = StripVendorExtensions(subMap)
		} else {
			result[name] = dep
		}
	}
	return result
}

func stripVendorExtensionsSchemaOrSlice(v any) any {
	switch val := v.(type) {
	case map[string]any:
		return StripVendorExtensions(val)
	case []any:
		return stripVendorExtensionsSchemaSlice(val)
	default:
		return v
	}
}

func stripVendorExtensionsSchemaSlice(v any) any {
	arr, ok := v.([]any)
	if !ok {
		return v
	}
	result := make([]any, len(arr))
	for i, item := range arr {
		if subMap, ok := item.(map[string]any); ok {
			result[i] = StripVendorExtensions(subMap)
		} else {
			result[i] = item
		}
	}
	return result
}
