// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

// Package endpoint holds validation shared by the Endpoint-family controllers
// and webhooks.
package endpoint

import (
	"encoding/json"
	"fmt"

	"k8s.io/apimachinery/pkg/runtime"

	"github.com/openriti-platform/openriti/api/v1alpha1"
	"github.com/openriti-platform/openriti/internal/limits"
	"github.com/openriti-platform/openriti/internal/schema"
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
	_, err := validateValues(section, raw, limits.DefaultSchemaDefaults())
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
	err = eff.ValidatePayload(values)
	if err == nil {
		return false, nil
	}
	causedByDefaults := false
	if cfg.Enabled {
		if orig, origErr := schema.NewBoundedSection(section, limits.DefaultSchemaDefaults()); origErr == nil && orig != nil {
			causedByDefaults = orig.ValidatePayload(values) == nil
		}
	}
	return causedByDefaults, err
}
