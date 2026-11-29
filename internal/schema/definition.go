// Copyright 2025 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package schema

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	apiext "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	extv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/defaulting"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/validation"

	"github.com/openchoreo/openchoreo/api/v1alpha1"
	"github.com/openchoreo/openchoreo/internal/limits"
)

const (
	typeInteger = "integer"
)

// ResolveSectionToStructural converts a SchemaSection into a Kubernetes structural schema.
// Returns nil if the section is nil or empty.
func ResolveSectionToStructural(section *v1alpha1.SchemaSection) (*apiextschema.Structural, error) {
	eff, err := NewEffectiveSection(section, limits.ActiveSchemaDefaults())
	if err != nil {
		return nil, err
	}
	if eff == nil {
		return nil, nil
	}
	return eff.Structural()
}

// ResolveSectionToBundle converts a SchemaSection into both structural and JSON schema formats.
// Returns nil for both if the section is nil or empty.
func ResolveSectionToBundle(section *v1alpha1.SchemaSection) (*apiextschema.Structural, *extv1.JSONSchemaProps, error) {
	eff, err := NewEffectiveSection(section, limits.ActiveSchemaDefaults())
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

// SectionToJSONSchema converts a SchemaSection to JSON Schema for API responses.
func SectionToJSONSchema(section *v1alpha1.SchemaSection) (*extv1.JSONSchemaProps, error) {
	eff, err := NewEffectiveSection(section, limits.ActiveSchemaDefaults())
	if err != nil {
		return nil, err
	}
	if eff == nil {
		return &extv1.JSONSchemaProps{
			Type:       "object",
			Properties: map[string]extv1.JSONSchemaProps{},
		}, nil
	}
	js, err := eff.JSONSchema()
	if err != nil {
		return nil, err
	}
	if js == nil {
		return &extv1.JSONSchemaProps{
			Type:       "object",
			Properties: map[string]extv1.JSONSchemaProps{},
		}, nil
	}
	return js, nil
}

// SectionToRawJSONSchema converts a SchemaSection to a raw map for API responses.
// This preserves vendor extensions (x-*) that are lost when converting through extv1.JSONSchemaProps.
func SectionToRawJSONSchema(section *v1alpha1.SchemaSection) (map[string]any, error) {
	eff, err := NewEffectiveSection(section, limits.ActiveSchemaDefaults())
	if err != nil {
		return nil, err
	}
	if eff == nil {
		return map[string]any{
			"type":       "object",
			"properties": map[string]any{},
		}, nil
	}
	raw := eff.Raw()
	if raw == nil {
		return map[string]any{
			"type":       "object",
			"properties": map[string]any{},
		}, nil
	}
	return raw, nil
}

// unmarshalSectionSchema extracts and unmarshals the OpenAPI v3 schema from a SchemaSection.
// Returns (nil, nil) if the section is nil or has no schema content.
func unmarshalSectionSchema(section *v1alpha1.SchemaSection) (map[string]any, error) {
	if section == nil || section.OpenAPIV3Schema == nil || len(section.OpenAPIV3Schema.Raw) == 0 {
		return nil, nil
	}
	var fields map[string]any
	if err := json.Unmarshal(section.OpenAPIV3Schema.Raw, &fields); err != nil {
		return nil, fmt.Errorf("failed to parse schema: %w", err)
	}
	return fields, nil
}

// ApplyDefaults applies schema default values to a target object using Kubernetes defaulting logic.
func ApplyDefaults(target map[string]any, structural *apiextschema.Structural) map[string]any {
	if structural == nil {
		return target
	}
	if target == nil {
		target = map[string]any{}
	}
	defaulting.Default(target, structural)
	return target
}

// sortRequiredFields recursively sorts the 'required' arrays in a JSON schema.
func sortRequiredFields(schema *extv1.JSONSchemaProps) {
	if schema == nil {
		return
	}
	if len(schema.Required) > 0 {
		sort.Strings(schema.Required)
	}
	if schema.Properties != nil {
		for key := range schema.Properties {
			prop := schema.Properties[key]
			sortRequiredFields(&prop)
			schema.Properties[key] = prop
		}
	}
	if schema.Items != nil && schema.Items.Schema != nil {
		sortRequiredFields(schema.Items.Schema)
	}
	if schema.AdditionalProperties != nil && schema.AdditionalProperties.Schema != nil {
		sortRequiredFields(schema.AdditionalProperties.Schema)
	}
}

// ValidateWithJSONSchema validates values against a JSONSchemaProps using Kubernetes validation.
func ValidateWithJSONSchema(values map[string]any, jsonSchema *extv1.JSONSchemaProps) error {
	if jsonSchema == nil {
		return fmt.Errorf("schema is nil")
	}

	internalSchema := new(apiext.JSONSchemaProps)
	if err := extv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(jsonSchema, internalSchema, nil); err != nil {
		return fmt.Errorf("failed to convert schema: %w", err)
	}

	validator, _, err := validation.NewSchemaValidator(internalSchema)
	if err != nil {
		return fmt.Errorf("failed to create schema validator: %w", err)
	}

	result := validator.Validate(values)
	if !result.IsValid() {
		var errMsgs []string
		for _, err := range result.Errors {
			msg := strings.ReplaceAll(err.Error(), " in body", "")
			errMsgs = append(errMsgs, msg)
		}
		return fmt.Errorf("%s", strings.Join(errMsgs, "; "))
	}

	return nil
}

// ApplySectionDefaultsAndValidate resolves section, overlays its schema defaults onto target,
// and validates the resulting map against the section's JSON schema.
func ApplySectionDefaultsAndValidate(target map[string]any, section *v1alpha1.SchemaSection) (map[string]any, error) {
	if target == nil {
		target = map[string]any{}
	}
	structural, jsonSchema, err := ResolveSectionToBundle(section)
	if err != nil {
		return nil, err
	}
	if structural == nil {
		return target, nil
	}
	defaulted := ApplyDefaults(target, structural)
	if jsonSchema != nil {
		if err := ValidateWithJSONSchema(defaulted, jsonSchema); err != nil {
			return nil, fmt.Errorf("parameters validation failed: %w", err)
		}
	}
	return defaulted, nil
}
