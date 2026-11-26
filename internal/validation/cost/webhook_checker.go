// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package cost

import (
	"context"
	"fmt"
	goruntime "runtime"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrlLog "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

var costLog = ctrlLog.Log.WithName("cel-cost-webhook")

// Mode determines the webhook enforcement mode (off, warn, or enforce).
type Mode string

const (
	ModeOff     Mode = "off"
	ModeWarn    Mode = "warn"
	ModeEnforce Mode = "enforce"
)

// ParseMode parses a webhook enforcement mode ("warn", "enforce", or "off").
// An empty string resolves to ModeWarn.
func ParseMode(raw string) (Mode, error) {
	switch Mode(strings.ToLower(strings.TrimSpace(raw))) {
	case "", ModeWarn:
		return ModeWarn, nil
	case ModeEnforce:
		return ModeEnforce, nil
	case ModeOff:
		return ModeOff, nil
	default:
		return "", fmt.Errorf("invalid CEL cost mode %q: must be one of %q, %q, or %q", raw, ModeWarn, ModeEnforce, ModeOff)
	}
}

// DefaultCostTimeout is the internal execution deadline for admission cost evaluation.
const DefaultCostTimeout = 2 * time.Second

// MetadataChanged reports whether labels, annotations, finalizers, or deletionTimestamp changed.
// Webhooks pair this with equality.Semantic.DeepEqual(old.Spec, new.Spec) to short-circuit
// metadata-only updates (e.g. finalizer removal or GitOps tracking annotations).
func MetadataChanged(oldMeta, newMeta metav1.Object) bool {
	return !equality.Semantic.DeepEqual(oldMeta.GetLabels(), newMeta.GetLabels()) ||
		!equality.Semantic.DeepEqual(oldMeta.GetAnnotations(), newMeta.GetAnnotations()) ||
		!equality.Semantic.DeepEqual(oldMeta.GetFinalizers(), newMeta.GetFinalizers()) ||
		!equality.Semantic.DeepEqual(oldMeta.GetDeletionTimestamp(), newMeta.GetDeletionTimestamp())
}

// WebhookCostChecker executes admission cost analysis and update ratchets.
// A nil receiver is safe to use and falls back to default mode, limits, and timeout.
type WebhookCostChecker struct {
	mode      Mode
	timeout   time.Duration
	exprLimit uint64
	budget    uint64
	sem       chan struct{}
}

// NewWebhookCostChecker creates a cost checker configured via opts.
// Defaults: ModeWarn, 2s timeout, DefaultCELCostLimit, MaxCumulativeRenderBudget.
func NewWebhookCostChecker(opts ...Option) *WebhookCostChecker {
	cfg := resolveBudgetConfig(opts)
	mode := cfg.mode
	switch mode {
	case ModeEnforce, ModeWarn, ModeOff:
	default:
		mode = ModeWarn
	}
	timeout := cfg.timeout
	if timeout <= 0 {
		timeout = DefaultCostTimeout
	}
	maxConcurrency := max(2*goruntime.GOMAXPROCS(0), 2)
	return &WebhookCostChecker{
		mode:      mode,
		timeout:   timeout,
		exprLimit: cfg.expressionLimit,
		budget:    cfg.budget,
		sem:       make(chan struct{}, maxConcurrency),
	}
}

func (c *WebhookCostChecker) resolve() *WebhookCostChecker {
	if c == nil || c.timeout <= 0 {
		return NewWebhookCostChecker()
	}
	return c
}

// runBounded executes fn in a goroutine guarded by the concurrency semaphore, ctx cancellation,
// watchdog timeout, and panic recovery.
func runBounded(ctx context.Context, timeout time.Duration, sem chan struct{}, fn func() error) (validationOutcome, error) {
	if err := ctx.Err(); err != nil {
		return outcomeTimeout, fmt.Errorf("CEL cost analysis cancelled: %w", err)
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	if sem != nil {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			return outcomeTimeout, fmt.Errorf("CEL cost analysis cancelled: %w", ctx.Err())
		case <-timer.C:
			return outcomeSaturated, fmt.Errorf("CEL cost analysis failed: evaluation deadline of %v exceeded", timeout)
		}
	}

	done := make(chan error, 1)
	go func() {
		if sem != nil {
			defer func() { <-sem }()
		}
		defer func() {
			if r := recover(); r != nil {
				done <- fmt.Errorf("panic during cost analysis: %v", r)
			}
		}()
		done <- fn()
	}()

	select {
	case <-ctx.Done():
		return outcomeTimeout, fmt.Errorf("CEL cost analysis cancelled: %w", ctx.Err())
	case <-timer.C:
		return outcomeTimeout, fmt.Errorf("CEL cost analysis failed: evaluation deadline of %v exceeded", timeout)
	case err := <-done:
		if err != nil {
			return outcomeError, fmt.Errorf("CEL cost analysis failed: %w", err)
		}
		return "", nil
	}
}

func (c *WebhookCostChecker) handleRunFailure(kind string, start time.Time, warnings admission.Warnings, outcome validationOutcome, err error) (admission.Warnings, error) {
	recordValidation(kind, c.mode, outcome, time.Since(start))
	if c.mode == ModeEnforce {
		return warnings, err
	}
	return append(warnings, fmt.Sprintf("CEL cost analysis skipped: %v", err)), nil
}

func (c *WebhookCostChecker) logAdmissionWarning(kind, name string, outcome validationOutcome, warnings admission.Warnings) {
	if len(warnings) == 0 {
		return
	}
	costLog.Info("CEL cost admission warning",
		"kind", kind,
		"name", name,
		"mode", c.mode,
		"outcome", outcome,
		"warnings", warnings,
	)
}

// CheckCreate evaluates worst-case static compute cost upon resource creation.
// When mode is ModeOff, it returns nil, nil immediately without calling estimate.
func (c *WebhookCostChecker) CheckCreate(
	ctx context.Context,
	kind, name string,
	schemas SchemaPair,
	estimate EstimateFunc,
) (admission.Warnings, error) {
	c = c.resolve()
	if c.mode == ModeOff {
		return nil, nil
	}
	if estimate == nil {
		return nil, fmt.Errorf("admission cost checker has no estimator configured")
	}

	var warnings admission.Warnings
	start := time.Now()
	estOpts := []Option{WithExpressionLimit(c.exprLimit), WithBudget(c.budget)}

	var est TemplateEstimate
	if outcome, err := runBounded(ctx, c.timeout, c.sem, func() error {
		var err error
		est, err = estimate(estOpts...)
		return err
	}); err != nil {
		return c.handleRunFailure(kind, start, warnings, outcome, err)
	}

	outcome := outcomeForVerdict(est.Verdict)
	recordValidation(kind, c.mode, outcome, time.Since(start))
	warnings = append(warnings, forEachCapWarnings(est, schemas)...)

	if est.Verdict == VerdictWithinBudget {
		c.logAdmissionWarning(kind, name, outcome, warnings)
		return warnings, nil
	}

	msg := fmt.Sprintf("%s %q CEL cost verdict: %s (estimated cost %d / budget %d)",
		kind, name, est.Verdict, est.TotalCost, c.budget)
	if diag := formatCostDiagnosticsWithSchema(c.exprLimit, c.budget, est, schemas); diag != "" {
		msg = fmt.Sprintf("%s\n%s", msg, diag)
	}

	if c.mode == ModeEnforce {
		return warnings, fmt.Errorf("%s", msg)
	}
	warnings = append(warnings, msg)
	c.logAdmissionWarning(kind, name, outcome, warnings)
	return warnings, nil
}

// CheckUpdate evaluates worst-case static compute cost upon resource update using the non-increasing ratchet.
// When mode is ModeOff, it returns nil, nil immediately without calling estimateNew or estimateOld.
// estimateOld is called lazily only if estimateNew is not VerdictWithinBudget.
func (c *WebhookCostChecker) CheckUpdate(
	ctx context.Context,
	kind, name string,
	newSchemas SchemaPair,
	estimateOld, estimateNew EstimateFunc,
) (admission.Warnings, error) {
	c = c.resolve()
	if c.mode == ModeOff {
		return nil, nil
	}
	if estimateOld == nil || estimateNew == nil {
		return nil, fmt.Errorf("admission cost checker has no estimator configured")
	}

	var warnings admission.Warnings
	start := time.Now()
	estOpts := []Option{WithExpressionLimit(c.exprLimit), WithBudget(c.budget)}

	var oldEst, newEst TemplateEstimate
	if outcome, err := runBounded(ctx, c.timeout, c.sem, func() error {
		var err error
		newEst, err = estimateNew(estOpts...)
		if err != nil {
			return err
		}
		if newEst.Verdict == VerdictWithinBudget {
			return nil
		}
		oldEst, err = estimateOld(estOpts...)
		return err
	}); err != nil {
		return c.handleRunFailure(kind, start, warnings, outcome, err)
	}

	warnings = append(warnings, forEachCapWarnings(newEst, newSchemas)...)

	if newEst.Verdict == VerdictWithinBudget {
		recordValidation(kind, c.mode, outcomeWithinBudget, time.Since(start))
		c.logAdmissionWarning(kind, name, outcomeWithinBudget, warnings)
		return warnings, nil
	}

	allowed, warnMsg, violMsg := judgeRatchet(kind, name, oldEst, newEst, c.budget)
	if allowed {
		if warnMsg != "" {
			recordValidation(kind, c.mode, outcomeRatcheted, time.Since(start))
			warnings = append(warnings, warnMsg)
			c.logAdmissionWarning(kind, name, outcomeRatcheted, warnings)
			return warnings, nil
		}
		recordValidation(kind, c.mode, outcomeWithinBudget, time.Since(start))
		c.logAdmissionWarning(kind, name, outcomeWithinBudget, warnings)
		return warnings, nil
	}

	outcome := outcomeForVerdict(newEst.Verdict)
	recordValidation(kind, c.mode, outcome, time.Since(start))
	if diag := formatCostDiagnosticsWithSchema(c.exprLimit, c.budget, newEst, newSchemas); diag != "" {
		violMsg = fmt.Sprintf("%s\n%s", violMsg, diag)
	}

	if c.mode == ModeEnforce {
		return warnings, fmt.Errorf("%s", violMsg)
	}
	warnings = append(warnings, violMsg)
	c.logAdmissionWarning(kind, name, outcome, warnings)
	return warnings, nil
}

// forEachCapWarnings emits non-blocking admission warnings when a resource's forEach loop
// iterates over an author-defined schema field (parameters / environmentConfigs) whose
// declared bound exceeds the runtime per-loop cap (MaxForEachItemsPerLoop).
func forEachCapWarnings(est TemplateEstimate, schemas SchemaPair) admission.Warnings {
	var warnings admission.Warnings
	for _, r := range est.Resources {
		if !r.ForEachCapExceeded {
			continue
		}
		expr, ok := authorSchemaForEachExpr(r)
		if !ok {
			continue
		}
		if explicitBound, hasBound := lookupExplicitSchemaBound(schemas, expr); hasBound {
			warnings = append(warnings, fmt.Sprintf(
				"resource %q forEach iterates over %q whose schema bound (%d) exceeds the runtime per-loop cap (%d); rendering will fail if more than %d items are provided",
				r.ID, expr, explicitBound, MaxForEachItemsPerLoop, MaxForEachItemsPerLoop,
			))
		} else {
			warnings = append(warnings, fmt.Sprintf(
				"resource %q forEach iterates over %q whose schema bound exceeds the runtime per-loop cap (%d); rendering will fail if more than %d items are provided",
				r.ID, expr, MaxForEachItemsPerLoop, MaxForEachItemsPerLoop,
			))
		}
	}
	return warnings
}

func authorSchemaForEachExpr(r ResourceEstimate) (string, bool) {
	for _, expr := range r.Expressions {
		if strings.HasSuffix(expr.FieldPath, ".forEach") {
			if strings.HasPrefix(expr.Expression, "parameters.") ||
				strings.HasPrefix(expr.Expression, "environmentConfigs.") {
				return expr.Expression, true
			}
		}
	}
	return "", false
}

func lookupExplicitSchemaBound(schemas SchemaPair, expr string) (int64, bool) {
	pathExpr := expr
	if idx := strings.IndexByte(pathExpr, '('); idx != -1 {
		if dot := strings.LastIndexByte(pathExpr[:idx], '.'); dot != -1 {
			pathExpr = pathExpr[:dot]
		}
	}
	parts := strings.Split(pathExpr, ".")
	if len(parts) < 2 {
		return 0, false
	}

	cur := schemas.Parameters
	if parts[0] == rootEnvironmentConfigs {
		cur = schemas.EnvironmentConfigs
	}
	if cur == nil {
		return 0, false
	}
	for _, seg := range parts[1:] {
		next, ok := cur.Properties[seg]
		if !ok {
			return 0, false
		}
		cp := next
		cur = &cp
	}
	if cur.ValueValidation == nil {
		return 0, false
	}
	if cur.ValueValidation.MaxItems != nil {
		return *cur.ValueValidation.MaxItems, true
	}
	if cur.ValueValidation.MaxProperties != nil {
		return *cur.ValueValidation.MaxProperties, true
	}
	return 0, false
}
