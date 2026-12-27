// Copyright 2025 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package schemautil

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"

	"github.com/openriti-platform/openriti/api/v1alpha1"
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

func TestExtractAndValidateSchemas_SinglePassChecks(t *testing.T) {
	basePath := field.NewPath("spec")

	t.Run("valid schema with $defs and vendor extensions", func(t *testing.T) {
		params := &v1alpha1.SchemaSection{
			OpenAPIV3Schema: &runtime.RawExtension{
				Raw: []byte(`{
					"type": "object",
					"$defs": {
						"Port": {"type": "integer", "x-openriti-ui": "port"}
					},
					"properties": {
						"port": {"$ref": "#/$defs/Port"}
					}
				}`),
			},
		}
		paramSchema, envSchema, errs := ExtractAndValidateSchemas(params, nil, basePath)
		if len(errs) != 0 {
			t.Fatalf("expected no errors, got %v", errs)
		}
		if paramSchema == nil || envSchema != nil {
			t.Fatalf("unexpected schemas: param=%v env=%v", paramSchema, envSchema)
		}
		if _, ok := paramSchema.Properties["port"]; !ok {
			t.Fatal("expected resolved port property")
		}
	})

	t.Run("unknown field rejected while still returning structural schema", func(t *testing.T) {
		params := &v1alpha1.SchemaSection{
			OpenAPIV3Schema: &runtime.RawExtension{
				Raw: []byte(`{"type":"object","types":"typo","properties":{"name":{"type":"string"}}}`),
			},
		}
		paramSchema, _, errs := ExtractAndValidateSchemas(params, nil, basePath)
		if len(errs) == 0 {
			t.Fatal("expected unknown field error")
		}
		if paramSchema == nil {
			t.Fatal("expected structural schema to still be returned on lenient fallback")
		}
	})

	t.Run("negative maxItems rejected", func(t *testing.T) {
		params := &v1alpha1.SchemaSection{
			OpenAPIV3Schema: &runtime.RawExtension{
				Raw: []byte(`{"type":"object","properties":{"items":{"type":"array","maxItems":-1,"items":{"type":"string"}}}}`),
			},
		}
		_, _, errs := ExtractAndValidateSchemas(params, nil, basePath)
		if len(errs) == 0 {
			t.Fatal("expected negative maxItems error")
		}
	})

	t.Run("JSON null returns nil schema matching ExtractStructuralSchemas", func(t *testing.T) {
		sec := &v1alpha1.SchemaSection{OpenAPIV3Schema: &runtime.RawExtension{Raw: []byte(`null`)}}
		stVal, _, errsVal := ExtractAndValidateSchemas(sec, nil, basePath)
		stStrict, _, errStrict := ExtractSchemasStrict(sec, nil)
		if errStrict != nil || len(errsVal) != 0 {
			t.Fatalf("unexpected errors: strict=%v validate=%v", errStrict, errsVal)
		}
		if stVal != nil || stStrict != nil {
			t.Fatalf("expected nil schema for JSON null, got val=%v strict=%v", stVal, stStrict)
		}
	})

	t.Run("unknown fields inside items and additionalProperties rejected", func(t *testing.T) {
		cases := []string{
			`{"type":"object","properties":{"tags":{"type":"array","maxItems":10,"items":{"type":"string","maxLengths":50}}}}`,
			`{"type":"object","properties":{"env":{"type":"object","additionalProperties":{"type":"object","properties":{"v":{"types":"string","maxLengths":50}}}}}}`,
		}
		for _, raw := range cases {
			sec := &v1alpha1.SchemaSection{OpenAPIV3Schema: &runtime.RawExtension{Raw: []byte(raw)}}
			if _, _, errs := ExtractAndValidateSchemas(sec, nil, basePath); len(errs) == 0 {
				t.Errorf("ExtractAndValidateSchemas accepted unknown nested field in %s", raw)
			}
			if errs := ValidateOpenAPIV3SchemaFields(sec, basePath.Child("parameters")); len(errs) == 0 {
				t.Errorf("ValidateOpenAPIV3SchemaFields accepted unknown nested field in %s", raw)
			}
		}
	})

	t.Run("negative bounds under not and alongside unknown fields are reported", func(t *testing.T) {
		notSec := &v1alpha1.SchemaSection{
			OpenAPIV3Schema: &runtime.RawExtension{
				Raw: []byte(`{"type":"object","not":{"maxProperties":-5},"properties":{"s":{"type":"string","not":{"maxLength":-1}}}}`),
			},
		}
		if _, _, errs := ExtractAndValidateSchemas(notSec, nil, basePath); len(errs) == 0 {
			t.Error("expected error for negative bounds inside 'not'")
		}
		if errs := ValidateOpenAPIV3SchemaFields(notSec, basePath.Child("parameters")); len(errs) == 0 {
			t.Error("ValidateOpenAPIV3SchemaFields must reject negative bounds inside 'not'")
		}

		bothSec := &v1alpha1.SchemaSection{
			OpenAPIV3Schema: &runtime.RawExtension{
				Raw: []byte(`{"type":"object","unknownTypo":true,"properties":{"tags":{"type":"array","maxItems":-5,"items":{"type":"string","maxLength":-10}}}}`),
			},
		}
		st, _, errs := ExtractAndValidateSchemas(bothSec, nil, basePath)
		if !strings.Contains(errs.ToAggregate().Error(), "maxItems must be non-negative") {
			t.Errorf("expected negative bound error alongside unknown field, got: %v", errs)
		}
		dt := SchemaToDeclType(st, "Parameters")
		if dt.Fields["tags"].Type.MaxElements < 0 || dt.Fields["tags"].Type.ElemType.MaxElements < 0 {
			t.Errorf("SchemaToDeclType leaked negative MaxElements: %d / %d",
				dt.Fields["tags"].Type.MaxElements, dt.Fields["tags"].Type.ElemType.MaxElements)
		}
	})

	t.Run("ExtractSchemasStrict rejects negative bounds in parameters and environmentConfigs", func(t *testing.T) {
		negParam := &v1alpha1.SchemaSection{
			OpenAPIV3Schema: &runtime.RawExtension{
				Raw: []byte(`{"type":"object","properties":{"tags":{"type":"array","maxItems":-1,"items":{"type":"string"}}}}`),
			},
		}
		if _, _, err := ExtractSchemasStrict(negParam, nil); err == nil {
			t.Fatal("expected ExtractSchemasStrict to reject negative maxItems in parameters")
		} else if !strings.Contains(err.Error(), "maxItems must be non-negative") {
			t.Errorf("unexpected error: %v", err)
		}

		negEnv := &v1alpha1.SchemaSection{
			OpenAPIV3Schema: &runtime.RawExtension{
				Raw: []byte(`{"type":"object","$defs":{"Bad":{"type":"string","maxLength":-5}},"properties":{"s":{"$ref":"#/$defs/Bad"}}}`),
			},
		}
		if _, _, err := ExtractSchemasStrict(nil, negEnv); err == nil {
			t.Fatal("expected ExtractSchemasStrict to reject negative maxLength behind $ref in environmentConfigs")
		} else if !strings.Contains(err.Error(), "maxLength must be non-negative") {
			t.Errorf("unexpected error: %v", err)
		}
	})
}
