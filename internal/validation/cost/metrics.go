// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package cost

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

// validationOutcome classifies the operational outcome of a webhook cost validation.
type validationOutcome string

const (
	outcomeWithinBudget  validationOutcome = "within_budget"
	outcomeOverBudget    validationOutcome = "over_budget"
	outcomeUnknownBounds validationOutcome = "unknown_bounds"
	outcomeRatcheted     validationOutcome = "ratcheted"
	outcomeTimeout       validationOutcome = "timeout"
	outcomeSaturated     validationOutcome = "saturated"
	outcomeError         validationOutcome = "error"
)

var (
	// ValidationTotal counts webhook cost validations by kind, mode, and operational outcome
	// (including timeout and semaphore saturation) to support data-driven warn -> enforce rollouts.
	ValidationTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "openchoreo_cel_cost_validation_total",
			Help: "Total number of admission CEL cost validations by resource kind, mode, and outcome.",
		},
		[]string{"kind", "mode", "outcome"},
	)

	// ValidationDurationSeconds observes static CEL cost validation latency by resource kind.
	ValidationDurationSeconds = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "openchoreo_cel_cost_validation_duration_seconds",
			Help:    "Duration of admission CEL cost validations in seconds.",
			Buckets: []float64{0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1.0, 2.0},
		},
		[]string{"kind"},
	)
)

func init() {
	metrics.Registry.MustRegister(
		ValidationTotal,
		ValidationDurationSeconds,
	)
}

func recordValidation(kind string, mode Mode, outcome validationOutcome, duration time.Duration) {
	ValidationTotal.WithLabelValues(kind, string(mode), string(outcome)).Inc()
	ValidationDurationSeconds.WithLabelValues(kind).Observe(duration.Seconds())
}

func outcomeForVerdict(v Verdict) validationOutcome {
	switch v {
	case VerdictWithinBudget:
		return outcomeWithinBudget
	case VerdictOverBudget:
		return outcomeOverBudget
	default:
		return outcomeUnknownBounds
	}
}
