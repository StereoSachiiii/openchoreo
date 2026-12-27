// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package endpoint_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"

	"github.com/openriti-platform/openriti/api/v1alpha1"
	"github.com/openriti-platform/openriti/internal/limits"
	"github.com/openriti-platform/openriti/internal/schema"
	"github.com/openriti-platform/openriti/internal/validation/endpoint"
)

func TestLayer2Regressions_ValidateValuesFieldSuffixAndXPrefixedDefault(t *testing.T) {
	t.Run("recursive preserve-unknown default rejection appends DefaultBoundsRejectionSuffix even when outer maxProperties is explicit", func(t *testing.T) {
		cfg := limits.SchemaDefaults{Enabled: true, MaxItems: 3, MaxProperties: 3, MaxLength: 8}
		section := &v1alpha1.SchemaSection{
			OpenAPIV3Schema: &runtime.RawExtension{
				Raw: []byte(`{"type":"object","properties":{"extra":{"type":"object","maxProperties":10,"x-kubernetes-preserve-unknown-fields":true}}}`),
			},
		}
		rawValues := &runtime.RawExtension{Raw: []byte(`{"extra":{"nested":{"k1":"1","k2":"2","k3":"3","k4":"4"}}}`)}

		require.Empty(t, endpoint.ValidateValuesField(section, rawValues, field.NewPath("spec", "parameters"), "EndpointType", limits.DefaultSchemaDefaults()))
		errs := endpoint.ValidateValuesField(section, rawValues, field.NewPath("spec", "parameters"), "EndpointType", cfg)
		require.Len(t, errs, 1)
		assert.Contains(t, errs[0].Detail, schema.DefaultBoundsRejectionSuffix)
	})

	t.Run("required x-prefixed property with default passes ValidateValues", func(t *testing.T) {
		section := &v1alpha1.SchemaSection{
			OpenAPIV3Schema: &runtime.RawExtension{
				Raw: []byte(`{"type":"object","properties":{"x-api-version":{"type":"string","default":"v1"}},"required":["x-api-version"]}`),
			},
		}
		assert.NoError(t, endpoint.ValidateValues(section, &runtime.RawExtension{Raw: []byte(`{}`)}))
	})
}
