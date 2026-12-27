// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package cost_test

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiextschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/openriti-platform/openriti/api/v1alpha1"
	"github.com/openriti-platform/openriti/internal/validation/component"
	"github.com/openriti-platform/openriti/internal/validation/cost"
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
		assert.Contains(t, strings.Join(warnings, "\n"), `worst-case forEach expansions (12,000) exceeded render cap (10,000)`)
		for _, w := range warnings {
			assert.NotContains(t, w, "\n")
			assert.LessOrEqual(t, len(w), 240)
		}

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

	t.Run("semaphore exhaustion fails fast with TooManyRequests in enforce mode", func(t *testing.T) {
		checker := cost.NewWebhookCostChecker(
			cost.WithMode(cost.ModeEnforce),
			cost.WithTimeout(2*time.Second),
		)
		release := make(chan struct{})
		started := make(chan struct{}, 4)
		var blocking cost.EstimateFunc = func(...cost.Option) (cost.TemplateEstimate, error) {
			started <- struct{}{}
			<-release
			return cost.TemplateEstimate{Verdict: cost.VerdictWithinBudget}, nil
		}

		var wg sync.WaitGroup
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, _ = checker.CheckCreate(ctx, "ComponentType", "busy", blocking)
			}()
			<-started
		}

		start := time.Now()
		_, err := checker.CheckCreate(ctx, "ComponentType", "overflow", blocking)
		elapsed := time.Since(start)
		close(release)
		wg.Wait()

		require.Error(t, err)
		assert.True(t, apierrors.IsTooManyRequests(err), "expected 429 TooManyRequests, got: %v", err)
		assert.Less(t, elapsed, time.Second, "must fail fast on acquire timeout rather than waiting full 1s watchdog")
	})

	t.Run("shared semaphore throttles across separate checkers", func(t *testing.T) {
		sharedSem := make(chan struct{}, 1)
		c1 := cost.NewWebhookCostChecker(cost.WithMode(cost.ModeEnforce), cost.WithTimeout(time.Second), cost.WithSemaphore(sharedSem))
		c2 := cost.NewWebhookCostChecker(cost.WithMode(cost.ModeEnforce), cost.WithTimeout(time.Second), cost.WithSemaphore(sharedSem))

		release := make(chan struct{})
		started := make(chan struct{}, 1)
		var blocking cost.EstimateFunc = func(...cost.Option) (cost.TemplateEstimate, error) {
			started <- struct{}{}
			<-release
			return cost.TemplateEstimate{Verdict: cost.VerdictWithinBudget}, nil
		}

		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = c1.CheckCreate(ctx, "ComponentType", "a", blocking)
		}()
		<-started

		_, err := c2.CheckCreate(ctx, "Trait", "b", blocking)
		close(release)
		wg.Wait()

		require.Error(t, err)
		assert.True(t, apierrors.IsTooManyRequests(err), "second checker sharing semaphore must receive 429")
	})

	t.Run("per-webhook cap prevents one kind from starving other kinds on shared semaphore", func(t *testing.T) {
		sharedSem := make(chan struct{}, cost.DefaultMaxConcurrentEstimations)
		ctChecker := cost.NewWebhookCostChecker(cost.WithMode(cost.ModeEnforce), cost.WithTimeout(time.Second), cost.WithSemaphore(sharedSem))
		traitChecker := cost.NewWebhookCostChecker(cost.WithMode(cost.ModeEnforce), cost.WithTimeout(time.Second), cost.WithSemaphore(sharedSem))

		release := make(chan struct{})
		started := make(chan struct{}, cost.DefaultMaxConcurrentPerWebhook)
		var blocking cost.EstimateFunc = func(...cost.Option) (cost.TemplateEstimate, error) {
			started <- struct{}{}
			<-release
			return cost.TemplateEstimate{Verdict: cost.VerdictWithinBudget}, nil
		}
		var fast cost.EstimateFunc = func(...cost.Option) (cost.TemplateEstimate, error) {
			return cost.TemplateEstimate{Verdict: cost.VerdictWithinBudget}, nil
		}

		var wg sync.WaitGroup
		for range cost.DefaultMaxConcurrentPerWebhook {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, _ = ctChecker.CheckCreate(ctx, "ComponentType", "slow", blocking)
			}()
			<-started
		}

		// 3rd ComponentType hits the per-webhook cap (2) and fails fast with 429.
		_, ctErr := ctChecker.CheckCreate(ctx, "ComponentType", "overflow", fast)
		require.Error(t, ctErr)
		assert.True(t, apierrors.IsTooManyRequests(ctErr), "3rd request on same webhook must hit per-webhook cap")

		// Trait still has 2 free global slots and must succeed immediately.
		_, traitErr := traitChecker.CheckCreate(ctx, "Trait", "ok", fast)
		close(release)
		wg.Wait()
		require.NoError(t, traitErr, "other webhook kinds must not be starved by one saturated kind")
	})

	t.Run("failed global semaphore acquisition releases localSem without leaking slots", func(t *testing.T) {
		// Global cap 2; traitChecker fills both global slots so ctChecker fails on globalSem.
		sharedSem := make(chan struct{}, 2)
		traitChecker := cost.NewWebhookCostChecker(cost.WithMode(cost.ModeEnforce), cost.WithTimeout(time.Second), cost.WithSemaphore(sharedSem))
		ctChecker := cost.NewWebhookCostChecker(cost.WithMode(cost.ModeEnforce), cost.WithTimeout(time.Second), cost.WithSemaphore(sharedSem))

		release := make(chan struct{})
		started := make(chan struct{}, 2)
		var blocking cost.EstimateFunc = func(...cost.Option) (cost.TemplateEstimate, error) {
			started <- struct{}{}
			<-release
			return cost.TemplateEstimate{Verdict: cost.VerdictWithinBudget}, nil
		}

		var wg sync.WaitGroup
		for range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, _ = traitChecker.CheckCreate(ctx, "Trait", "busy", blocking)
			}()
			<-started
		}

		// Two ctChecker attempts fail on globalSem; neither may leak ctChecker.localSem.
		for range 2 {
			_, err := ctChecker.CheckCreate(ctx, "ComponentType", "blocked-global", blocking)
			require.Error(t, err)
			assert.True(t, apierrors.IsTooManyRequests(err))
		}
		close(release)
		wg.Wait()

		// Now globalSem is empty: 2 concurrent ctChecker calls must both succeed (proving 0 leaked localSem slots).
		release2 := make(chan struct{})
		started2 := make(chan struct{}, 2)
		var blocking2 cost.EstimateFunc = func(...cost.Option) (cost.TemplateEstimate, error) {
			started2 <- struct{}{}
			<-release2
			return cost.TemplateEstimate{Verdict: cost.VerdictWithinBudget}, nil
		}
		errs := make(chan error, 2)
		for range 2 {
			go func() {
				_, err := ctChecker.CheckCreate(ctx, "ComponentType", "after-release", blocking2)
				errs <- err
			}()
		}
		<-started2
		<-started2
		close(release2)
		assert.NoError(t, <-errs)
		assert.NoError(t, <-errs)
	})

	t.Run("unbuffered WithSemaphore does not deadlock", func(t *testing.T) {
		unbuffered := make(chan struct{})
		checker := cost.NewWebhookCostChecker(cost.WithMode(cost.ModeEnforce), cost.WithTimeout(time.Second), cost.WithSemaphore(unbuffered))
		_, err := checker.CheckCreate(ctx, "ComponentType", "ok", func(...cost.Option) (cost.TemplateEstimate, error) {
			return cost.TemplateEstimate{Verdict: cost.VerdictWithinBudget}, nil
		})
		require.NoError(t, err)
	})

	t.Run("saturated regression messages never print finite cost below budget or unbounded vs unbounded", func(t *testing.T) {
		checker := cost.NewWebhookCostChecker(cost.WithMode(cost.ModeEnforce))
		budgetViol := cost.Violation{Key: "template:budget", Kind: cost.ViolationKindTotalBudget, Actual: math.MaxUint64, Limit: cost.DefaultCELRenderBudget}

		oldSat := func(...cost.Option) (cost.TemplateEstimate, error) {
			return cost.TemplateEstimate{
				Verdict: cost.VerdictOverBudget, TotalCost: math.MaxUint64,
				BoundedTotalCost: 400, UnboundedCount: 1, Violations: []cost.Violation{budgetViol},
			}, nil
		}
		newFiniteGrowth := func(...cost.Option) (cost.TemplateEstimate, error) {
			return cost.TemplateEstimate{
				Verdict: cost.VerdictOverBudget, TotalCost: math.MaxUint64,
				BoundedTotalCost: 500, UnboundedCount: 1, Violations: []cost.Violation{budgetViol},
			}, nil
		}
		_, err := checker.CheckUpdate(ctx, "ComponentType", "sat-finite", oldSat, newFiniteGrowth)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "bounded cost regressed from 400 to 500 while template is already over budget")
		assert.NotContains(t, err.Error(), "exceeded budget 2,000,000")

		newUnboundedGrowth := func(...cost.Option) (cost.TemplateEstimate, error) {
			return cost.TemplateEstimate{
				Verdict: cost.VerdictOverBudget, TotalCost: math.MaxUint64,
				BoundedTotalCost: 400, UnboundedCount: 2, Violations: []cost.Violation{budgetViol},
			}, nil
		}
		_, err = checker.CheckUpdate(ctx, "ComponentType", "sat-unbounded", oldSat, newUnboundedGrowth)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "template added new unbounded expressions while already over budget")
	})

	t.Run("CheckUpdate shares one deadline across new and old estimates", func(t *testing.T) {
		checker := cost.NewWebhookCostChecker(cost.WithMode(cost.ModeEnforce), cost.WithTimeout(120*time.Millisecond))
		overEst := cost.TemplateEstimate{
			TotalCost: cost.DefaultCELRenderBudget + 1,
			Verdict:   cost.VerdictOverBudget,
		}
		slow := func(d time.Duration) cost.EstimateFunc {
			return func(...cost.Option) (cost.TemplateEstimate, error) {
				time.Sleep(d)
				return overEst, nil
			}
		}
		_, err := checker.CheckUpdate(ctx, "ComponentType", "shared-deadline", slow(80*time.Millisecond), slow(80*time.Millisecond))
		require.Error(t, err)
		assert.ErrorIs(t, err, context.DeadlineExceeded, "combined 160ms must exceed shared 120ms deadline")
	})

	t.Run("CheckUpdate filters diagnostics to regressions and formats saturated regressions cleanly", func(t *testing.T) {
		checker := cost.NewWebhookCostChecker(cost.WithMode(cost.ModeEnforce))
		legacy := cost.Violation{
			Key:        "expr:old:spec.legacy",
			Kind:       cost.ViolationKindExprOverBudget,
			ResourceID: "old",
			FieldPath:  "spec.legacy",
			Expression: "parameters.legacy",
			Actual:     cost.DefaultCELExpressionLimit + 10,
			Limit:      cost.DefaultCELExpressionLimit,
		}
		newViol := cost.Violation{
			Key:        "expr:new:spec.regressed",
			Kind:       cost.ViolationKindExprOverBudget,
			ResourceID: "new",
			FieldPath:  "spec.regressed",
			Expression: "parameters.regressed",
			Actual:     cost.DefaultCELExpressionLimit + 50,
			Limit:      cost.DefaultCELExpressionLimit,
		}
		oldFn := func(...cost.Option) (cost.TemplateEstimate, error) {
			return cost.TemplateEstimate{
				Verdict:    cost.VerdictOverBudget,
				TotalCost:  cost.DefaultCELExpressionLimit + 10,
				Violations: []cost.Violation{legacy},
			}, nil
		}
		newFn := func(...cost.Option) (cost.TemplateEstimate, error) {
			return cost.TemplateEstimate{
				Verdict:    cost.VerdictOverBudget,
				TotalCost:  cost.DefaultCELExpressionLimit + 50,
				Violations: []cost.Violation{legacy, newViol},
			}, nil
		}
		_, err := checker.CheckUpdate(ctx, "ComponentType", "filtered", oldFn, newFn)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "spec.regressed")
		assert.NotContains(t, err.Error(), "spec.legacy", "pre-existing ratcheted violations must be excluded from regression diagnostics")
	})

	t.Run("CheckUpdate header indicates additional regressions when multiple exist", func(t *testing.T) {
		checker := cost.NewWebhookCostChecker(cost.WithMode(cost.ModeEnforce))
		reg1 := cost.Violation{
			Key: "expr:r1:spec.a", Kind: cost.ViolationKindExprOverBudget,
			ResourceID: "r1", FieldPath: "spec.a", Expression: "a",
			Actual: cost.DefaultCELExpressionLimit + 10, Limit: cost.DefaultCELExpressionLimit,
		}
		reg2 := cost.Violation{
			Key: "expr:r2:spec.b", Kind: cost.ViolationKindExprOverBudget,
			ResourceID: "r2", FieldPath: "spec.b", Expression: "b",
			Actual: cost.DefaultCELExpressionLimit + 20, Limit: cost.DefaultCELExpressionLimit,
		}
		oldFn := func(...cost.Option) (cost.TemplateEstimate, error) {
			return cost.TemplateEstimate{Verdict: cost.VerdictWithinBudget, TotalCost: 10}, nil
		}
		newFn := func(...cost.Option) (cost.TemplateEstimate, error) {
			return cost.TemplateEstimate{
				Verdict:    cost.VerdictOverBudget,
				TotalCost:  cost.DefaultCELExpressionLimit * 2,
				Violations: []cost.Violation{reg1, reg2},
			}, nil
		}
		_, err := checker.CheckUpdate(ctx, "ComponentType", "multi-reg", oldFn, newFn)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "(+1 more)")
		assert.Contains(t, err.Error(), "spec.a")
		assert.Contains(t, err.Error(), "spec.b")
	})

	t.Run("CheckUpdate saturated bounded cost equal to budget formats as bounded regression", func(t *testing.T) {
		checker := cost.NewWebhookCostChecker(cost.WithMode(cost.ModeEnforce))
		budgetViol := cost.Violation{
			Key:    "template:budget",
			Kind:   cost.ViolationKindTotalBudget,
			Actual: math.MaxUint64,
			Limit:  cost.DefaultCELRenderBudget,
		}
		oldFn := func(...cost.Option) (cost.TemplateEstimate, error) {
			return cost.TemplateEstimate{
				Verdict:          cost.VerdictOverBudget,
				TotalCost:        math.MaxUint64,
				BoundedTotalCost: cost.DefaultCELRenderBudget - 10,
				UnboundedCount:   1,
				Violations:       []cost.Violation{budgetViol},
			}, nil
		}
		newFn := func(...cost.Option) (cost.TemplateEstimate, error) {
			return cost.TemplateEstimate{
				Verdict:          cost.VerdictOverBudget,
				TotalCost:        math.MaxUint64,
				BoundedTotalCost: cost.DefaultCELRenderBudget,
				UnboundedCount:   1,
				Violations:       []cost.Violation{budgetViol},
			}, nil
		}
		_, err := checker.CheckUpdate(ctx, "ComponentType", "sat-eq", oldFn, newFn)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "bounded cost regressed")
		assert.NotContains(t, err.Error(), "exceeded budget")
	})

	t.Run("splitAdmissionWarnings stays within total byte limit when truncated", func(t *testing.T) {
		checker := cost.NewWebhookCostChecker(cost.WithMode(cost.ModeWarn))
		var viols []cost.Violation
		for i := range 40 {
			viols = append(viols, cost.Violation{
				Key:        "expr:r:f",
				Kind:       cost.ViolationKindExprOverBudget,
				ResourceID: "res",
				FieldPath:  strings.Repeat("a", 120) + string(rune('0'+i%10)),
				Expression: "${" + strings.Repeat("x", 120) + "}",
				Actual:     3_000_000,
				Limit:      2_000_000,
			})
		}
		fn := func(...cost.Option) (cost.TemplateEstimate, error) {
			return cost.TemplateEstimate{
				Verdict:    cost.VerdictOverBudget,
				TotalCost:  120_000_000,
				Violations: viols,
			}, nil
		}
		warnings, err := checker.CheckCreate(ctx, "ComponentType", "huge-warn", fn)
		require.NoError(t, err)
		require.NotEmpty(t, warnings)
		total := 0
		for _, w := range warnings {
			total += len(w)
		}
		assert.LessOrEqual(t, total, 3800, "total warning header bytes must stay within 3800 when truncated")
	})
}
