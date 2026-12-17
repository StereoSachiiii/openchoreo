// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package limits

import (
	"fmt"
)

// DefaultSchemaDefaults values used when SchemaDefaults.Enabled is true.
// Calibrated to 500 so 1D comprehensions fit within DefaultCELExpressionLimit (2,000,000)
// and up to 20 defaulted forEach loops fit within DefaultCELForEachLimit (10,000).
const (
	DefaultSchemaDefaultsMaxItems      int64 = 500
	DefaultSchemaDefaultsMaxProperties int64 = 500
	DefaultSchemaDefaultsMaxLength     int64 = 32_768
)

// SchemaDefaults configures opt-in platform default bounds injected into OpenAPI v3 schemas
// for fields where the template author omitted maxItems, maxProperties, or maxLength.
type SchemaDefaults struct {
	Enabled       bool  `koanf:"enabled"`
	MaxItems      int64 `koanf:"max_items"`
	MaxProperties int64 `koanf:"max_properties"`
	MaxLength     int64 `koanf:"max_length"`
}

// DefaultSchemaDefaults returns the built-in configuration: disabled by default,
// but pre-populated with calibrated positive values so operators only need to set Enabled=true.
func DefaultSchemaDefaults() SchemaDefaults {
	return SchemaDefaults{
		Enabled:       false,
		MaxItems:      DefaultSchemaDefaultsMaxItems,
		MaxProperties: DefaultSchemaDefaultsMaxProperties,
		MaxLength:     DefaultSchemaDefaultsMaxLength,
	}
}

// Validate checks that when Enabled is true, all default bounds are strictly positive.
// When Enabled is false, Validate always returns nil.
func (d SchemaDefaults) Validate() error {
	if !d.Enabled {
		return nil
	}
	if d.MaxItems <= 0 {
		return fmt.Errorf("schema defaults enabled: maxItems must be > 0, got %d", d.MaxItems)
	}
	if d.MaxProperties <= 0 {
		return fmt.Errorf("schema defaults enabled: maxProperties must be > 0, got %d", d.MaxProperties)
	}
	if d.MaxLength <= 0 {
		return fmt.Errorf("schema defaults enabled: maxLength must be > 0, got %d", d.MaxLength)
	}
	return nil
}
