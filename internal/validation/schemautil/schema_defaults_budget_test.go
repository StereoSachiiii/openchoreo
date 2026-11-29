// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package schemautil_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/openchoreo/openchoreo/api/v1alpha1"
	"github.com/openchoreo/openchoreo/internal/limits"
	"github.com/openchoreo/openchoreo/internal/schema"
	"github.com/openchoreo/openchoreo/internal/validation/component"
	"github.com/openchoreo/openchoreo/internal/validation/cost"
)

func TestSchemaDefaults_BudgetFitInEnforceMode(t *testing.T) {
	orig := limits.ActiveSchemaDefaults()
	defer func() {
		_ = limits.SetActiveSchemaDefaults(orig)
	}()

	calibrated := limits.DefaultSchemaDefaults()
	calibrated.Enabled = true
	require.NoError(t, limits.SetActiveSchemaDefaults(calibrated))

	checker := cost.NewWebhookCostChecker(cost.WithMode(cost.ModeEnforce))

	t.Run("unbounded array in CEL map and forEach passes within budget in Enforce mode", func(t *testing.T) {
		rawSchema := map[string]any{
			"type": "object",
			"properties": map[string]any{
				"routes": map[string]any{
					"type": "array",
					"items": map[string]any{
						"type": "string",
					},
				},
			},
		}

		eff, err := schema.NewEffective(rawSchema, calibrated)
		require.NoError(t, err)
		st, err := eff.Structural()
		require.NoError(t, err)

		assert.Equal(t, limits.DefaultSchemaDefaultsMaxItems, *st.Properties["routes"].ValueValidation.MaxItems)
		assert.Equal(t, limits.DefaultSchemaDefaultsMaxLength, *st.Properties["routes"].Items.ValueValidation.MaxLength)

		ctSpec := createComponentTypeSpecWithLoop()
		estimateFunc := func(opts ...cost.Option) (cost.TemplateEstimate, error) {
			return component.EstimateComponentType(ctSpec, st, nil, opts...)
		}

		warnings, err := checker.CheckCreate(context.Background(), "ComponentType", "test-ct", estimateFunc)
		require.NoError(t, err, "defaulted array template must pass cost budget in Enforce mode")
		_ = warnings
	})

	t.Run("unbounded string in CEL matches and split passes within budget in Enforce mode", func(t *testing.T) {
		rawSchema := map[string]any{
			"type": "object",
			"properties": map[string]any{
				"patternInput": map[string]any{
					"type": "string",
				},
			},
		}

		eff, err := schema.NewEffective(rawSchema, calibrated)
		require.NoError(t, err)
		st, err := eff.Structural()
		require.NoError(t, err)

		assert.Equal(t, limits.DefaultSchemaDefaultsMaxLength, *st.Properties["patternInput"].ValueValidation.MaxLength)

		ctSpec := createComponentTypeSpecWithStringRegex()
		estimateFunc := func(opts ...cost.Option) (cost.TemplateEstimate, error) {
			return component.EstimateComponentType(ctSpec, st, nil, opts...)
		}

		warnings, err := checker.CheckCreate(context.Background(), "ComponentType", "test-regex-ct", estimateFunc)
		require.NoError(t, err, "defaulted string template with regex matches must pass cost budget in Enforce mode")
		_ = warnings
	})
}

func createComponentTypeSpecWithLoop() v1alpha1.ComponentTypeSpec {
	return v1alpha1.ComponentTypeSpec{
		WorkloadType: "deployment",
		Resources: []v1alpha1.ResourceTemplate{
			{
				ID:      "deployment",
				ForEach: "${parameters.routes}",
				Var:     "route",
				Template: &runtime.RawExtension{
					Raw: []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"cm"},"data":{"path":"${route}"}}`),
				},
			},
		},
	}
}

func createComponentTypeSpecWithStringRegex() v1alpha1.ComponentTypeSpec {
	return v1alpha1.ComponentTypeSpec{
		WorkloadType: "deployment",
		Resources: []v1alpha1.ResourceTemplate{
			{
				ID: "deployment",
				Template: &runtime.RawExtension{
					Raw: []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"cm"},"data":{"valid":"${parameters.patternInput.matches('^[a-zA-Z0-9_-]+$')}"}}`),
				},
			},
		},
	}
}
