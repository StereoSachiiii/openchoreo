// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

// Package cost implements static and runtime CEL cost evaluation, bounds checking, and ratchets.
package cost

import (
	apiextschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"

	"github.com/openchoreo/openchoreo/internal/limits"
)

// SchemaPair bundles the structural OpenAPI schemas extracted from a single template object.
type SchemaPair struct {
	Parameters         *apiextschema.Structural
	EnvironmentConfigs *apiextschema.Structural
}

// EstimateFunc computes a TemplateEstimate for a concrete template object using the provided options.
type EstimateFunc func(opts ...Option) (TemplateEstimate, error)

// Runtime render and loop budget constants.
const (
	DefaultCELCostLimit              = limits.DefaultCELCostLimit
	MaxCumulativeRenderBudget        = limits.MaxCumulativeRenderBudget
	MaxForEachItemsPerLoop           = limits.MaxForEachItemsPerLoop
	MaxForEachItemsPerRender         = limits.MaxForEachItemsPerRender
	InterpolationBaseCharge   uint64 = 1
)

const (
	schemaTypeArray        = "array"
	rootParameters         = "parameters"
	rootEnvironmentConfigs = "environmentConfigs"
)

// Verdict denotes the static cost classification of an expression, resource, or template.
type Verdict string

const (
	VerdictWithinBudget Verdict = "WITHIN BUDGET"
	VerdictOverBudget   Verdict = "OVER BUDGET"
	VerdictUnknown      Verdict = "UNKNOWN"
)

// budgetVerdict classifies a cost against a ceiling.
//
// Precedence: UNKNOWN (genuinely unestimatable) wins over OVER BUDGET, which wins over
// WITHIN BUDGET. Saturated uint64 costs (math.MaxUint64) are known costs exceeding ceiling
// and therefore classify as OVER BUDGET, not UNKNOWN.
func budgetVerdict(costVal uint64, unknown bool, ceiling uint64, anyOverBudget bool) Verdict {
	if unknown {
		return VerdictUnknown
	}
	if anyOverBudget || costVal > ceiling {
		return VerdictOverBudget
	}
	return VerdictWithinBudget
}

// ExpressionEstimate holds the static estimate for a single CEL expression.
type ExpressionEstimate struct {
	FieldPath  string
	Expression string
	Cost       uint64
	Verdict    Verdict
}

// ResourceEstimate contains the aggregated cost estimate for a single ResourceTemplate.
type ResourceEstimate struct {
	ID                 string
	TotalCost          uint64
	LoopBound          uint64
	ForEachCapExceeded bool
	Verdict            Verdict
	Expressions        []ExpressionEstimate
}

// TemplateEstimate contains the aggregate cost analysis for an entire template CR.
type TemplateEstimate struct {
	TotalCost              uint64
	TotalForEachExpansions uint64
	Verdict                Verdict
	Resources              []ResourceEstimate
}
