// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package cost

// Test-only bridges for external integration tests in package cost_test that must import
// domain packages (e.g. internal/validation/component) without introducing an import cycle.
var (
	ExportNewDeclTypeCostEstimator = newDeclTypeCostEstimator
	ExportNewTypedAstNode          = newTypedAstNode
)
