// Copyright 2025 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

// Package schemautil extracts and converts OpenAPI structural schemas into bounded CEL DeclTypes.
package schemautil

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	extv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/openchoreo/openchoreo/api/v1alpha1"
	"github.com/openchoreo/openchoreo/internal/limits"
	"github.com/openchoreo/openchoreo/internal/schema"
)

// omitValue is used to omit the value from field.Invalid error messages
var omitValue = field.OmitValueType{}

// ExtractStructuralSchemas extracts and builds structural schemas from SchemaSection inputs.
// Returns parameters schema, environmentConfigs schema, and any validation errors.
func ExtractStructuralSchemas(
	parameters *v1alpha1.SchemaSection,
	environmentConfigs *v1alpha1.SchemaSection,
	basePath *field.Path,
) (*apiextschema.Structural, *apiextschema.Structural, field.ErrorList) {
	allErrs := field.ErrorList{}

	parametersSchema, err := schema.ResolveSectionToStructural(parameters, limits.DefaultSchemaDefaults())
	if err != nil {
		allErrs = append(allErrs, field.Invalid(
			basePath.Child("parameters"),
			omitValue,
			fmt.Sprintf("failed to parse parameters schema: %v", err)))
	}

	envConfigsSchema, err := schema.ResolveSectionToStructural(environmentConfigs, limits.DefaultSchemaDefaults())
	if err != nil {
		allErrs = append(allErrs, field.Invalid(
			basePath.Child("environmentConfigs"),
			omitValue,
			fmt.Sprintf("failed to parse environmentConfigs schema: %v", err)))
	}

	return parametersSchema, envConfigsSchema, allErrs
}

// ExtractSchemasStrict extracts structural schemas and returns an error if either section fails to resolve.
// Used by update webhooks inside the lazy estimateOld closure so schema failures fail closed.
// Only parameters receives cfg (schemaDefaults); environmentConfigs is not enforced by release webhooks
// and always uses limits.DefaultSchemaDefaults() (disabled) so static assumptions match admission enforcement.
func ExtractSchemasStrict(
	parameters *v1alpha1.SchemaSection,
	environmentConfigs *v1alpha1.SchemaSection,
	cfg limits.SchemaDefaults,
) (*apiextschema.Structural, *apiextschema.Structural, error) {
	parametersSchema, err := schema.ResolveSectionToStructural(parameters, cfg)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to resolve previous parameters schema: %w", err)
	}
	envConfigsSchema, err := schema.ResolveSectionToStructural(environmentConfigs, limits.DefaultSchemaDefaults())
	if err != nil {
		return nil, nil, fmt.Errorf("failed to resolve previous environmentConfigs schema: %w", err)
	}
	return parametersSchema, envConfigsSchema, nil
}

// ExtractAndValidateSchemas extracts structural schemas, validates openAPIV3Schema fields,
// and collects at most one aggregated admission warning for injected default bounds.
// Only parameters receives cfg (schemaDefaults); environmentConfigs is not enforced by release webhooks
// and always uses limits.DefaultSchemaDefaults() (disabled) so static assumptions match admission enforcement.
func ExtractAndValidateSchemas(
	parameters *v1alpha1.SchemaSection,
	environmentConfigs *v1alpha1.SchemaSection,
	basePath *field.Path,
	cfg limits.SchemaDefaults,
) (*apiextschema.Structural, *apiextschema.Structural, admission.Warnings, field.ErrorList) {
	paramStructural, appliedMsgs, allErrs := extractBoundedSection(parameters, basePath.Child("parameters"), "parameters", cfg)
	envStructural, envMsgs, envErrs := extractBoundedSection(environmentConfigs, basePath.Child("environmentConfigs"), "environmentConfigs", limits.DefaultSchemaDefaults())

	appliedMsgs = append(appliedMsgs, envMsgs...)
	allErrs = append(allErrs, envErrs...)
	allErrs = append(allErrs, ValidateOpenAPIV3SchemaFields(parameters, basePath.Child("parameters"))...)
	allErrs = append(allErrs, ValidateOpenAPIV3SchemaFields(environmentConfigs, basePath.Child("environmentConfigs"))...)

	return paramStructural, envStructural, aggregateBoundWarnings(appliedMsgs), allErrs
}

func extractBoundedSection(
	section *v1alpha1.SchemaSection,
	sectionPath *field.Path,
	label string,
	cfg limits.SchemaDefaults,
) (*apiextschema.Structural, []string, field.ErrorList) {
	if section == nil || section.OpenAPIV3Schema == nil || len(section.OpenAPIV3Schema.Raw) == 0 {
		return nil, nil, nil
	}
	eff, err := schema.NewBoundedSection(section, cfg)
	if err != nil {
		return nil, nil, field.ErrorList{field.Invalid(
			sectionPath, omitValue, fmt.Sprintf("failed to parse %s schema: %v", label, err))}
	}
	if eff == nil {
		return nil, nil, nil
	}
	st, err := eff.Structural()
	var errs field.ErrorList
	if err != nil {
		errs = field.ErrorList{field.Invalid(
			sectionPath, omitValue, fmt.Sprintf("failed to parse %s schema: %v", label, err))}
	}
	secStr := sectionPath.String()
	applied := eff.Applied()
	msgs := make([]string, 0, len(applied))
	for _, b := range applied {
		msgs = append(msgs, b.WarningMessage(secStr))
	}
	return st, msgs, errs
}

const maxBoundWarningBytes = 240

func aggregateBoundWarnings(msgs []string) admission.Warnings {
	if len(msgs) == 0 {
		return nil
	}
	if len(msgs) == 1 {
		return admission.Warnings{
			truncateWarningUTF8(fmt.Sprintf("schema field using platform default: %s", msgs[0]), maxBoundWarningBytes),
		}
	}
	const maxSamples = 3
	limit := min(maxSamples, len(msgs))
	for count := limit; count >= 1; count-- {
		candidate := formatBoundWarning(msgs, count)
		if len(candidate) <= maxBoundWarningBytes {
			return admission.Warnings{candidate}
		}
	}
	return admission.Warnings{truncateWarningUTF8(formatBoundWarning(msgs, 1), maxBoundWarningBytes)}
}

func formatBoundWarning(msgs []string, shown int) string {
	if shown >= len(msgs) {
		return fmt.Sprintf("%d schema fields using platform defaults: %s", len(msgs), strings.Join(msgs, ", "))
	}
	return fmt.Sprintf("%d schema fields using platform defaults: %s (+%d more)",
		len(msgs), strings.Join(msgs[:shown], ", "), len(msgs)-shown)
}

func truncateWarningUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	n := maxBytes - 3
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "..."
}

// ValidateOpenAPIV3SchemaFields performs strict field validation on an openAPIV3Schema.
// It rejects unknown fields (e.g., "types" instead of "type") by resolving $ref/$defs,
// stripping vendor extensions (x-*), and then strict-decoding into JSONSchemaProps.
func ValidateOpenAPIV3SchemaFields(section *v1alpha1.SchemaSection, fieldPath *field.Path) field.ErrorList {
	if section == nil || section.OpenAPIV3Schema == nil || len(section.OpenAPIV3Schema.Raw) == 0 {
		return nil
	}

	var rawSchema map[string]any
	if err := json.Unmarshal(section.OpenAPIV3Schema.Raw, &rawSchema); err != nil {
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

	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()

	var props extv1.JSONSchemaProps
	if err := decoder.Decode(&props); err != nil {
		return field.ErrorList{field.Invalid(
			fieldPath,
			omitValue,
			fmt.Sprintf("openAPIV3Schema contains unknown or invalid fields: %v", err),
		)}
	}

	return nil
}
