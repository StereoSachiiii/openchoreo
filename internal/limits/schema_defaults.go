// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package limits

import (
	"flag"
	"fmt"
	"os"
	"strconv"
	"sync/atomic"
)

// Shared flag and environment variable constants for both controller-manager and openchoreo-api.
const (
	FlagSchemaDefaultsEnabled       = "schema-defaults-enabled"
	FlagSchemaDefaultsMaxItems      = "schema-defaults-max-items"
	FlagSchemaDefaultsMaxProperties = "schema-defaults-max-properties"
	FlagSchemaDefaultsMaxLength     = "schema-defaults-max-length"

	EnvSchemaDefaultsEnabled       = "OPENCHOREO_SCHEMA_DEFAULTS_ENABLED"
	EnvSchemaDefaultsMaxItems      = "OPENCHOREO_SCHEMA_DEFAULTS_MAX_ITEMS"
	EnvSchemaDefaultsMaxProperties = "OPENCHOREO_SCHEMA_DEFAULTS_MAX_PROPERTIES"
	EnvSchemaDefaultsMaxLength     = "OPENCHOREO_SCHEMA_DEFAULTS_MAX_LENGTH"
)

// DefaultSchemaDefaults values used when SchemaDefaults.Enabled is true.
// Calibrated to 500 so up to 5 defaulted collections fit within MaxForEachItemsPerRender (2,500)
// without tripping the render cap on typical multi-resource templates.
const (
	DefaultSchemaDefaultsMaxItems      int64 = 500
	DefaultSchemaDefaultsMaxProperties int64 = 500
	DefaultSchemaDefaultsMaxLength     int64 = 32_768
)

// SchemaDefaults configures opt-in platform default bounds injected into OpenAPI v3 schemas
// for fields where the template author omitted maxItems, maxProperties, or maxLength.
type SchemaDefaults struct {
	Enabled       bool
	MaxItems      int64
	MaxProperties int64
	MaxLength     int64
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

// LoadSchemaDefaultsFromEnv returns SchemaDefaults populated from environment variables,
// falling back to DefaultSchemaDefaults() for any unset variables.
func LoadSchemaDefaultsFromEnv() (SchemaDefaults, error) {
	cfg := DefaultSchemaDefaults()
	if val := os.Getenv(EnvSchemaDefaultsEnabled); val != "" {
		b, err := strconv.ParseBool(val)
		if err != nil {
			return cfg, fmt.Errorf("invalid %s: %w", EnvSchemaDefaultsEnabled, err)
		}
		cfg.Enabled = b
	}
	if val := os.Getenv(EnvSchemaDefaultsMaxItems); val != "" {
		n, err := strconv.ParseInt(val, 10, 64)
		if err != nil {
			return cfg, fmt.Errorf("invalid %s: %w", EnvSchemaDefaultsMaxItems, err)
		}
		cfg.MaxItems = n
	}
	if val := os.Getenv(EnvSchemaDefaultsMaxProperties); val != "" {
		n, err := strconv.ParseInt(val, 10, 64)
		if err != nil {
			return cfg, fmt.Errorf("invalid %s: %w", EnvSchemaDefaultsMaxProperties, err)
		}
		cfg.MaxProperties = n
	}
	if val := os.Getenv(EnvSchemaDefaultsMaxLength); val != "" {
		n, err := strconv.ParseInt(val, 10, 64)
		if err != nil {
			return cfg, fmt.Errorf("invalid %s: %w", EnvSchemaDefaultsMaxLength, err)
		}
		cfg.MaxLength = n
	}
	return cfg, nil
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

var activeSchemaDefaults atomic.Pointer[SchemaDefaults]

func init() {
	def := DefaultSchemaDefaults()
	activeSchemaDefaults.Store(&def)
}

// ActiveSchemaDefaults returns the process-wide configured SchemaDefaults.
func ActiveSchemaDefaults() SchemaDefaults {
	if p := activeSchemaDefaults.Load(); p != nil {
		return *p
	}
	return DefaultSchemaDefaults()
}

// SetActiveSchemaDefaults validates and sets the process-wide SchemaDefaults.
func SetActiveSchemaDefaults(cfg SchemaDefaults) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	cp := cfg
	activeSchemaDefaults.Store(&cp)
	return nil
}

type SchemaDefaultsFlags struct {
	cfg    SchemaDefaults
	envErr error
}

func BindSchemaDefaultsFlags(fs *flag.FlagSet) *SchemaDefaultsFlags {
	defaults, envErr := LoadSchemaDefaultsFromEnv()

	f := &SchemaDefaultsFlags{
		cfg:    defaults,
		envErr: envErr,
	}

	fs.BoolVar(&f.cfg.Enabled, FlagSchemaDefaultsEnabled, defaults.Enabled,
		"Enable platform default bounds injection for openAPI schemas when omitted by author. Defaults to "+
			EnvSchemaDefaultsEnabled+" when set.")
	fs.Int64Var(&f.cfg.MaxItems, FlagSchemaDefaultsMaxItems, defaults.MaxItems,
		"Platform default maxItems applied to OpenAPI array schemas when omitted by author. Defaults to"+
			EnvSchemaDefaultsMaxItems+"when set.")
	fs.Int64Var(&f.cfg.MaxProperties, FlagSchemaDefaultsMaxProperties, defaults.MaxProperties,
		"Platform default maxProperties applied to OpenAPI property schemas when omitted by author. Defaults to"+
			EnvSchemaDefaultsMaxProperties+"when set.")
	fs.Int64Var(&f.cfg.MaxLength, FlagSchemaDefaultsMaxLength, defaults.MaxLength,
		"Platform default maxLength applied to strings in the OpenAPI schemas, when omitted by an author.Defaults to"+
			EnvSchemaDefaultsMaxLength+"when set.")

	return f
}

func (f *SchemaDefaultsFlags) Init() (SchemaDefaults, error) {
	if f.envErr != nil {
		return SchemaDefaults{}, f.envErr
	}
	if err := SetActiveSchemaDefaults(f.cfg); err != nil {
		return SchemaDefaults{}, err
	}
	return f.cfg, nil
}
