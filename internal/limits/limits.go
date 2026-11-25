// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

// Package limits defines platform-wide compute, loop, and schema bounds.
package limits

// CEL Execution & Computational Budget Limits
const (
	// DefaultCELCostLimit is the computational ceiling for a single CEL expression.
	DefaultCELCostLimit uint64 = 1_000_000

	// RenderBudgetFactor scales the resolved per-expression cost limit into the cumulative render budget.
	RenderBudgetFactor uint64 = 5

	// MaxCumulativeRenderBudget is the total allowable compute across all expressions in a render pass.
	MaxCumulativeRenderBudget uint64 = DefaultCELCostLimit * RenderBudgetFactor

	// MaxListsRangeSize bounds lists.range so a single call cannot materialize an unbounded slice.
	MaxListsRangeSize int64 = 10_000
)

// ReconcileBudget returns the cumulative render budget given a per-expression cost limit.
// A zero limit resolves to DefaultCELCostLimit.
func ReconcileBudget(costLimit uint64) uint64 {
	if costLimit == 0 {
		costLimit = DefaultCELCostLimit
	}
	return costLimit * RenderBudgetFactor
}

// Loop & Fan-Out Expansion Limits
const (
	// MaxForEachItemsPerLoop is the maximum number of items any single forEach loop can expand to.
	// Calibrated empirically against live cluster contention (~13.5 ms materialization) to fit a 500 ms reconcile budget.
	MaxForEachItemsPerLoop uint64 = 500

	// MaxForEachItemsPerRender is the cumulative expansion cap across an entire render pass.
	// Calibrated to 2,500 (~56 ms materialization) to keep worst-case reconcile time under 500 ms.
	MaxForEachItemsPerRender uint64 = 2_500

	// MaxPatchOperations bounds the total number of rendered JSON Patch operations applied across all traits (~27.5 ms).
	MaxPatchOperations uint64 = 2_500
)

// Enforced Kubernetes & OpenChoreo CRD Context Bounds (single source of truth for reflect.go and cost estimators)
const (
	DefaultSchemaMaxItems      int64 = 2_500
	DefaultSchemaMaxProperties int64 = 2_500
	DefaultMapKeyMaxLength     int64 = 253

	MaxKubernetesNameLength    int64 = 253
	MaxDNSLabelLength          int64 = 63
	MaxMetadataPodSelectors    int64 = 8
	MaxContainerImageLength    int64 = 1_024
	MaxContainerCommands       int64 = 32
	MaxContainerArgs           int64 = 128
	MaxWorkloadEnvVars         int64 = 1_024
	MaxWorkloadFileVars        int64 = 256
	MaxConfigVolumeMounts      int64 = 512 // 256 config files + 256 secret files
	MaxWorkloadEndpoints       int64 = 128
	MaxEndpointVisibilities    int64 = 4
	MaxEndpointBackendRefs     int64 = 16
	MaxWorkloadDependencies    int64 = 50
	MaxEndpointResourcesPerEp  int64 = 256
	MaxContainerEnvFromEntries int64 = 2
	MaxEnvsByContainerEntries  int64 = 1
	MaxAppliedResources        int64 = 100
	MaxWorkflowExternalRefs    int64 = 100
)
