// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package limits_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/openriti-platform/openriti/internal/limits"
)

func TestSchemaDefaults_Validate(t *testing.T) {
	t.Run("disabled with zeros is valid", func(t *testing.T) {
		sd := limits.SchemaDefaults{Enabled: false}
		assert.NoError(t, sd.Validate())
	})

	t.Run("default configuration is valid", func(t *testing.T) {
		sd := limits.DefaultSchemaDefaults()
		assert.False(t, sd.Enabled)
		assert.NoError(t, sd.Validate())
	})

	t.Run("enabled with valid bounds passes", func(t *testing.T) {
		sd := limits.SchemaDefaults{
			Enabled:       true,
			MaxItems:      100,
			MaxProperties: 50,
			MaxLength:     1024,
		}
		assert.NoError(t, sd.Validate())
	})

	t.Run("enabled with zero or negative bounds fails", func(t *testing.T) {
		sdZeroItems := limits.SchemaDefaults{
			Enabled:       true,
			MaxItems:      0,
			MaxProperties: 50,
			MaxLength:     1024,
		}
		assert.Error(t, sdZeroItems.Validate())

		sdNegProps := limits.SchemaDefaults{
			Enabled:       true,
			MaxItems:      100,
			MaxProperties: -1,
			MaxLength:     1024,
		}
		assert.Error(t, sdNegProps.Validate())

		sdZeroLength := limits.SchemaDefaults{
			Enabled:       true,
			MaxItems:      100,
			MaxProperties: 50,
			MaxLength:     0,
		}
		assert.Error(t, sdZeroLength.Validate())
	})
}
