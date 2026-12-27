// Copyright 2025 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

// Package schemautil extracts and converts OpenAPI structural schemas into bounded CEL DeclTypes.
package schemautil

import (
	"fmt"
	"strings"
	"unicode/utf8"

	apiextschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/openriti-platform/openriti/api/v1alpha1"
	"github.com/openriti-platform/openriti/internal/limits"
	"github.com/openriti-platform/openriti/internal/schema"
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
	disabled := limits.DefaultSchemaDefaults()

	parametersSchema, err := schema.ResolveSectionToStructural(parameters, disabled)
	if err != nil {
		allErrs = append(allErrs, field.Invalid(basePath.Child("parameters"), omitValue,
			fmt.Sprintf("failed to parse parameters schema: %v", err)))
	}

	envConfigsSchema, err := schema.ResolveSectionToStructural(environmentConfigs, disabled)
	if err != nil {
		allErrs = append(allErrs, field.Invalid(basePath.Child("environmentConfigs"), omitValue,
			fmt.Sprintf("failed to parse environmentConfigs schema: %v", err)))
	}

	return parametersSchema, envConfigsSchema, allErrs
}

// ExtractSchemasStrict extracts structural schemas and returns an error if either section fails
// to resolve or contains invalid negative schema bounds.
// Used by update webhooks inside the lazy estimateOld closure so malformed previous schemas
// fail closed instead of clamping negative bounds to unbounded (0) and inflating the old budget.
// Only parameters receives cfg (schemaDefaults); environmentConfigs is not enforced by release webhooks
// and always uses limits.DefaultSchemaDefaults() (disabled) so static assumptions match admission enforcement.
func ExtractSchemasStrict(
	parameters *v1alpha1.SchemaSection,
	environmentConfigs *v1alpha1.SchemaSection,
	cfg limits.SchemaDefaults,
) (*apiextschema.Structural, *apiextschema.Structural, error) {
	parametersSchema, err := extractStrictBoundedSection(parameters, "parameters", cfg)
	if err != nil {
		return nil, nil, err
	}
	envConfigsSchema, err := extractStrictBoundedSection(environmentConfigs, "environmentConfigs", limits.DefaultSchemaDefaults())
	if err != nil {
		return nil, nil, err
	}
	return parametersSchema, envConfigsSchema, nil
}

func extractStrictBoundedSection(
	section *v1alpha1.SchemaSection,
	label string,
	cfg limits.SchemaDefaults,
) (*apiextschema.Structural, error) {
	eff, err := schema.NewBoundedSection(section, cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve previous %s schema: %w", label, err)
	}
	if eff == nil {
		return nil, nil
	}
	if err := eff.ValidateNonNegativeBounds(); err != nil {
		return nil, fmt.Errorf("failed to resolve previous %s schema: %w", label, err)
	}
	st, err := eff.Structural()
	if err != nil {
		return nil, fmt.Errorf("failed to resolve previous %s schema: %w", label, err)
	}
	return st, nil
}

// ExtractAndValidateSchemas extracts structural schemas, validates openAPIV3Schema fields,
// and collects at most one aggregated admission warning for injected default bounds.
//
// Only parameters receives cfg (schemaDefaults). environmentConfigs always uses
// limits.DefaultSchemaDefaults() (disabled) because:
//  1. ReleaseBinding does not embed the environmentConfigs schema (its validating webhook is
//     a no-op and avoids cross-resource lookups to ComponentRelease), so no admission webhook
//     enforces injected defaults on environmentConfigs payloads.
//  2. Rendering pipelines never inject schemaDefaults during reconciliation so enabling the
//     flag cannot retroactively break already-deployed ReleaseBindings.
//
// Static cost estimation therefore must not assume injected defaults on environmentConfigs.
func ExtractAndValidateSchemas(
	parameters *v1alpha1.SchemaSection,
	environmentConfigs *v1alpha1.SchemaSection,
	basePath *field.Path,
	cfg limits.SchemaDefaults,
) (*apiextschema.Structural, *apiextschema.Structural, admission.Warnings, field.ErrorList) {
	paramStructural, appliedMsgs, allErrs := extractBoundedSection(parameters, basePath.Child("parameters"), "parameters", cfg)
	envStructural, _, envErrs := extractBoundedSection(environmentConfigs, basePath.Child("environmentConfigs"), "environmentConfigs", limits.DefaultSchemaDefaults())

	allErrs = append(allErrs, envErrs...)
	return paramStructural, envStructural, aggregateBoundWarnings(appliedMsgs), allErrs
}

func extractBoundedSection(
	section *v1alpha1.SchemaSection,
	sectionPath *field.Path,
	label string,
	cfg limits.SchemaDefaults,
) (*apiextschema.Structural, []string, field.ErrorList) {
	eff, err := schema.NewBoundedSection(section, cfg)
	if err != nil {
		return nil, nil, field.ErrorList{field.Invalid(
			sectionPath, omitValue, fmt.Sprintf("failed to parse %s schema: %v", label, err))}
	}
	if eff == nil {
		return nil, nil, nil
	}
	var errs field.ErrorList
	st, err := eff.Structural()
	if err != nil {
		errs = append(errs, field.Invalid(
			sectionPath, omitValue, fmt.Sprintf("failed to parse %s schema: %v", label, err)))
	}
	if err := eff.ValidateStrictFields(); err != nil {
		errs = append(errs, field.Invalid(
			sectionPath, omitValue, fmt.Sprintf("openAPIV3Schema contains unknown or invalid fields: %v", err)))
	}
	secStr := sectionPath.String()
	applied := eff.Applied()
	msgs := make([]string, 0, len(applied))
	for _, b := range applied {
		msgs = append(msgs, b.WarningMessage(secStr))
	}
	return st, msgs, errs
}

// Kubernetes caps each admission Warning header at 256 bytes (4 KiB total across all headers).
// Keep bound warnings to a single line within 240 bytes so they stay readable in kubectl and
// preserve the remaining 4 KiB header budget for CEL cost diagnostics.
const maxBoundWarningBytes = 240

func aggregateBoundWarnings(msgs []string) admission.Warnings {
	if len(msgs) == 0 {
		return nil
	}
	sanitized := make([]string, len(msgs))
	for i, m := range msgs {
		sanitized[i] = sanitizeWarningText(m)
	}
	if len(sanitized) == 1 {
		return admission.Warnings{
			truncateWarningUTF8(fmt.Sprintf("schema field using platform default: %s", sanitized[0]), maxBoundWarningBytes),
		}
	}
	// Show at most 3 sample fields (~40-60 bytes each plus ~50 bytes of prefix/suffix),
	// which is the practical max that fits within maxBoundWarningBytes; step down if needed.
	const maxSamples = 3
	limit := min(maxSamples, len(sanitized))
	for count := limit; count >= 1; count-- {
		candidate := formatBoundWarning(sanitized, count)
		if len(candidate) <= maxBoundWarningBytes {
			return admission.Warnings{candidate}
		}
	}
	return admission.Warnings{truncateWarningUTF8(formatBoundWarning(sanitized, 1), maxBoundWarningBytes)}
}

// sanitizeWarningText strips ASCII control characters and invalid UTF-8 sequences so every
// emitted Kubernetes admission Warning header satisfies RFC 7234 / k8snet.NewWarningHeader.
func sanitizeWarningText(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r == utf8.RuneError || r < 0x20 || r == 0x7f {
			b.WriteByte(' ')
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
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
// It rejects unknown fields (e.g., "types" instead of "type") and fails closed on
// unmarshal, $ref resolution, or marshal errors.
func ValidateOpenAPIV3SchemaFields(section *v1alpha1.SchemaSection, fieldPath *field.Path) field.ErrorList {
	eff, err := schema.NewBoundedSection(section, limits.DefaultSchemaDefaults())
	if err != nil {
		return field.ErrorList{field.Invalid(fieldPath, omitValue, fmt.Sprintf("failed to parse schema: %v", err))}
	}
	if eff == nil {
		return nil
	}
	if err := eff.ValidateStrictFields(); err != nil {
		return field.ErrorList{field.Invalid(fieldPath, omitValue, fmt.Sprintf("openAPIV3Schema contains unknown or invalid fields: %v", err))}
	}
	return nil
}
