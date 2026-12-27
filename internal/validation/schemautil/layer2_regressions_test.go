// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package schemautil_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
	k8snet "k8s.io/apimachinery/pkg/util/net"
	"k8s.io/apimachinery/pkg/util/validation/field"

	"github.com/openriti-platform/openriti/api/v1alpha1"
	"github.com/openriti-platform/openriti/internal/limits"
	"github.com/openriti-platform/openriti/internal/validation/schemautil"
)

func TestLayer2Regressions_BoundWarningsAndSchemaParity(t *testing.T) {
	t.Run("bound warnings sanitize control characters to stay RFC 7234 compliant", func(t *testing.T) {
		cfg := limits.DefaultSchemaDefaults()
		cfg.Enabled = true
		sec := &v1alpha1.SchemaSection{
			OpenAPIV3Schema: &runtime.RawExtension{
				Raw: []byte(`{"type":"object","properties":{"bad\nkey\r\u001b":{"type":"string"}}}`),
			},
		}
		_, _, warnings, errs := schemautil.ExtractAndValidateSchemas(sec, nil, field.NewPath("spec"), cfg)
		require.Empty(t, errs)
		require.Len(t, warnings, 1)
		_, hdrErr := k8snet.NewWarningHeader(299, "", warnings[0])
		assert.NoError(t, hdrErr)
	})

	t.Run("ExtractAndValidateSchemas rejects unknown fields and negative bounds under x-prefixed property", func(t *testing.T) {
		sec := &v1alpha1.SchemaSection{
			OpenAPIV3Schema: &runtime.RawExtension{
				Raw: []byte(`{"type":"object","properties":{"x-bad":{"type":"array","maxItems":-5,"unknownKey":true,"items":{"type":"string"}}}}`),
			},
		}
		_, _, _, errs := schemautil.ExtractAndValidateSchemas(sec, nil, field.NewPath("spec"), limits.DefaultSchemaDefaults())
		assert.NotEmpty(t, errs)
	})

	t.Run("freeform object with composition and implicit preserve-unknown receive default bounds in DeclType", func(t *testing.T) {
		cfg := limits.DefaultSchemaDefaults()
		cfg.Enabled = true
		sec := &v1alpha1.SchemaSection{
			OpenAPIV3Schema: &runtime.RawExtension{
				Raw: []byte(`{
					"type": "object",
					"properties": {
						"cfg": {"type": "object", "anyOf": [{"required": ["a"]}, {"required": ["b"]}]},
						"implicitPreserve": {"properties": {"a": {"type": "string"}}, "x-kubernetes-preserve-unknown-fields": true}
					}
				}`),
			},
		}
		st, _, _, errs := schemautil.ExtractAndValidateSchemas(sec, nil, field.NewPath("spec"), cfg)
		require.Empty(t, errs)
		dt := schemautil.SchemaToDeclType(st, "parameters")
		assert.Equal(t, int64(500), dt.Fields["cfg"].Type.MaxElements)
		assert.Equal(t, int64(501), dt.Fields["implicitPreserve"].Type.MaxElements)
	})
}
