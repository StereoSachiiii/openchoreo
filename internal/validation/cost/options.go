// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package cost

import (
	"time"

	"github.com/openchoreo/openchoreo/internal/limits"
)

// Option configures a SpecEstimator or WebhookCostChecker.
type Option func(*budgetConfig)

// WithBudget sets the cumulative render budget. Zero means "derive from the expression limit"
// (limits.ReconcileBudget).
func WithBudget(budget uint64) Option {
	return func(c *budgetConfig) { c.budget = budget }
}

// WithExpressionLimit sets the per-expression cost ceiling. Zero means DefaultCELCostLimit.
func WithExpressionLimit(limit uint64) Option {
	return func(c *budgetConfig) { c.expressionLimit = limit }
}

// WithMode sets the webhook enforcement mode (off, warn, or enforce).
// Empty mode defaults to ModeWarn.
func WithMode(mode Mode) Option {
	return func(c *budgetConfig) { c.mode = mode }
}

// WithTimeout sets the watchdog execution deadline for webhook cost evaluation.
// Zero means DefaultCostTimeout (2s).
func WithTimeout(timeout time.Duration) Option {
	return func(c *budgetConfig) { c.timeout = timeout }
}

// budgetConfig holds the resolved ceilings and webhook checker settings.
type budgetConfig struct {
	expressionLimit uint64
	budget          uint64
	mode            Mode
	timeout         time.Duration
}

// resolveBudgetConfig applies opts and fills in defaults:
//   - expressionLimit defaults to DefaultCELCostLimit;
//   - budget defaults to limits.ReconcileBudget(expressionLimit)
//     (MaxCumulativeRenderBudget for the default expression limit).
func resolveBudgetConfig(opts []Option) budgetConfig {
	var c budgetConfig
	for _, opt := range opts {
		opt(&c)
	}
	if c.expressionLimit == 0 {
		c.expressionLimit = DefaultCELCostLimit
	}
	if c.budget == 0 {
		c.budget = limits.ReconcileBudget(c.expressionLimit)
	}
	return c
}
