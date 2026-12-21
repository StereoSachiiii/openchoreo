// Copyright 2025 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package schemautil

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"

	"github.com/openchoreo/openchoreo/api/v1alpha1"
	"github.com/openchoreo/openchoreo/internal/limits"
)

func TestExtractStructuralSchemas_ValidSchemas(t *testing.T) {
	params := &v1alpha1.SchemaSection{
		OpenAPIV3Schema: &runtime.RawExtension{
			Raw: []byte(`{"type":"object","properties":{"replicas":{"type":"integer","default":1},"name":{"type":"string"}},"required":["name"]}`),
		},
	}
	envConfigs := &v1alpha1.SchemaSection{
		OpenAPIV3Schema: &runtime.RawExtension{
			Raw: []byte(`{"type":"object","properties":{"environment":{"type":"string","default":"dev"}}}`),
		},
	}

	basePath := field.NewPath("spec")
	paramsSchema, envSchema, errs := ExtractStructuralSchemas(params, envConfigs, basePath)

	if len(errs) != 0 {
		t.Fatalf("expected no errors, got %v", errs)
	}
	if paramsSchema == nil {
		t.Fatal("expected parameters schema to be non-nil")
	}
	if envSchema == nil {
		t.Fatal("expected environmentConfigs schema to be non-nil")
	}

	// Verify parameters schema has the expected properties
	if _, ok := paramsSchema.Properties["replicas"]; !ok {
		t.Error("expected replicas property in parameters schema")
	}
	if _, ok := paramsSchema.Properties["name"]; !ok {
		t.Error("expected name property in parameters schema")
	}

	// Verify environmentConfigs schema has the expected properties
	if _, ok := envSchema.Properties["environment"]; !ok {
		t.Error("expected environment property in environmentConfigs schema")
	}
}

func TestExtractStructuralSchemas_WithTypes(t *testing.T) {
	params := &v1alpha1.SchemaSection{
		OpenAPIV3Schema: &runtime.RawExtension{
			Raw: []byte(`{"type":"object","properties":{"ports":{"type":"array","items":{"type":"object","properties":{"containerPort":{"type":"integer"},"protocol":{"type":"string","default":"TCP"}},"required":["containerPort"]}}},"required":["ports"]}`),
		},
	}

	basePath := field.NewPath("spec")
	paramsSchema, envSchema, errs := ExtractStructuralSchemas(params, nil, basePath)

	if len(errs) != 0 {
		t.Fatalf("expected no errors, got %v", errs)
	}
	if paramsSchema == nil {
		t.Fatal("expected parameters schema to be non-nil")
	}
	if envSchema != nil {
		t.Fatal("expected environmentConfigs schema to be nil when not provided")
	}

	// Verify ports array property exists
	if _, ok := paramsSchema.Properties["ports"]; !ok {
		t.Error("expected ports property in parameters schema")
	}
}

func TestExtractStructuralSchemas_EmptySchemas(t *testing.T) {
	basePath := field.NewPath("spec")
	paramsSchema, envSchema, errs := ExtractStructuralSchemas(nil, nil, basePath)

	if len(errs) != 0 {
		t.Fatalf("expected no errors, got %v", errs)
	}
	if paramsSchema != nil {
		t.Fatal("expected parameters schema to be nil when not provided")
	}
	if envSchema != nil {
		t.Fatal("expected environmentConfigs schema to be nil when not provided")
	}
}

func TestExtractStructuralSchemas_InvalidYAML(t *testing.T) {
	tests := []struct {
		name       string
		parameters *v1alpha1.SchemaSection
		envConfigs *v1alpha1.SchemaSection
		wantPath   string
	}{
		{
			name: "invalid parameters YAML",
			parameters: &v1alpha1.SchemaSection{
				OpenAPIV3Schema: &runtime.RawExtension{
					Raw: []byte(`{invalid yaml`),
				},
			},
			wantPath: "spec.parameters",
		},
		{
			name: "invalid environmentConfigs YAML",
			envConfigs: &v1alpha1.SchemaSection{
				OpenAPIV3Schema: &runtime.RawExtension{
					Raw: []byte(`{invalid yaml`),
				},
			},
			wantPath: "spec.environmentConfigs",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			basePath := field.NewPath("spec")
			_, _, errs := ExtractStructuralSchemas(tc.parameters, tc.envConfigs, basePath)

			if len(errs) == 0 {
				t.Fatal("expected errors for invalid YAML")
			}
			if errs[0].Field != tc.wantPath {
				t.Errorf("expected error path %q, got %q", tc.wantPath, errs[0].Field)
			}
		})
	}
}

func TestExtractSchemasStrict(t *testing.T) {
	valid := &v1alpha1.SchemaSection{
		OpenAPIV3Schema: &runtime.RawExtension{
			Raw: []byte(`{"type":"object","properties":{"tags":{"type":"array","items":{"type":"string"}}}}`),
		},
	}
	invalid := &v1alpha1.SchemaSection{
		OpenAPIV3Schema: &runtime.RawExtension{Raw: []byte(`{invalid json`)},
	}

	sd := limits.SchemaDefaults{Enabled: true, MaxItems: 50, MaxProperties: 50, MaxLength: 256}
	paramSt, envSt, err := ExtractSchemasStrict(valid, valid, sd)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if paramSt == nil || envSt == nil {
		t.Fatal("expected both structural schemas")
	}
	if got := paramSt.Properties["tags"].ValueValidation.MaxItems; got == nil || *got != 50 {
		t.Fatalf("expected injected maxItems=50, got %v", got)
	}

	if _, _, err := ExtractSchemasStrict(invalid, valid, sd); err == nil {
		t.Fatal("expected error for invalid parameters schema")
	}
	if _, _, err := ExtractSchemasStrict(valid, invalid, sd); err == nil {
		t.Fatal("expected error for invalid environmentConfigs schema")
	}
}

func TestAggregateBoundWarnings(t *testing.T) {
	if got := aggregateBoundWarnings(nil); got != nil {
		t.Fatalf("expected nil for empty input, got %v", got)
	}
	if got := aggregateBoundWarnings([]string{"a"}); len(got) != 1 || got[0] != "schema field using platform default: a" {
		t.Fatalf("unexpected single warning: %v", got)
	}
	if got := aggregateBoundWarnings([]string{"a", "b", "c"}); len(got) != 1 || got[0] != "3 schema fields using platform defaults: a, b, c" {
		t.Fatalf("unexpected 3-item warning: %v", got)
	}
	if got := aggregateBoundWarnings([]string{"a", "b", "c", "d", "e"}); len(got) != 1 || !strings.Contains(got[0], "(+2 more)") {
		t.Fatalf("unexpected truncated warning: %v", got)
	}

	// Long YAML paths must stay within kube-apiserver's 256-byte per-warning limit (capped at 240 B).
	longPaths := []string{
		"spec.parameters.openAPIV3Schema.properties.service.properties.endpoints.items.properties.host (maxLength=32,768)",
		"spec.parameters.openAPIV3Schema.properties.service.properties.endpoints.items.properties.path (maxLength=32,768)",
		"spec.parameters.openAPIV3Schema.properties.service.properties.endpoints.items.properties.tags (maxItems=500)",
	}
	gotLong := aggregateBoundWarnings(longPaths)
	if len(gotLong) != 1 || len(gotLong[0]) > maxBoundWarningBytes {
		t.Fatalf("expected single warning <= %d bytes, got len=%d: %q", maxBoundWarningBytes, len(gotLong[0]), gotLong[0])
	}
	if !strings.Contains(gotLong[0], "(+2 more)") {
		t.Fatalf("expected (+2 more) when only 1 of 3 long paths fits, got %q", gotLong[0])
	}

	// Single overlong path with multi-byte UTF-8 must truncate cleanly within 240 bytes.
	hugePath := "spec.parameters.openAPIV3Schema.properties." + strings.Repeat("é", 150) + " (maxLength=32,768)"
	gotHuge := aggregateBoundWarnings([]string{hugePath})
	if len(gotHuge) != 1 || len(gotHuge[0]) > maxBoundWarningBytes || !strings.HasSuffix(gotHuge[0], "...") {
		t.Fatalf("expected truncated warning <= %d bytes, got len=%d: %q", maxBoundWarningBytes, len(gotHuge[0]), gotHuge[0])
	}
}

func TestExtractSchemasStrict_MatchesExtractAndValidateSchemasDeclType(t *testing.T) {
	params := &v1alpha1.SchemaSection{
		OpenAPIV3Schema: &runtime.RawExtension{
			Raw: []byte(`{"type":"object","properties":{"hosts":{"type":"array","maxItems":25,"items":{"type":"string","maxLength":128}},"labels":{"type":"object","additionalProperties":{"type":"string"}}}}`),
		},
	}
	envCfg := &v1alpha1.SchemaSection{
		OpenAPIV3Schema: &runtime.RawExtension{
			Raw: []byte(`{"type":"object","properties":{"replicas":{"type":"integer"}}}`),
		},
	}

	enabledSD := limits.DefaultSchemaDefaults()
	enabledSD.Enabled = true
	for _, cfg := range []limits.SchemaDefaults{limits.DefaultSchemaDefaults(), enabledSD} {
		valParam, valEnv, _, errs := ExtractAndValidateSchemas(params, envCfg, field.NewPath("spec"), cfg)
		if len(errs) > 0 {
			t.Fatalf("unexpected validation errors (enabled=%v): %v", cfg.Enabled, errs)
		}
		strictParam, strictEnv, err := ExtractSchemasStrict(params, envCfg, cfg)
		if err != nil {
			t.Fatalf("unexpected strict extraction error (enabled=%v): %v", cfg.Enabled, err)
		}

		dtValParam := SchemaToDeclType(valParam, "parameters")
		dtStrictParam := SchemaToDeclType(strictParam, "parameters")
		if dtValParam == nil || dtStrictParam == nil {
			t.Fatalf("expected non-nil parameter DeclTypes")
		}
		if dtValParam.Fields["hosts"].Type.MaxElements != dtStrictParam.Fields["hosts"].Type.MaxElements {
			t.Fatalf("hosts MaxElements mismatch: validate=%d strict=%d",
				dtValParam.Fields["hosts"].Type.MaxElements, dtStrictParam.Fields["hosts"].Type.MaxElements)
		}
		if dtValParam.Fields["hosts"].Type.ElemType.MaxElements != dtStrictParam.Fields["hosts"].Type.ElemType.MaxElements {
			t.Fatalf("hosts[] MaxElements mismatch: validate=%d strict=%d",
				dtValParam.Fields["hosts"].Type.ElemType.MaxElements, dtStrictParam.Fields["hosts"].Type.ElemType.MaxElements)
		}
		if dtValParam.Fields["labels"].Type.MaxElements != dtStrictParam.Fields["labels"].Type.MaxElements {
			t.Fatalf("labels MaxElements mismatch: validate=%d strict=%d",
				dtValParam.Fields["labels"].Type.MaxElements, dtStrictParam.Fields["labels"].Type.MaxElements)
		}

		dtValEnv := SchemaToDeclType(valEnv, "environmentConfigs")
		dtStrictEnv := SchemaToDeclType(strictEnv, "environmentConfigs")
		if (dtValEnv == nil) != (dtStrictEnv == nil) || len(dtValEnv.Fields) != len(dtStrictEnv.Fields) {
			t.Fatalf("environmentConfigs DeclType mismatch: validate=%+v strict=%+v", dtValEnv, dtStrictEnv)
		}
	}
}
