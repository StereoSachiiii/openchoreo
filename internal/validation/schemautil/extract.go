// Copyright 2025 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

// Package schemautil extracts and converts OpenAPI structural schemas into bounded CEL DeclTypes.
package schemautil

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"

	apiext "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	extv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"

	"github.com/openriti-platform/openriti/api/v1alpha1"
	"github.com/openriti-platform/openriti/internal/schema"
)

// omitValue is used to omit the value from field.Invalid error messages
var omitValue = field.OmitValueType{}

// validJSONSchemaPropsKeys holds all valid JSON field names of extv1.JSONSchemaProps,
// derived once via reflection so recursive subschema validation never drifts from K8s types.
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

// ExtractStructuralSchemas extracts and builds structural schemas from SchemaSection inputs.
// Returns parameters schema, environmentConfigs schema, and any validation errors.
func ExtractStructuralSchemas(
	parameters *v1alpha1.SchemaSection,
	environmentConfigs *v1alpha1.SchemaSection,
	basePath *field.Path,
) (*apiextschema.Structural, *apiextschema.Structural, field.ErrorList) {
	allErrs := field.ErrorList{}

	parametersSchema, err := schema.ResolveSectionToStructural(parameters)
	if err != nil {
		allErrs = append(allErrs, field.Invalid(
			basePath.Child("parameters"),
			omitValue,
			fmt.Sprintf("failed to parse parameters schema: %v", err)))
	}

	envConfigsSchema, err := schema.ResolveSectionToStructural(environmentConfigs)
	if err != nil {
		allErrs = append(allErrs, field.Invalid(
			basePath.Child("environmentConfigs"),
			omitValue,
			fmt.Sprintf("failed to parse environmentConfigs schema: %v", err)))
	}

	return parametersSchema, envConfigsSchema, allErrs
}

// ExtractSchemasStrict extracts structural schemas and returns an error if either section fails
// to resolve or contains invalid negative schema bounds.
// Used by update webhooks inside the lazy estimateOld closure so malformed previous schemas
// fail closed instead of clamping negative bounds to unbounded (0) and inflating the old budget.
func ExtractSchemasStrict(
	parameters *v1alpha1.SchemaSection,
	environmentConfigs *v1alpha1.SchemaSection,
) (*apiextschema.Structural, *apiextschema.Structural, error) {
	parametersSchema, parametersProps, err := schema.ResolveSectionToBundle(parameters)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to resolve previous parameters schema: %w", err)
	}
	if boundErrs := validateNonNegativeSchemaBounds(parametersProps, field.NewPath("parameters")); len(boundErrs) > 0 {
		return nil, nil, fmt.Errorf("failed to resolve previous parameters schema: %w", boundErrs.ToAggregate())
	}

	envConfigsSchema, envConfigsProps, err := schema.ResolveSectionToBundle(environmentConfigs)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to resolve previous environmentConfigs schema: %w", err)
	}
	if boundErrs := validateNonNegativeSchemaBounds(envConfigsProps, field.NewPath("environmentConfigs")); len(boundErrs) > 0 {
		return nil, nil, fmt.Errorf("failed to resolve previous environmentConfigs schema: %w", boundErrs.ToAggregate())
	}

	return parametersSchema, envConfigsSchema, nil
}

// ExtractAndValidateSchemas extracts structural schemas and validates openAPIV3Schema fields
// in a single pass per section (resolving $ref/$defs and stripping vendor extensions once).
func ExtractAndValidateSchemas(
	parameters *v1alpha1.SchemaSection,
	environmentConfigs *v1alpha1.SchemaSection,
	basePath *field.Path,
) (*apiextschema.Structural, *apiextschema.Structural, field.ErrorList) {
	allErrs := field.ErrorList{}

	paramStructural, paramErrs := extractAndValidateSection(
		parameters, basePath.Child("parameters"), "parameters",
	)
	allErrs = append(allErrs, paramErrs...)

	envStructural, envErrs := extractAndValidateSection(
		environmentConfigs, basePath.Child("environmentConfigs"), "environmentConfigs",
	)
	allErrs = append(allErrs, envErrs...)

	return paramStructural, envStructural, allErrs
}

// extractAndValidateSection resolves $ref/$defs once, performs strict JSONSchemaProps field
// and non-negative bound checks (including inside items/additionalProperties/not), and builds
// the Kubernetes Structural schema from the same resolved payload.
func extractAndValidateSection(
	section *v1alpha1.SchemaSection,
	fieldPath *field.Path,
	sectionName string,
) (*apiextschema.Structural, field.ErrorList) {
	if section == nil || section.OpenAPIV3Schema == nil || len(section.OpenAPIV3Schema.Raw) == 0 {
		return nil, nil
	}

	var rawSchema map[string]any
	if err := json.Unmarshal(section.OpenAPIV3Schema.Raw, &rawSchema); err != nil {
		return nil, field.ErrorList{field.Invalid(
			fieldPath,
			omitValue,
			fmt.Sprintf("failed to parse %s schema: failed to parse schema: %v", sectionName, err),
		)}
	}
	// JSON literal "null" unmarshals to a nil map; treat it identically to an omitted schema.
	if rawSchema == nil {
		return nil, nil
	}

	resolved, err := schema.ResolveRefs(rawSchema)
	if err != nil {
		return nil, field.ErrorList{field.Invalid(
			fieldPath,
			omitValue,
			fmt.Sprintf("failed to parse %s schema: failed to resolve $ref: %v", sectionName, err),
		)}
	}

	stripped := schema.StripVendorExtensions(resolved)
	data, err := json.Marshal(stripped)
	if err != nil {
		return nil, field.ErrorList{field.Invalid(
			fieldPath,
			omitValue,
			fmt.Sprintf("failed to parse %s schema: failed to marshal schema: %v", sectionName, err),
		)}
	}

	v1Schema, errs, parseErr := decodeAndValidateSchemaProps(stripped, data, fieldPath)
	if parseErr != nil {
		errs = append(errs, field.Invalid(
			fieldPath,
			omitValue,
			fmt.Sprintf("failed to parse %s schema: failed to unmarshal schema to JSONSchemaProps: %v", sectionName, parseErr),
		))
		return nil, errs
	}

	internalSchema := new(apiext.JSONSchemaProps)
	if err := extv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(v1Schema, internalSchema, nil); err != nil {
		errs = append(errs, field.Invalid(
			fieldPath,
			omitValue,
			fmt.Sprintf("failed to parse %s schema: failed to convert schema to internal type: %v", sectionName, err),
		))
		return nil, errs
	}

	structural, err := apiextschema.NewStructural(internalSchema)
	if err != nil {
		errs = append(errs, field.Invalid(
			fieldPath,
			omitValue,
			fmt.Sprintf("failed to parse %s schema: failed to build structural schema: %v", sectionName, err),
		))
		return nil, errs
	}

	return structural, errs
}

// decodeAndValidateSchemaProps checks unknown schema keywords recursively across all nested
// subschemas (including items and additionalProperties, whose custom UnmarshalJSON methods in
// k8s apiextensions bypass json.Decoder.DisallowUnknownFields), decodes into JSONSchemaProps,
// and validates non-negative bounds everywhere including under "not".
func decodeAndValidateSchemaProps(
	stripped map[string]any,
	data []byte,
	fieldPath *field.Path,
) (*extv1.JSONSchemaProps, field.ErrorList, error) {
	errs := validateKnownSchemaFields(stripped, fieldPath)

	v1Schema := new(extv1.JSONSchemaProps)
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if strictErr := decoder.Decode(v1Schema); strictErr != nil {
		if len(errs) == 0 {
			errs = append(errs, field.Invalid(
				fieldPath,
				omitValue,
				fmt.Sprintf("openAPIV3Schema contains unknown or invalid fields: %v", strictErr),
			))
		}
		// Fall back to lenient decode so callers still receive a Structural schema
		// (and negative-bound errors) when only an unknown field was rejected.
		v1Schema = new(extv1.JSONSchemaProps)
		if err := json.Unmarshal(data, v1Schema); err != nil {
			return nil, errs, err
		}
	}

	errs = append(errs, validateNonNegativeSchemaBounds(v1Schema, fieldPath)...)
	return v1Schema, errs, nil
}

// ValidateOpenAPIV3SchemaFields performs strict field validation on an openAPIV3Schema.
// It rejects unknown fields (e.g., "types" instead of "type") and negative bounds at any depth.
func ValidateOpenAPIV3SchemaFields(section *v1alpha1.SchemaSection, fieldPath *field.Path) field.ErrorList {
	if section == nil || section.OpenAPIV3Schema == nil || len(section.OpenAPIV3Schema.Raw) == 0 {
		return nil
	}

	var rawSchema map[string]any
	if err := json.Unmarshal(section.OpenAPIV3Schema.Raw, &rawSchema); err != nil {
		return nil
	}
	if rawSchema == nil {
		return nil
	}

	resolved, err := schema.ResolveRefs(rawSchema)
	if err != nil {
		return nil
	}

	stripped := schema.StripVendorExtensions(resolved)
	data, err := json.Marshal(stripped)
	if err != nil {
		return nil
	}

	_, errs, _ := decodeAndValidateSchemaProps(stripped, data, fieldPath)
	return errs
}

func validateKnownSchemaFields(raw map[string]any, path *field.Path) field.ErrorList {
	if len(raw) == 0 {
		return nil
	}
	var errs field.ErrorList
	keys := make([]string, 0, len(raw))
	for k := range raw {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	for _, k := range keys {
		if !validJSONSchemaPropsKeys[k] {
			errs = append(errs, field.Invalid(
				path,
				omitValue,
				fmt.Sprintf("openAPIV3Schema contains unknown or invalid fields: json: unknown field %q", k),
			))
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
						errs = append(errs, validateKnownSchemaFields(sub, path.Child(k, pn))...)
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
						errs = append(errs, validateKnownSchemaFields(sub, path.Child(k, dn))...)
					}
				}
			}
		case "items":
			switch it := v.(type) {
			case map[string]any:
				errs = append(errs, validateKnownSchemaFields(it, path.Child("items"))...)
			case []any:
				for i, elem := range it {
					if sub, ok := elem.(map[string]any); ok {
						errs = append(errs, validateKnownSchemaFields(sub, path.Child("items").Index(i))...)
					}
				}
			}
		case "additionalProperties", "additionalItems", "not":
			if sub, ok := v.(map[string]any); ok {
				errs = append(errs, validateKnownSchemaFields(sub, path.Child(k))...)
			}
		case "allOf", "oneOf", "anyOf":
			if arr, ok := v.([]any); ok {
				for i, elem := range arr {
					if sub, ok := elem.(map[string]any); ok {
						errs = append(errs, validateKnownSchemaFields(sub, path.Child(k).Index(i))...)
					}
				}
			}
		}
	}
	return errs
}

func validateNonNegativeSchemaBounds(p *extv1.JSONSchemaProps, path *field.Path) field.ErrorList {
	if p == nil {
		return nil
	}
	var errs field.ErrorList
	check := func(val *int64, keyword string) {
		if val != nil && *val < 0 {
			errs = append(errs, field.Invalid(path, *val, fmt.Sprintf("%s must be non-negative", keyword)))
		}
	}
	check(p.MaxItems, "maxItems")
	check(p.MinItems, "minItems")
	check(p.MaxProperties, "maxProperties")
	check(p.MinProperties, "minProperties")
	check(p.MaxLength, "maxLength")
	check(p.MinLength, "minLength")

	for name, prop := range p.Properties {
		propCopy := prop
		errs = append(errs, validateNonNegativeSchemaBounds(&propCopy, path.Child("properties", name))...)
	}
	for name, prop := range p.PatternProperties {
		propCopy := prop
		errs = append(errs, validateNonNegativeSchemaBounds(&propCopy, path.Child("patternProperties", name))...)
	}
	for name, prop := range p.Definitions {
		propCopy := prop
		errs = append(errs, validateNonNegativeSchemaBounds(&propCopy, path.Child("definitions", name))...)
	}
	for name, dep := range p.Dependencies {
		if dep.Schema != nil {
			errs = append(errs, validateNonNegativeSchemaBounds(dep.Schema, path.Child("dependencies", name))...)
		}
	}
	if p.Items != nil {
		errs = append(errs, validateNonNegativeSchemaBounds(p.Items.Schema, path.Child("items"))...)
		for i := range p.Items.JSONSchemas {
			errs = append(errs, validateNonNegativeSchemaBounds(&p.Items.JSONSchemas[i], path.Child("items").Index(i))...)
		}
	}
	if p.AdditionalItems != nil && p.AdditionalItems.Schema != nil {
		errs = append(errs, validateNonNegativeSchemaBounds(p.AdditionalItems.Schema, path.Child("additionalItems"))...)
	}
	if p.AdditionalProperties != nil && p.AdditionalProperties.Schema != nil {
		errs = append(errs, validateNonNegativeSchemaBounds(p.AdditionalProperties.Schema, path.Child("additionalProperties"))...)
	}
	if p.Not != nil {
		errs = append(errs, validateNonNegativeSchemaBounds(p.Not, path.Child("not"))...)
	}
	for i := range p.AllOf {
		errs = append(errs, validateNonNegativeSchemaBounds(&p.AllOf[i], path.Child("allOf").Index(i))...)
	}
	for i := range p.OneOf {
		errs = append(errs, validateNonNegativeSchemaBounds(&p.OneOf[i], path.Child("oneOf").Index(i))...)
	}
	for i := range p.AnyOf {
		errs = append(errs, validateNonNegativeSchemaBounds(&p.AnyOf[i], path.Child("anyOf").Index(i))...)
	}
	return errs
}
