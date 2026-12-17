// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

// Package endpoint holds validation shared by the Endpoint-family controllers
// and webhooks.
package endpoint

import (
	"encoding/json"
	"fmt"

	"k8s.io/apimachinery/pkg/runtime"

	"github.com/openchoreo/openchoreo/api/v1alpha1"
	"github.com/openchoreo/openchoreo/internal/limits"
	"github.com/openchoreo/openchoreo/internal/schema"
)

// ValidateValues checks raw values (Endpoint.spec.parameters or
// EndpointReleaseBinding.spec.endpointTypeEnvironmentConfigs) against a schema
// section declared on an (Cluster)EndpointType. Schema defaults are applied
// before validation, as the render pipeline does, so a required field with a
// default is satisfied without the author repeating it.
//
// A nil or empty section accepts any values: the type declares no schema, and
// the values are then unused by its templates.
func ValidateValues(section *v1alpha1.SchemaSection, raw *runtime.RawExtension) error {
	return ValidateValuesWithDefaults(section, raw, limits.DefaultSchemaDefaults())
}

// ValidateValuesWithDefaults behaves like ValidateValues but applies cfg (platform default
// bounds) before validating, appending schema.DefaultBoundsRejectionSuffix on failure when
// defaults were injected.
func ValidateValuesWithDefaults(section *v1alpha1.SchemaSection, raw *runtime.RawExtension, cfg limits.SchemaDefaults) error {
	applied, err := validateValues(section, raw, cfg)
	if err != nil && applied {
		return fmt.Errorf("%w%s", err, schema.DefaultBoundsRejectionSuffix)
	}
	return err
}

func validateValues(section *v1alpha1.SchemaSection, raw *runtime.RawExtension, cfg limits.SchemaDefaults) (bool, error) {
	rawSchema := section.GetRaw()
	if rawSchema == nil || len(rawSchema.Raw) == 0 {
		return false, nil
	}

	eff, err := schema.NewBoundedSection(section, cfg)
	if err != nil {
		return false, fmt.Errorf("invalid schema: %w", err)
	}
	structural, err := eff.Structural()
	if err != nil {
		return false, fmt.Errorf("invalid schema: %w", err)
	}
	jsonSchema, err := eff.JSONSchema()
	if err != nil {
		return false, fmt.Errorf("invalid schema: %w", err)
	}
	if jsonSchema == nil {
		return false, nil
	}

	values := map[string]any{}
	if raw != nil && len(raw.Raw) > 0 {
		if err := json.Unmarshal(raw.Raw, &values); err != nil {
			return false, fmt.Errorf("failed to parse values: %w", err)
		}
	}

	values = schema.ApplyDefaults(values, structural)
	return len(eff.Applied()) > 0, schema.ValidateWithJSONSchema(values, jsonSchema)
}
