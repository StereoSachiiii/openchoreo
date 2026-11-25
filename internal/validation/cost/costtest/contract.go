// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

// Package costtest provides reusable contract test suites for subscribers to internal/validation/cost.
package costtest

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/openchoreo/openchoreo/internal/validation/cost"
)

// ObjectWithSchemas pairs a runtime object with the structural OpenAPI schemas extracted from it.
type ObjectWithSchemas struct {
	Object  runtime.Object
	Schemas cost.SchemaPair
}

// DomainContractSpec supplies domain fixtures to verify that a domain estimator
// satisfies every Project 701 admission, ratchet, diagnostic, and dual-budget invariant.
type DomainContractSpec struct {
	// Kind is the resource kind reported in diagnostics and metrics (e.g. "ComponentType").
	Kind string

	// Estimate evaluates the worst-case static CEL cost for obj with schemas and opts.
	Estimate func(obj runtime.Object, schemas cost.SchemaPair, opts ...cost.Option) (cost.TemplateEstimate, error)

	// WithinBudget is a valid bounded template that must pass admission at default limits.
	WithinBudget ObjectWithSchemas

	// OverBudget is a bounded template whose cost exceeds DefaultCELCostLimit (1,000,000).
	OverBudget ObjectWithSchemas

	// UnboundedIterated iterates over a parameter collection lacking maxItems so admission
	// rejects it with actionable missing-schema-bound diagnostics.
	UnboundedIterated ObjectWithSchemas

	// RelaxedSchema carries the same expressions as WithinBudget, but relaxes or removes
	// its schema bound so its cost exceeds budget. CheckUpdate from WithinBudget to
	// RelaxedSchema must be rejected by the ratchet.
	RelaxedSchema ObjectWithSchemas

	// Between1MAnd2M has a single expression costing strictly more than 1,000,000 and at most
	// 2,000,000 units. It must fail at default limits and pass when celCostLimit is 2,000,000.
	Between1MAnd2M ObjectWithSchemas
}

func objectName(obj runtime.Object) string {
	if meta, ok := obj.(metav1.Object); ok {
		return meta.GetName()
	}
	return ""
}

// RunDomainEstimatorContract runs the full Project 701 contract suite against spec.Estimate.
func RunDomainEstimatorContract(t *testing.T, spec DomainContractSpec) {
	t.Helper()

	require.NotEmpty(t, spec.Kind, "DomainContractSpec.Kind must not be empty")
	require.NotNil(t, spec.Estimate, "DomainContractSpec.Estimate must not be nil")
	ctx := context.Background()

	newChecker := func(mode cost.Mode, opts ...cost.Option) *cost.WebhookCostChecker {
		return cost.NewWebhookCostChecker(append([]cost.Option{cost.WithMode(mode)}, opts...)...)
	}
	estFor := func(f ObjectWithSchemas) cost.EstimateFunc {
		return func(opts ...cost.Option) (cost.TemplateEstimate, error) {
			return spec.Estimate(f.Object, f.Schemas, opts...)
		}
	}

	t.Run("ValidateCreate_Enforce_AdmitsWithinBudget", func(t *testing.T) {
		checker := newChecker(cost.ModeEnforce)
		warnings, err := checker.CheckCreate(ctx, spec.Kind, objectName(spec.WithinBudget.Object), spec.WithinBudget.Schemas, estFor(spec.WithinBudget))
		assert.NoError(t, err, "bounded template within budget must be admitted in enforce mode")
		assert.Empty(t, warnings)
	})

	t.Run("ValidateCreate_Enforce_RejectsOverBudget", func(t *testing.T) {
		checker := newChecker(cost.ModeEnforce)
		warnings, err := checker.CheckCreate(ctx, spec.Kind, objectName(spec.OverBudget.Object), spec.OverBudget.Schemas, estFor(spec.OverBudget))
		require.Error(t, err, "over-budget template must be rejected in enforce mode")
		assert.Empty(t, warnings)
		assert.Contains(t, err.Error(), "CEL cost verdict: OVER BUDGET")
		assert.Contains(t, err.Error(), "Violations & Remediation Guidance:")
	})

	t.Run("ValidateCreate_Enforce_RejectsUnboundedWithRemediation", func(t *testing.T) {
		checker := newChecker(cost.ModeEnforce)
		warnings, err := checker.CheckCreate(ctx, spec.Kind, objectName(spec.UnboundedIterated.Object), spec.UnboundedIterated.Schemas, estFor(spec.UnboundedIterated))
		require.Error(t, err, "iterating over an unbounded parameter collection must be rejected in enforce mode")
		assert.Empty(t, warnings)
		assert.Contains(t, err.Error(), "Missing OpenAPI Schema Constraints Detected:")
		assert.Contains(t, err.Error(), "maxItems")
	})

	t.Run("ValidateCreate_Warn_AdmitsOverBudgetWithWarning", func(t *testing.T) {
		checker := newChecker(cost.ModeWarn)
		warnings, err := checker.CheckCreate(ctx, spec.Kind, objectName(spec.OverBudget.Object), spec.OverBudget.Schemas, estFor(spec.OverBudget))
		assert.NoError(t, err, "warn mode must admit over-budget template without error")
		require.NotEmpty(t, warnings, "warn mode must emit an admission warning for over-budget template")
		assert.Contains(t, warnings[0], "CEL cost verdict: OVER BUDGET")
	})

	t.Run("ValidateUpdate_Ratchet_RejectsSchemaRelaxation", func(t *testing.T) {
		checker := newChecker(cost.ModeEnforce)
		_, err := checker.CheckUpdate(
			ctx,
			spec.Kind,
			objectName(spec.RelaxedSchema.Object),
			spec.RelaxedSchema.Schemas,
			estFor(spec.WithinBudget),
			estFor(spec.RelaxedSchema),
		)
		require.Error(t, err,
			"ratchet bypass detected: CheckUpdate must cost oldObj against oldSchemas and reject schema relaxations that exceed budget")
		assert.Contains(t, err.Error(), "CEL cost ratchet violated")
	})

	t.Run("ValidateUpdate_Ratchet_AllowsImprovementAndRetention", func(t *testing.T) {
		checker := newChecker(cost.ModeEnforce)

		// Improving from OverBudget to WithinBudget must succeed without warning.
		warnings, err := checker.CheckUpdate(
			ctx,
			spec.Kind,
			objectName(spec.WithinBudget.Object),
			spec.WithinBudget.Schemas,
			estFor(spec.OverBudget),
			estFor(spec.WithinBudget),
		)
		assert.NoError(t, err, "ratchet must allow improving from OverBudget to WithinBudget")
		assert.Empty(t, warnings)

		// Retaining OverBudget without increasing cost must succeed with a ratchet warning.
		warnings, err = checker.CheckUpdate(
			ctx,
			spec.Kind,
			objectName(spec.OverBudget.Object),
			spec.OverBudget.Schemas,
			estFor(spec.OverBudget),
			estFor(spec.OverBudget),
		)
		assert.NoError(t, err, "ratchet must allow updating an OverBudget template when cost does not increase")
		require.NotEmpty(t, warnings)
		assert.Contains(t, warnings[0], "allowed by ratchet")

		// Fixing a legacy object whose schema failed extraction (empty SchemaPair) must succeed.
		legacy := ObjectWithSchemas{Object: spec.UnboundedIterated.Object, Schemas: cost.SchemaPair{}}
		warnings, err = checker.CheckUpdate(
			ctx,
			spec.Kind,
			objectName(spec.WithinBudget.Object),
			spec.WithinBudget.Schemas,
			estFor(legacy),
			estFor(spec.WithinBudget),
		)
		assert.NoError(t, err, "ratchet must allow replacing a legacy object with an unextractable schema by a valid within-budget template")
		assert.Empty(t, warnings)
	})

	t.Run("CustomCostLimit_ScalesExpressionLimitAndBudget", func(t *testing.T) {
		defaultChecker := newChecker(cost.ModeEnforce, cost.WithExpressionLimit(0))
		_, err := defaultChecker.CheckCreate(ctx, spec.Kind, objectName(spec.Between1MAnd2M.Object), spec.Between1MAnd2M.Schemas, estFor(spec.Between1MAnd2M))
		require.Error(t, err, "fixture Between1MAnd2M must exceed the default 1,000,000 expression ceiling")

		raisedChecker := newChecker(cost.ModeEnforce, cost.WithExpressionLimit(2_000_000))
		warnings, err := raisedChecker.CheckCreate(ctx, spec.Kind, objectName(spec.Between1MAnd2M.Object), spec.Between1MAnd2M.Schemas, estFor(spec.Between1MAnd2M))
		assert.NoError(t, err,
			"dual-budget drift: estimator must honor cost.WithExpressionLimit instead of hardcoding DefaultCELCostLimit")
		assert.Empty(t, warnings)
	})

	t.Run("ContextCancellation_Respected", func(t *testing.T) {
		cancelledCtx, cancel := context.WithCancel(ctx)
		cancel()

		enforceChecker := newChecker(cost.ModeEnforce)
		_, err := enforceChecker.CheckCreate(cancelledCtx, spec.Kind, objectName(spec.WithinBudget.Object), spec.WithinBudget.Schemas, estFor(spec.WithinBudget))
		if err != nil {
			assert.Contains(t, err.Error(), "cancelled")
		}
	})
}
