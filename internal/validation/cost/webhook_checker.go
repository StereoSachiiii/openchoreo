// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package cost

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/prometheus/client_golang/prometheus"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	ctrlLog "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/openriti-platform/openriti/internal/limits"
	"github.com/openriti-platform/openriti/internal/template"
)

var costLog = ctrlLog.Log.WithName("cel-cost-webhook")

// Mode sets the webhook enforcement behavior: off, warn, or enforce.
type Mode string

const (
	ModeOff     Mode = "off"
	ModeWarn    Mode = "warn"
	ModeEnforce Mode = "enforce"
)

// ParseMode parses a webhook enforcement mode of "warn", "enforce", or "off".
// An empty string returns ModeWarn.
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

// DefaultMaxConcurrentEstimations caps concurrent static cost goroutines pod-wide
// when shared through WithSemaphore. DefaultMaxConcurrentPerWebhook caps any single
// webhook kind in that pool so one CRD cannot starve other webhooks.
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

// sanitizeSingleLine normalizes tenant-controlled strings (field paths, resource IDs,
// expressions, schema paths) into valid UTF-8 with zero control characters (including
// \n, \r, \t, ESC, C1) so kube-apiserver's net.NewWarningHeader never drops warnings
// and embedded newlines cannot inject forged Warning headers.
func sanitizeSingleLine(s string) string {
	s = strings.ToValidUTF8(s, " ")
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if unicode.IsControl(r) {
			b.WriteByte(' ')
		} else {
			b.WriteRune(r)
		}
	}
	return strings.TrimSpace(b.String())
}

// splitAdmissionWarnings turns a multi-line diagnostic into single-line Kubernetes
// Warning headers within kube-apiserver limits of 256 bytes per warning and 4 KiB total,
// stripping all control characters so every line satisfies net.NewWarningHeader.
func splitAdmissionWarnings(msg string) admission.Warnings {
	var warnings admission.Warnings
	totalBytes := 0
	maxBodyBytes := maxAdmissionWarningTotalBytes - len(truncatedAdmissionWarningLine)
	for raw := range strings.SplitSeq(msg, "\n") {
		line := sanitizeSingleLine(raw)
		if line == "" {
			continue
		}
		if len(line) > maxAdmissionWarningLineBytes {
			line = truncateUTF8(line, maxAdmissionWarningLineBytes)
		}
		if totalBytes+len(line) > maxBodyBytes {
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
			Name: "openriti_cel_cost_validation_total",
			Help: "Total number of admission CEL cost validations by resource kind, mode, and outcome.",
		},
		[]string{"kind", "mode", "outcome"},
	)

	ValidationDurationSeconds = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "openriti_cel_cost_validation_duration_seconds",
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

// WebhookCostChecker runs admission cost analysis and update ratchet checks.
type WebhookCostChecker struct {
	mode      Mode
	timeout   time.Duration
	limits    limits.CELExecutionLimits
	budget    uint64
	localSem  chan struct{}
	globalSem chan struct{}
}

// NewWebhookCostChecker creates a cost checker configured with opts.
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
		mode:      mode,
		timeout:   timeout,
		limits:    cfg.limits,
		budget:    cfg.budget,
		localSem:  localSem,
		globalSem: globalSem,
	}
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

func acquireSemaphore(ctx context.Context, sem chan struct{}, remaining time.Duration) error {
	if sem == nil {
		return nil
	}
	if remaining <= 0 {
		return apierrors.NewTooManyRequests("CEL cost validator overloaded, retry", 1)
	}
	wait := min(remaining, defaultAcquireTimeout)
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

// runWithTimeout runs fn in a goroutine with per-webhook and optional pod-wide
// concurrency semaphores, context cancellation, a single shared deadline across
// semaphore acquisition and execution, and panic recovery.
func runWithTimeout(ctx context.Context, timeout time.Duration, localSem, globalSem chan struct{}, fn func() error) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("CEL cost analysis cancelled: %w", ctx.Err())
	}

	deadline := time.Now().Add(timeout)

	if err := acquireSemaphore(ctx, localSem, time.Until(deadline)); err != nil {
		return err
	}
	if err := acquireSemaphore(ctx, globalSem, time.Until(deadline)); err != nil {
		if localSem != nil {
			<-localSem
		}
		return err
	}

	remaining := time.Until(deadline)
	if remaining <= 0 {
		if globalSem != nil {
			<-globalSem
		}
		if localSem != nil {
			<-localSem
		}
		return fmt.Errorf("CEL cost analysis failed: evaluation deadline of %v exceeded: %w", timeout, context.DeadlineExceeded)
	}

	timer := time.NewTimer(remaining)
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

// CheckCreate checks worst-case static cost when creating a resource.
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
	warnings := splitAdmissionWarnings(msg)
	c.logAdmissionWarning(kind, name, outcome, warnings)
	return warnings, nil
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

// CheckUpdate checks worst-case static cost when updating a resource against its previous estimate.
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

	violMsg := formatRatchetHeader(kind, name, regs)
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
	warnings := splitAdmissionWarnings(violMsg)
	c.logAdmissionWarning(kind, name, outcome, warnings)
	return warnings, nil
}

func formatRatchetHeader(kind, name string, regs []Regression) string {
	header := fmt.Sprintf("%s %q CEL cost ratchet violated: %s", kind, name, formatRegressionReason(regs[0]))
	if len(regs) > 1 {
		return fmt.Sprintf("%s (+%d more)", header, len(regs)-1)
	}
	return header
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
	safeFieldPath := template.TruncateFragment(sanitizeSingleLine(v.FieldPath))
	switch v.Kind {
	case ViolationKindExprOverBudget:
		if prev == nil {
			return fmt.Sprintf("expression at %s newly exceeded per-expression cost limit (cost %s)", safeFieldPath, formatUint(v.Actual))
		}
		return fmt.Sprintf("expression at %s regressed from %s to %s", safeFieldPath, formatUint(prev.Actual), formatUint(v.Actual))
	case ViolationKindRenderCap:
		if v.Actual == math.MaxUint64 && prev != nil && prev.Actual == math.MaxUint64 {
			return "template added new unbounded forEach loops while already over render cap"
		}
		if v.Actual <= v.Limit {
			return fmt.Sprintf("bounded forEach expansions regressed from %s to %s while template is already over render cap",
				formatUint(previousActual(prev)), formatUint(v.Actual))
		}
		return fmt.Sprintf("worst-case forEach expansions %s exceeded render cap %s (old baseline: %s)",
			formatUint(v.Actual), formatUint(v.Limit), formatUint(previousActual(prev)))
	case ViolationKindPatchCap:
		if v.Actual == math.MaxUint64 && prev != nil && prev.Actual == math.MaxUint64 {
			return "template added new unbounded patch operations while already over patch limit"
		}
		if v.Actual <= v.Limit {
			return fmt.Sprintf("bounded patch operations regressed from %s to %s while template is already over patch limit",
				formatUint(previousActual(prev)), formatUint(v.Actual))
		}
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
		return fmt.Sprintf("violation on %s", template.TruncateFragment(sanitizeSingleLine(v.Key)))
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
