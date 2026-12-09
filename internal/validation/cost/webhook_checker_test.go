// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package cost_test

import (
	"encoding/json"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiextschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/openchoreo/openchoreo/api/v1alpha1"
	"github.com/openchoreo/openchoreo/internal/validation/component"
	"github.com/openchoreo/openchoreo/internal/validation/cost"
)

func estCT(ct *v1alpha1.ComponentType, paramSchema *apiextschema.Structural) cost.EstimateFunc {
	return func(opts ...cost.Option) (cost.TemplateEstimate, error) {
		return component.EstimateComponentType(ct.Spec, paramSchema, nil, opts...)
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

		warnings, err := checker.CheckCreate(ctx, "ComponentType", ct.Name, estCT(ct, nil))
		require.Error(t, err)
		assert.Empty(t, warnings)
		assert.Contains(t, err.Error(), "/ budget 5)")
	})

	t.Run("nil checker and nil estimate func are handled safely", func(t *testing.T) {
		var nilChecker *cost.WebhookCostChecker
		_, err := nilChecker.CheckCreate(ctx, "ComponentType", "ct", nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no estimator configured")

		_, err = nilChecker.CheckUpdate(ctx, "ComponentType", "ct", nil, nil)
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

		warnings, err := checker.CheckCreate(ctx, "ComponentType", "ct", est)
		assert.NoError(t, err)
		assert.Empty(t, warnings)
		assert.False(t, called)

		warnings, err = checker.CheckUpdate(ctx, "ComponentType", "ct", est, est)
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

		warnings, err := checker.CheckUpdate(ctx, "ComponentType", "ct", estOld, estNew)
		assert.NoError(t, err)
		assert.Empty(t, warnings)
		assert.False(t, oldCalled, "estimateOld must not be called when newEst is WithinBudget")
	})

	t.Run("forEach loop exceeding render cap is rejected in ModeEnforce and warned in ModeWarn", func(t *testing.T) {
		checkerEnforce := cost.NewWebhookCostChecker(cost.WithMode(cost.ModeEnforce))
		maxItems12000 := int64(12000)
		paramSchema := &apiextschema.Structural{
			Generic: apiextschema.Generic{Type: "object"},
			Properties: map[string]apiextschema.Structural{
				"tags": {
					Generic:         apiextschema.Generic{Type: "array"},
					ValueValidation: &apiextschema.ValueValidation{MaxItems: &maxItems12000},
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

		// In ModeEnforce, exceeding render cap is rejected at admission
		_, err := checkerEnforce.CheckCreate(ctx, "ComponentType", ct.Name, estCT(ct, paramSchema))
		require.Error(t, err)
		assert.Contains(t, err.Error(), `worst-case forEach expansions (12,000) exceeded render cap (10,000)`)
		assert.Contains(t, err.Error(), `reduce maxItems/maxProperties in openAPIV3Schema across template resources`)

		// In ModeWarn, exceeding render cap is admitted with warning
		checkerWarn := cost.NewWebhookCostChecker(cost.WithMode(cost.ModeWarn))
		warnings, err := checkerWarn.CheckCreate(ctx, "ComponentType", ct.Name, estCT(ct, paramSchema))
		require.NoError(t, err)
		require.NotEmpty(t, warnings)
		assert.Contains(t, warnings[0], `worst-case forEach expansions (12,000) exceeded render cap (10,000)`)

		// Unbounded forEach arrays exceed the 2500 render cap via physical object-size fallback and surface missing maxItems.
		unboundedSchema := &apiextschema.Structural{
			Generic: apiextschema.Generic{Type: "object"},
			Properties: map[string]apiextschema.Structural{
				"tags": {
					Generic: apiextschema.Generic{Type: "array"},
					Items:   &apiextschema.Structural{Generic: apiextschema.Generic{Type: "string"}},
				},
			},
		}
		ctUnbounded := &v1alpha1.ComponentType{}
		ctUnbounded.Name = "unbounded-ct"
		ctUnbounded.Spec.Resources = []v1alpha1.ResourceTemplate{
			{
				ID:       "cm1",
				ForEach:  "${parameters.tags}",
				Var:      "t",
				Template: &runtime.RawExtension{Raw: []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"${t}"}}`)},
			},
			{
				ID:       "cm2",
				ForEach:  "${parameters.tags}",
				Var:      "t",
				Template: &runtime.RawExtension{Raw: []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"${t}"}}`)},
			},
		}
		_, err = checkerEnforce.CheckCreate(ctx, "ComponentType", ctUnbounded.Name, estCT(ctUnbounded, unboundedSchema))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "exceeded render cap (10,000)")
		assert.Contains(t, err.Error(), "Missing OpenAPI Schema Constraints Detected:")
		assert.Contains(t, err.Error(), `Field "parameters.tags": missing maxItems`)
	})

	t.Run("over-budget spec.validations rule produces expression-level diagnostics and is ratcheted on UPDATE", func(t *testing.T) {
		checker := cost.NewWebhookCostChecker(cost.WithMode(cost.ModeEnforce))
		maxItems60 := int64(60)
		maxItems70 := int64(70)
		mkSchema := func(maxItems int64) *apiextschema.Structural {
			return &apiextschema.Structural{
				Generic: apiextschema.Generic{Type: "object"},
				Properties: map[string]apiextschema.Structural{
					"items": {
						Generic:         apiextschema.Generic{Type: "array"},
						ValueValidation: &apiextschema.ValueValidation{MaxItems: &maxItems},
						Items:           &apiextschema.Structural{Generic: apiextschema.Generic{Type: "string"}},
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

		// CREATE must reject with expression-level diagnostic naming preRenderValidations[0].rule.
		_, err := checker.CheckCreate(ctx, "ComponentType", ct.Name, estCT(ct, s60))
		require.Error(t, err)
		assert.Contains(t, err.Error(), `Resource "validations" (preRenderValidations[0].rule)`)
		assert.Contains(t, err.Error(), "Violations & Remediation Guidance:")

		// UPDATE relaxing maxItems (60 -> 70) regresses the validation expression and must be rejected.
		_, err = checker.CheckUpdate(ctx, "ComponentType", ct.Name, estCT(ct, s60), estCT(ct, s70))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "CEL cost ratchet violated")
		assert.Contains(t, err.Error(), "preRenderValidations[0].rule")

		// UPDATE keeping the same cost is allowed by ratchet with warning.
		warnings, err := checker.CheckUpdate(ctx, "ComponentType", ct.Name, estCT(ct, s60), estCT(ct, s60))
		require.NoError(t, err)
		require.NotEmpty(t, warnings)
		assert.Contains(t, warnings[0], "allowed by ratchet")
	})

	t.Run("cap violations under total budget show succeeded budget footer on CREATE and UPDATE", func(t *testing.T) {
		checker := cost.NewWebhookCostChecker(cost.WithMode(cost.ModeEnforce))
		patchEst := func(ops uint64) cost.EstimateFunc {
			return func(...cost.Option) (cost.TemplateEstimate, error) {
				return cost.TemplateEstimate{
					Verdict:   cost.VerdictOverBudget,
					TotalCost: 8002,
					Violations: []cost.Violation{{
						Kind:   cost.ViolationKindPatchCap,
						Key:    "template:patch_cap",
						Actual: ops,
						Limit:  2500,
					}},
				}, nil
			}
		}

		_, err := checker.CheckCreate(ctx, "Trait", "patch-cap-trait", patchEst(3000))
		require.Error(t, err)
		assert.Contains(t, err.Error(), `Trait "patch-cap-trait" CEL limit exceeded`)
		assert.NotContains(t, err.Error(), "OVER BUDGET")
		assert.Contains(t, err.Error(), "exceeded patch limit (2,500)")
		assert.Contains(t, err.Error(), "Total render budget: 8,002 / 2,000,000 (succeeded)")

		_, err = checker.CheckUpdate(ctx, "Trait", "patch-cap-trait", patchEst(3000), patchEst(4000))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "worst-case patch operations 4,000 exceeded patch limit 2,500 (old baseline: 3,000)")
		assert.Contains(t, err.Error(), "Total render budget: 8,002 / 2,000,000 (succeeded)")

		unboundedEst := func(...cost.Option) (cost.TemplateEstimate, error) {
			return cost.TemplateEstimate{
				Verdict:   cost.VerdictOverBudget,
				TotalCost: math.MaxUint64,
				Violations: []cost.Violation{{
					Kind:       cost.ViolationKindExprOverBudget,
					Key:        "expr:label-cm:resources[label-cm].forEach",
					ResourceID: "label-cm",
					FieldPath:  "resources[label-cm].forEach",
					Expression: "metadata.labels",
					Actual:     math.MaxUint64,
					Limit:      cost.DefaultCELExpressionLimit,
				}},
			}, nil
		}
		_, err = checker.CheckCreate(ctx, "ComponentType", "unbounded-ct", unboundedEst)
		require.Error(t, err)
		assert.Contains(t, err.Error(), `ComponentType "unbounded-ct" CEL cost verdict: OVER BUDGET (estimated cost unbounded / budget 2,000,000)`)
		assert.Contains(t, err.Error(), "platform field has no static size bound")
		assert.NotContains(t, err.Error(), "Total render budget:")
	})

	t.Run("non-timeout estimator error fails closed in enforce and warns in warn", func(t *testing.T) {
		boom := func(...cost.Option) (cost.TemplateEstimate, error) {
			return cost.TemplateEstimate{}, errors.New("schema decode failed")
		}

		warnChecker := cost.NewWebhookCostChecker(cost.WithMode(cost.ModeWarn))
		warnings, err := warnChecker.CheckCreate(ctx, "ComponentType", "broken-ct", boom)
		require.NoError(t, err)
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0], "CEL cost analysis skipped:")
		assert.Contains(t, warnings[0], "schema decode failed")

		enforceChecker := cost.NewWebhookCostChecker(cost.WithMode(cost.ModeEnforce))
		_, err = enforceChecker.CheckCreate(ctx, "ComponentType", "broken-ct", boom)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "schema decode failed")
	})

	t.Run("PATCH_CAP ratchet rejects worsening and admits non-worsening even if cheap total cost rises", func(t *testing.T) {
		enforceChecker := cost.NewWebhookCostChecker(cost.WithMode(cost.ModeEnforce))
		makePatchEst := func(totalCost, patchOps uint64) cost.EstimateFunc {
			return func(...cost.Option) (cost.TemplateEstimate, error) {
				return cost.TemplateEstimate{
					TotalCost: totalCost,
					Verdict:   cost.VerdictOverBudget,
					Violations: []cost.Violation{{
						Key:    "template:patchCap",
						Kind:   cost.ViolationKindPatchCap,
						Actual: patchOps,
						Limit:  2500,
					}},
				}, nil
			}
		}

		// Worsening patch ops (3000 -> 3500) must be rejected with formatted counts.
		_, err := enforceChecker.CheckUpdate(ctx, "Trait", "heavy-patch",
			makePatchEst(100, 3000), makePatchEst(100, 3500))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "worst-case patch operations 3,500 exceeded patch limit 2,500 (old baseline: 3,000)")

		// Same patch ops (3000 -> 3000) with slightly higher (still under-budget) TotalCost (100 -> 200)
		// must be admitted by ratchet without claiming "200 <= 100".
		warnings, err := enforceChecker.CheckUpdate(ctx, "Trait", "heavy-patch",
			makePatchEst(100, 3000), makePatchEst(200, 3000))
		require.NoError(t, err)
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0], `Trait "heavy-patch" retained cost verdict OVER BUDGET (cost 200; allowed by ratchet)`)
	})

	t.Run("CheckUpdate gives new and old estimates separate timeout windows", func(t *testing.T) {
		checker := cost.NewWebhookCostChecker(
			cost.WithMode(cost.ModeEnforce),
			cost.WithTimeout(60*time.Millisecond),
		)
		slowOverBudget := func(...cost.Option) (cost.TemplateEstimate, error) {
			time.Sleep(40 * time.Millisecond)
			return cost.TemplateEstimate{
				TotalCost: 6_000_000,
				Verdict:   cost.VerdictOverBudget,
				Violations: []cost.Violation{{
					Key:    "template:budget",
					Kind:   cost.ViolationKindTotalBudget,
					Actual: 6_000_000,
					Limit:  5_000_000,
				}},
			}, nil
		}

		// 40ms + 40ms = 80ms > 60ms single window, but each side is < 60ms so ratchet must succeed.
		warnings, err := checker.CheckUpdate(ctx, "ComponentType", "slow-ct", slowOverBudget, slowOverBudget)
		require.NoError(t, err)
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0], "allowed by ratchet")
	})
}

func TestMetadataChanged(t *testing.T) {
	now := metav1.NewTime(time.Now())
	tests := []struct {
		name   string
		oldObj *v1alpha1.ComponentType
		newObj *v1alpha1.ComponentType
		want   bool
	}{
		{
			name:   "nil vs empty maps are semantically equal",
			oldObj: &v1alpha1.ComponentType{},
			newObj: &v1alpha1.ComponentType{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{}, Annotations: map[string]string{}}},
			want:   false,
		},
		{
			name:   "resourceVersion and generation bumps alone do not count as metadata change",
			oldObj: &v1alpha1.ComponentType{ObjectMeta: metav1.ObjectMeta{ResourceVersion: "1", Generation: 1}},
			newObj: &v1alpha1.ComponentType{ObjectMeta: metav1.ObjectMeta{ResourceVersion: "2", Generation: 2}},
			want:   false,
		},
		{
			name:   "label added",
			oldObj: &v1alpha1.ComponentType{},
			newObj: &v1alpha1.ComponentType{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"env": "prod"}}},
			want:   true,
		},
		{
			name:   "annotation modified",
			oldObj: &v1alpha1.ComponentType{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{"a": "1"}}},
			newObj: &v1alpha1.ComponentType{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{"a": "2"}}},
			want:   true,
		},
		{
			name:   "finalizer added",
			oldObj: &v1alpha1.ComponentType{},
			newObj: &v1alpha1.ComponentType{ObjectMeta: metav1.ObjectMeta{Finalizers: []string{"openchoreo.dev/cleanup"}}},
			want:   true,
		},
		{
			name:   "deletionTimestamp set",
			oldObj: &v1alpha1.ComponentType{},
			newObj: &v1alpha1.ComponentType{ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: &now}},
			want:   true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, cost.MetadataChanged(tc.oldObj, tc.newObj))
		})
	}
}
