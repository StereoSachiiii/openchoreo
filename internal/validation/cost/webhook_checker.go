// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package cost

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/prometheus/client_golang/prometheus"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	ctrlLog "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/openchoreo/openchoreo/internal/limits"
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
const DefaultCostTimeout = 1 * time.Second

// DefaultMaxConcurrentEstimations caps simultaneous static cost goroutines pod-wide
// when shared via WithSemaphore. DefaultMaxConcurrentPerWebhook caps any single webhook
// kind inside that pod-wide pool so one noisy CRD cannot starve all other webhooks.
const (
	DefaultMaxConcurrentEstimations = 4
	DefaultMaxConcurrentPerWebhook  = 2
	defaultAcquireTimeout           = 200 * time.Millisecond
)

const (
	maxAdmissionWarningLineBytes  = 240
	maxAdmissionWarningTotalBytes = 3800
	truncatedAdmissionWarningLine = "... (additional warnings truncated; see controller logs)"
)

// splitAdmissionWarnings formats a multi-line diagnostic into single-line Kubernetes
// Warning headers within kube-apiserver's per-warning (256 B) and total (4 KiB) limits.
func splitAdmissionWarnings(msg string) admission.Warnings {
	var warnings admission.Warnings
	totalBytes := 0
	for raw := range strings.SplitSeq(msg, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		if len(line) > maxAdmissionWarningLineBytes {
			line = truncateUTF8(line, maxAdmissionWarningLineBytes)
		}
		if totalBytes+len(line) > maxAdmissionWarningTotalBytes {
			warnings = append(warnings, truncatedAdmissionWarningLine)
			break
		}
		warnings = append(warnings, line)
		totalBytes += len(line)
	}
	return warnings
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	n := maxBytes - 3
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "..."
}

// Prometheus metrics for admission CEL cost evaluation.
var (
	ValidationTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "openchoreo_cel_cost_validation_total",
			Help: "Total number of admission CEL cost validations by resource kind, mode, and outcome.",
		},
		[]string{"kind", "mode", "outcome"},
	)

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

func recordValidation(kind string, mode Mode, outcome string, duration time.Duration) {
	ValidationTotal.WithLabelValues(kind, string(mode), outcome).Inc()
	ValidationDurationSeconds.WithLabelValues(kind).Observe(duration.Seconds())
}

func outcomeForVerdict(v Verdict) string {
	if v == VerdictWithinBudget {
		return "within_budget"
	}
	return "over_budget"
}

func outcomeForError(err error) string {
	if apierrors.IsTooManyRequests(err) {
		return "throttled"
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return "timeout"
	}
	return "error"
}

// WebhookCostChecker executes admission cost analysis and update ratchets.
type WebhookCostChecker struct {
	mode           Mode
	timeout        time.Duration
	limits         limits.CELExecutionLimits
	budget         uint64
	localSem       chan struct{}
	globalSem      chan struct{}
	schemaDefaults limits.SchemaDefaults
}

// NewWebhookCostChecker creates a cost checker configured via opts.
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
	var localSem, globalSem chan struct{}
	if cfg.sem != nil && cap(cfg.sem) > 0 {
		globalSem = cfg.sem
		localSem = make(chan struct{}, min(DefaultMaxConcurrentPerWebhook, cap(cfg.sem)))
	} else {
		localSem = make(chan struct{}, DefaultMaxConcurrentEstimations)
	}
	return &WebhookCostChecker{
		mode:           mode,
		timeout:        timeout,
		limits:         cfg.limits,
		budget:         cfg.budget,
		localSem:       localSem,
		globalSem:      globalSem,
		schemaDefaults: cfg.schemaDefaults,
	}
}

// SchemaDefaults returns the configured platform schema defaults for this webhook.
func (c *WebhookCostChecker) SchemaDefaults() limits.SchemaDefaults {
	if c == nil {
		return limits.DefaultSchemaDefaults()
	}
	return c.schemaDefaults
}

func (c *WebhookCostChecker) estOptions() []Option {
	return []Option{
		WithLimits(c.limits),
		WithBudget(c.budget),
	}
}

func (c *WebhookCostChecker) resolve() *WebhookCostChecker {
	if c == nil || c.timeout <= 0 {
		return NewWebhookCostChecker()
	}
	return c
}

func acquireSemaphore(ctx context.Context, sem chan struct{}, timeout time.Duration) error {
	if sem == nil {
		return nil
	}
	wait := min(timeout, defaultAcquireTimeout)
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("CEL cost analysis cancelled: %w", ctx.Err())
	case <-timer.C:
		return apierrors.NewTooManyRequests("CEL cost validator overloaded, retry", 1)
	}
}

// runWithTimeout executes fn in a goroutine guarded by per-webhook and optional pod-wide
// concurrency semaphores, context cancellation, watchdog timeout, and panic recovery.
// Slots are always acquired local-first, global-second and released by the worker goroutine.
func runWithTimeout(ctx context.Context, timeout time.Duration, localSem, globalSem chan struct{}, fn func() error) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("CEL cost analysis cancelled: %w", err)
	}

	if err := acquireSemaphore(ctx, localSem, timeout); err != nil {
		return err
	}
	if err := acquireSemaphore(ctx, globalSem, timeout); err != nil {
		if localSem != nil {
			<-localSem
		}
		return err
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	done := make(chan error, 1)
	go func() {
		defer func() {
			if globalSem != nil {
				<-globalSem
			}
			if localSem != nil {
				<-localSem
			}
		}()
		defer func() {
			if r := recover(); r != nil {
				done <- fmt.Errorf("panic during cost analysis: %v", r)
			}
		}()
		done <- fn()
	}()

	select {
	case <-ctx.Done():
		return fmt.Errorf("CEL cost analysis cancelled: %w", ctx.Err())
	case <-timer.C:
		return fmt.Errorf("CEL cost analysis failed: evaluation deadline of %v exceeded: %w", timeout, context.DeadlineExceeded)
	case err := <-done:
		if err != nil {
			return fmt.Errorf("CEL cost analysis failed: %w", err)
		}
		return nil
	}
}

func (c *WebhookCostChecker) handleRunFailure(kind string, start time.Time, err error) (admission.Warnings, error) {
	recordValidation(kind, c.mode, outcomeForError(err), time.Since(start))
	if c.mode == ModeEnforce {
		return nil, err
	}
	return splitAdmissionWarnings(fmt.Sprintf("CEL cost analysis skipped: %v", err)), nil
}

func (c *WebhookCostChecker) logAdmissionWarning(kind, name, outcome string, warnings admission.Warnings) {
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
func (c *WebhookCostChecker) CheckCreate(
	ctx context.Context,
	kind, name string,
	estimate EstimateFunc,
) (admission.Warnings, error) {
	c = c.resolve()
	if c.mode == ModeOff {
		return nil, nil
	}
	if estimate == nil {
		return nil, fmt.Errorf("admission cost checker has no estimator configured")
	}

	start := time.Now()
	estOpts := c.estOptions()

	var est TemplateEstimate
	if err := runWithTimeout(ctx, c.timeout, c.localSem, c.globalSem, func() error {
		var err error
		est, err = estimate(estOpts...)
		return err
	}); err != nil {
		return c.handleRunFailure(kind, start, err)
	}

	outcome := outcomeForVerdict(est.Verdict)
	recordValidation(kind, c.mode, outcome, time.Since(start))

	if est.Verdict == VerdictWithinBudget {
		return nil, nil
	}

	msg := c.formatCreateMessage(kind, name, est)

	if c.mode == ModeEnforce {
		return nil, fmt.Errorf("%s", msg)
	}
	c.logAdmissionWarning(kind, name, outcome, admission.Warnings{msg})
	return splitAdmissionWarnings(msg), nil
}

func (c *WebhookCostChecker) formatCreateMessage(kind, name string, est TemplateEstimate) string {
	var header string
	showSucceededBudget := false
	if est.TotalCost > c.budget {
		header = fmt.Sprintf("%s %q CEL cost verdict: %s (estimated cost %s / budget %s)",
			kind, name, est.Verdict, formatUint(est.TotalCost), formatUint(c.budget))
	} else {
		header = fmt.Sprintf("%s %q CEL limit exceeded", kind, name)
		showSucceededBudget = true
	}

	msg := header
	if diag := formatCostDiagnostics(est); diag != "" {
		msg = fmt.Sprintf("%s\n%s", msg, diag)
	}
	if showSucceededBudget {
		msg = fmt.Sprintf("%s\n\nTotal render budget: %s / %s (succeeded)", msg, formatUint(est.TotalCost), formatUint(c.budget))
	}
	return msg
}

// CheckUpdate evaluates worst-case static compute cost upon resource update using the non-increasing ratchet.
func (c *WebhookCostChecker) CheckUpdate(
	ctx context.Context,
	kind, name string,
	estimateOld, estimateNew EstimateFunc,
) (admission.Warnings, error) {
	c = c.resolve()
	if c.mode == ModeOff {
		return nil, nil
	}
	if estimateOld == nil || estimateNew == nil {
		return nil, fmt.Errorf("admission cost checker has no estimator configured")
	}

	start := time.Now()
	estOpts := c.estOptions()

	var oldEst, newEst TemplateEstimate
	if err := runWithTimeout(ctx, c.timeout, c.localSem, c.globalSem, func() error {
		var err error
		newEst, err = estimateNew(estOpts...)
		if err != nil || newEst.Verdict == VerdictWithinBudget {
			return err
		}
		oldEst, err = estimateOld(estOpts...)
		return err
	}); err != nil {
		return c.handleRunFailure(kind, start, err)
	}

	if newEst.Verdict == VerdictWithinBudget {
		recordValidation(kind, c.mode, "within_budget", time.Since(start))
		return nil, nil
	}

	regs := newEst.Regressions(oldEst)
	if len(regs) == 0 {
		warnings := splitAdmissionWarnings(formatRatchetWarning(kind, name, oldEst, newEst))
		recordValidation(kind, c.mode, "ratcheted", time.Since(start))
		c.logAdmissionWarning(kind, name, "ratcheted", warnings)
		return warnings, nil
	}

	violMsg := fmt.Sprintf("%s %q CEL cost ratchet violated: %s", kind, name, formatRegressionReason(regs[0]))
	outcome := outcomeForVerdict(newEst.Verdict)
	recordValidation(kind, c.mode, outcome, time.Since(start))
	regEst := newEst
	regEst.Violations = make([]Violation, len(regs))
	for i, r := range regs {
		regEst.Violations[i] = r.Current
	}
	if diag := formatCostDiagnostics(regEst); diag != "" {
		violMsg = fmt.Sprintf("%s\n%s", violMsg, diag)
	}
	if newEst.Verdict == VerdictOverBudget && newEst.TotalCost <= c.budget {
		violMsg = fmt.Sprintf("%s\n\nTotal render budget: %s / %s (succeeded)", violMsg, formatUint(newEst.TotalCost), formatUint(c.budget))
	}

	if c.mode == ModeEnforce {
		return nil, fmt.Errorf("%s", violMsg)
	}
	c.logAdmissionWarning(kind, name, outcome, admission.Warnings{violMsg})
	return splitAdmissionWarnings(violMsg), nil
}

func previousActual(prev *Violation) uint64 {
	if prev == nil {
		return 0
	}
	return prev.Actual
}

func formatRegressionReason(reg Regression) string {
	v := reg.Current
	prev := reg.Previous
	switch v.Kind {
	case ViolationKindExprOverBudget:
		if prev == nil {
			return fmt.Sprintf("expression at %s newly exceeded per-expression cost limit (cost %s)", v.FieldPath, formatUint(v.Actual))
		}
		return fmt.Sprintf("expression at %s regressed from %s to %s", v.FieldPath, formatUint(prev.Actual), formatUint(v.Actual))
	case ViolationKindRenderCap:
		return fmt.Sprintf("worst-case forEach expansions %s exceeded render cap %s (old baseline: %s)",
			formatUint(v.Actual), formatUint(v.Limit), formatUint(previousActual(prev)))
	case ViolationKindPatchCap:
		return fmt.Sprintf("worst-case patch operations %s exceeded patch limit %s (old baseline: %s)",
			formatUint(v.Actual), formatUint(v.Limit), formatUint(previousActual(prev)))
	case ViolationKindTotalBudget:
		if v.Actual == math.MaxUint64 && prev != nil && prev.Actual == math.MaxUint64 {
			return "template added new unbounded expressions while already over budget"
		}
		if v.Actual <= v.Limit {
			return fmt.Sprintf("bounded cost regressed from %s to %s while template is already over budget",
				formatUint(previousActual(prev)), formatUint(v.Actual))
		}
		return fmt.Sprintf("estimated cost %s exceeded budget %s (old baseline: %s)",
			formatUint(v.Actual), formatUint(v.Limit), formatUint(previousActual(prev)))
	default:
		return fmt.Sprintf("violation on %s", v.Key)
	}
}

func formatRatchetWarning(kind, name string, oldEst, newEst TemplateEstimate) string {
	if newEst.TotalCost <= oldEst.TotalCost {
		return fmt.Sprintf("%s %q retained cost verdict %s (cost %s <= old %s; allowed by ratchet)",
			kind, name, newEst.Verdict, formatUint(newEst.TotalCost), formatUint(oldEst.TotalCost))
	}
	return fmt.Sprintf("%s %q retained cost verdict %s (cost %s; allowed by ratchet)",
		kind, name, newEst.Verdict, formatUint(newEst.TotalCost))
}
