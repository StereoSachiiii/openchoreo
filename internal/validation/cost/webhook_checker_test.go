// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package cost_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiextschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/openchoreo/openchoreo/api/v1alpha1"
	"github.com/openchoreo/openchoreo/internal/validation/component"
	"github.com/openchoreo/openchoreo/internal/validation/cost"
)

func estCT(ct *v1alpha1.ComponentType, schemas cost.SchemaPair) cost.EstimateFunc {
	return func(opts ...cost.Option) (cost.TemplateEstimate, error) {
		return component.EstimateComponentType(ct.Spec, schemas.Parameters, schemas.EnvironmentConfigs, opts...)
	}
}

func TestWebhookCostChecker(t *testing.T) {
	ctx := t.Context()

	t.Run("ParseMode accepts valid modes and rejects typos", func(t *testing.T) {
		//nolint:gocritic // testing whitespace trimming
		for raw, want := range map[string]cost.Mode{
			"":          cost.ModeWarn,
			"warn":      cost.ModeWarn,
			"WARN":      cost.ModeWarn,
			" enforce ": cost.ModeEnforce,
			"off":       cost.ModeOff,
		} {
			got, err := cost.ParseMode(raw)
			require.NoError(t, err)
			assert.Equal(t, want, got)
		}
		_, err := cost.ParseMode("enforec")
		require.Error(t, err)
	})

	t.Run("reports custom budget in diagnostic message", func(t *testing.T) {
		checker := cost.NewWebhookCostChecker(cost.WithMode(cost.ModeEnforce), cost.WithBudget(5))
		body, _ := json.Marshal(map[string]any{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata": map[string]any{
				"name": "${metadata.name + '-' + metadata.namespace}",
			},
		})
		ct := &v1alpha1.ComponentType{}
		ct.Name = "custom-budget-ct"
		ct.Spec.Resources = []v1alpha1.ResourceTemplate{
			{
				ID:       "cm",
				Template: &runtime.RawExtension{Raw: body},
			},
		}

		warnings, err := checker.CheckCreate(ctx, "ComponentType", ct.Name, cost.SchemaPair{}, estCT(ct, cost.SchemaPair{}))
		require.Error(t, err)
		assert.Empty(t, warnings)
		assert.Contains(t, err.Error(), "/ budget 5)")
	})

	t.Run("nil checker and nil estimate func are handled safely", func(t *testing.T) {
		var nilChecker *cost.WebhookCostChecker
		_, err := nilChecker.CheckCreate(ctx, "ComponentType", "ct", cost.SchemaPair{}, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no estimator configured")

		_, err = nilChecker.CheckUpdate(ctx, "ComponentType", "ct", cost.SchemaPair{}, nil, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no estimator configured")
	})

	t.Run("ModeOff returns nil immediately without invoking estimate", func(t *testing.T) {
		checker := cost.NewWebhookCostChecker(cost.WithMode(cost.ModeOff))
		called := false
		est := func(...cost.Option) (cost.TemplateEstimate, error) {
			called = true
			return cost.TemplateEstimate{}, nil
		}

		warnings, err := checker.CheckCreate(ctx, "ComponentType", "ct", cost.SchemaPair{}, est)
		assert.NoError(t, err)
		assert.Empty(t, warnings)
		assert.False(t, called)

		warnings, err = checker.CheckUpdate(ctx, "ComponentType", "ct", cost.SchemaPair{}, est, est)
		assert.NoError(t, err)
		assert.Empty(t, warnings)
		assert.False(t, called)
	})

	t.Run("CheckUpdate skips estimateOld when newEst is WithinBudget", func(t *testing.T) {
		checker := cost.NewWebhookCostChecker(cost.WithMode(cost.ModeEnforce))
		oldCalled := false
		estOld := func(...cost.Option) (cost.TemplateEstimate, error) {
			oldCalled = true
			return cost.TemplateEstimate{}, nil
		}
		estNew := func(...cost.Option) (cost.TemplateEstimate, error) {
			return cost.TemplateEstimate{Verdict: cost.VerdictWithinBudget, TotalCost: 10}, nil
		}

		warnings, err := checker.CheckUpdate(ctx, "ComponentType", "ct", cost.SchemaPair{}, estOld, estNew)
		assert.NoError(t, err)
		assert.Empty(t, warnings)
		assert.False(t, oldCalled, "estimateOld must not be called when newEst is WithinBudget")
	})

	t.Run("forEach loop exceeding per-loop cap is rejected in ModeEnforce and warned in ModeWarn", func(t *testing.T) {
		checkerEnforce := cost.NewWebhookCostChecker(cost.WithMode(cost.ModeEnforce))
		maxItems1000 := int64(1000)
		paramSchema := &apiextschema.Structural{
			Generic: apiextschema.Generic{Type: "object"},
			Properties: map[string]apiextschema.Structural{
				"tags": {
					Generic:         apiextschema.Generic{Type: "array"},
					ValueValidation: &apiextschema.ValueValidation{MaxItems: &maxItems1000},
					Items:           &apiextschema.Structural{Generic: apiextschema.Generic{Type: "string"}},
				},
			},
		}
		ct := &v1alpha1.ComponentType{}
		ct.Name = "foreach-cap-ct"
		ct.Spec.Resources = []v1alpha1.ResourceTemplate{
			{
				ID:       "cm",
				ForEach:  "${parameters.tags}",
				Var:      "t",
				Template: &runtime.RawExtension{Raw: []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"${t}"}}`)},
			},
		}

		schemas := cost.SchemaPair{Parameters: paramSchema}
		// In ModeEnforce, exceeding per-loop cap is rejected at admission
		_, err := checkerEnforce.CheckCreate(ctx, "ComponentType", ct.Name, schemas, estCT(ct, schemas))
		require.Error(t, err)
		assert.Contains(t, err.Error(), `forEach loop can expand up to 1000 items (per-loop cap 500)`)
		assert.Contains(t, err.Error(), `declare maxItems/maxProperties <= 500 in openAPIV3Schema`)

		// In ModeWarn, exceeding per-loop cap is admitted with warning
		checkerWarn := cost.NewWebhookCostChecker(cost.WithMode(cost.ModeWarn))
		warnings, err := checkerWarn.CheckCreate(ctx, "ComponentType", ct.Name, schemas, estCT(ct, schemas))
		require.NoError(t, err)
		require.NotEmpty(t, warnings)
		assert.Contains(t, warnings[0], `forEach loop can expand up to 1000 items (per-loop cap 500)`)

		// Unbounded forEach (no maxItems declared) is also rejected in ModeEnforce with missing-bound remediation
		unboundedSchema := &apiextschema.Structural{
			Generic: apiextschema.Generic{Type: "object"},
			Properties: map[string]apiextschema.Structural{
				"tags": {
					Generic: apiextschema.Generic{Type: "array"},
					Items:   &apiextschema.Structural{Generic: apiextschema.Generic{Type: "string"}},
				},
			},
		}
		unboundedSchemas := cost.SchemaPair{Parameters: unboundedSchema}
		_, err = checkerEnforce.CheckCreate(ctx, "ComponentType", ct.Name, unboundedSchemas, estCT(ct, unboundedSchemas))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "forEach loop can expand up to")
		assert.Contains(t, err.Error(), "per-loop cap 500")
		assert.Contains(t, err.Error(), "declare maxItems/maxProperties <= 500 in openAPIV3Schema")
	})

	t.Run("over-budget spec.validations rule produces expression-level diagnostics and is ratcheted on UPDATE", func(t *testing.T) {
		checker := cost.NewWebhookCostChecker(cost.WithMode(cost.ModeEnforce))
		maxItems60 := int64(60)
		maxItems70 := int64(70)
		mkSchema := func(maxItems int64) cost.SchemaPair {
			return cost.SchemaPair{
				Parameters: &apiextschema.Structural{
					Generic: apiextschema.Generic{Type: "object"},
					Properties: map[string]apiextschema.Structural{
						"items": {
							Generic:         apiextschema.Generic{Type: "array"},
							ValueValidation: &apiextschema.ValueValidation{MaxItems: &maxItems},
							Items:           &apiextschema.Structural{Generic: apiextschema.Generic{Type: "string"}},
						},
					},
				},
			}
		}

		ct := &v1alpha1.ComponentType{}
		ct.Name = "expensive-validation-ct"
		ct.Spec.PreRenderValidations = []v1alpha1.ValidationRule{
			{
				Rule:    "${parameters.items.map(a, parameters.items.map(b, parameters.items.map(c, a + b + c))).size() >= 0}",
				Message: "cubic validation rule",
			},
		}

		s60 := mkSchema(maxItems60)
		s70 := mkSchema(maxItems70)

		// CREATE must reject with expression-level diagnostic naming validations[0].
		_, err := checker.CheckCreate(ctx, "ComponentType", ct.Name, s60, estCT(ct, s60))
		require.Error(t, err)
		assert.Contains(t, err.Error(), `Resource "validations" (validations[0])`)
		assert.Contains(t, err.Error(), "Violations & Remediation Guidance:")

		// UPDATE relaxing maxItems (60 -> 70) regresses the validation expression and must be rejected.
		_, err = checker.CheckUpdate(ctx, "ComponentType", ct.Name, s70, estCT(ct, s60), estCT(ct, s70))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "CEL cost ratchet violated")
		assert.Contains(t, err.Error(), "validations[0]")

		// UPDATE keeping the same cost is allowed by ratchet with warning.
		warnings, err := checker.CheckUpdate(ctx, "ComponentType", ct.Name, s60, estCT(ct, s60), estCT(ct, s60))
		require.NoError(t, err)
		require.NotEmpty(t, warnings)
		assert.Contains(t, warnings[0], "allowed by ratchet")
	})
}
