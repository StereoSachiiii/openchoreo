// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package component

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	openritiv1alpha1 "github.com/openriti-platform/openriti/api/v1alpha1"
	"github.com/openriti-platform/openriti/internal/schema"
)

// traitIndexRegex matches webhook trait field path index: spec.componentProfile.traits[<index>].
var traitIndexRegex = regexp.MustCompile(`^spec\.componentProfile\.traits\[(\d+)\](\..+)?$`)

// scalarBadValuePrefixRegex matches unquoted scalar BadValue tokens emitted by Kubernetes
// field.Error.ErrorBody() (numbers, booleans, null, <nil>) followed by ": ".
var scalarBadValuePrefixRegex = regexp.MustCompile(`^(?:-?\d+(?:\.\d+)?|true|false|null|<nil>):\s*`)

// webhookDeniedPrefixRegex matches kube-apiserver validating webhook error messages where
// StatusDetails.Causes is not populated and the field errors are embedded in ErrStatus.Message.
var webhookDeniedPrefixRegex = regexp.MustCompile(`^admission webhook "[^"]+" denied the request:\s*`)

// webhookFieldClauseRegex splits Kubernetes aggregated field error clauses of the form
// `field.path: <ErrorType>: ...` inside a flat webhook denial message, anchoring on real
// Kubernetes field.ErrorType boundaries so embedded colons (such as CEL errors mentioning
// `spec.replicas: undeclared reference`) are never split mid-sentence.
var webhookFieldClauseRegex = regexp.MustCompile(`(?:^|,\s+|;\s+)(spec\.[a-zA-Z0-9_.\[\]-]+):\s*((?:Invalid value|Required value|Duplicate value|Forbidden|Not found|Unsupported value|Too many|Too long|Internal error)\b)`)

// cleanCauseMessage strips boilerplate Kubernetes API field.Error prefixes while preserving
// full detail messages when field.OmitValueType{} omitted the bad value (avoiding truncation
// at the first detail colon) and properly skipping JSON-encoded string/object/array bad values.
func cleanCauseMessage(msg string) string {
	s := strings.TrimSpace(msg)
	for _, prefix := range []string{"Required value: ", "Forbidden: "} {
		if strings.HasPrefix(s, prefix) {
			return strings.TrimSpace(strings.TrimPrefix(s, prefix))
		}
	}
	for _, prefix := range []string{"Invalid value: ", "Duplicate value: "} {
		if strings.HasPrefix(s, prefix) {
			return stripBadValuePrefix(strings.TrimPrefix(s, prefix))
		}
	}
	return s
}

// stripBadValuePrefix strips a Kubernetes-serialized BadValue + ": " prefix from s when present,
// leaving detail text intact when the BadValue was omitted via field.OmitValueType{}.
func stripBadValuePrefix(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	switch s[0] {
	case '"':
		if end := scanJSONStringEnd(s); end > 0 && end < len(s) && s[end] == ':' {
			return strings.TrimSpace(s[end+1:])
		}
		return s
	case '{', '[':
		if end := scanJSONCompositeEnd(s); end > 0 && end < len(s) && s[end] == ':' {
			return strings.TrimSpace(s[end+1:])
		}
		return s
	default:
		if loc := scalarBadValuePrefixRegex.FindStringIndex(s); loc != nil {
			return strings.TrimSpace(s[loc[1]:])
		}
		return s
	}
}

func scanJSONStringEnd(s string) int {
	escaped := false
	for i := 1; i < len(s); i++ {
		if escaped {
			escaped = false
			continue
		}
		if s[i] == '\\' {
			escaped = true
			continue
		}
		if s[i] == '"' {
			return i + 1
		}
	}
	return -1
}

func scanJSONCompositeEnd(s string) int {
	depth := 0
	inString := false
	escaped := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if inString {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == '"' {
				inString = false
			}
			continue
		}
		switch ch {
		case '"':
			inString = true
		case '{', '[':
			depth++
		case '}', ']':
			depth--
			if depth == 0 {
				return i + 1
			}
		}
	}
	return -1
}

// FormatAutoDeployError formats an admission rejection or autoDeploy failure into an actionable,
// developer-centric condition message following the required 4-class convention.
//
// Why this formatter exists only for Component (and not Resource or Endpoint):
// Component's autoDeploy controller creates a ComponentRelease whose webhook errors point at
// internal snapshot paths (spec.componentProfile.parameters, spec.componentProfile.traits[i],
// spec.componentType.spec.*) rather than the developer's Component spec. This formatter translates
// those paths back to Component fields and separates developer mistakes from broken ComponentTypes
// and platform limits. Resource and Endpoint releases have flat 1:1 spec.parameters paths with no
// embedded trait arrays, so their controllers surface validation errors directly.
//
//  1. Developer parameters break ComponentType rules:
//     Failed to handle autoDeploy: Component parameters don't match the ComponentType's rules:
//     • spec.parameters.<field>: <actual> violates schema ...
//     To fix: edit these fields in your Component.
//  2. ComponentType itself is wrong:
//     Failed to handle autoDeploy: the ComponentType "<name>" can't be used as written:
//     • <issue>
//     To fix: your parameters are not the cause. Ask your platform team to correct the ComponentType.
//  3. Platform limit exceeded:
//     Failed to handle autoDeploy: parameters exceed a platform-wide limit:
//     • <issue>
//     To fix: <remediation>
//  4. Pending dependencies / GitOps ordering:
//     Failed to handle autoDeploy: waiting for ComponentType "<name>" to exist. Nothing to fix yet.
func FormatAutoDeployError(comp *openritiv1alpha1.Component, ct *openritiv1alpha1.ComponentType, err error) string {
	if err == nil {
		return ""
	}

	var statusErr *apierrors.StatusError
	if !errors.As(err, &statusErr) {
		return fmt.Sprintf("Failed to handle autoDeploy: %v", err)
	}

	ctName := ""
	if ct != nil {
		ctName = ct.Name
	}
	if ctName == "" && comp != nil && comp.Spec.ComponentType.Name != "" {
		ctName = comp.Spec.ComponentType.Name
	}

	var causes []metav1.StatusCause
	if statusErr.ErrStatus.Reason == metav1.StatusReasonInvalid && statusErr.ErrStatus.Details != nil {
		causes = statusErr.ErrStatus.Details.Causes
	}
	// Real kube-apiserver validating webhook rejections often return Details == nil with
	// field errors embedded in ErrStatus.Message (e.g., `admission webhook "..." denied the request: ...`).
	if len(causes) == 0 && (statusErr.ErrStatus.Reason == metav1.StatusReasonInvalid ||
		statusErr.ErrStatus.Reason == metav1.StatusReasonForbidden ||
		statusErr.ErrStatus.Reason == metav1.StatusReasonBadRequest) {
		causes = parseWebhookMessageCauses(statusErr.ErrStatus.Message)
	}
	if len(causes) == 0 {
		return fmt.Sprintf("Failed to handle autoDeploy: %v", err)
	}

	devItems, ctItems, platformItems := classifyAutoDeployCauses(causes, comp)

	// Class 3: Platform-wide limit
	if len(platformItems) > 0 && len(devItems) == 0 && len(ctItems) == 0 {
		return formatPlatformLimitRejection(platformItems)
	}

	// Class 2: ComponentType itself can't be used as written
	if len(ctItems) > 0 && len(devItems) == 0 {
		msg := formatComponentTypeRejection(ctName, ctItems)
		if len(platformItems) > 0 {
			msg += "\n" + formatPlatformLimitRejection(platformItems)
		}
		return msg
	}

	// Class 1: Developer parameters don't match ComponentType rules
	lines := make([]string, 0, 2+len(devItems))
	lines = append(lines, "Failed to handle autoDeploy: Component parameters don't match the ComponentType's rules:")
	for _, item := range devItems {
		lines = append(lines, fmt.Sprintf("  • %s: %s", item.fieldPath, item.message))
	}
	lines = append(lines, "To fix: edit these fields in your Component.")
	msg := strings.Join(lines, "\n")
	if len(platformItems) > 0 {
		msg += "\n" + formatPlatformLimitRejection(platformItems)
	}
	if len(ctItems) > 0 {
		msg += "\n" + formatComponentTypeRejection(ctName, ctItems)
	}
	return msg
}

// parseWebhookMessageCauses extracts StatusCause entries from a flat kube-apiserver
// validating webhook denial message when StatusDetails.Causes is absent.
func parseWebhookMessageCauses(rawMsg string) []metav1.StatusCause {
	trimmed := webhookDeniedPrefixRegex.ReplaceAllString(strings.TrimSpace(rawMsg), "")
	// Strip optional `<Kind>.<group> "<name>" is invalid: ` header if present.
	if idx := strings.Index(trimmed, " is invalid: "); idx >= 0 {
		trimmed = strings.TrimSpace(trimmed[idx+len(" is invalid: "):])
	}
	// Strip outer brackets from kerrors.NewAggregate formatting `[a, b]`.
	if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
		trimmed = strings.TrimSpace(trimmed[1 : len(trimmed)-1])
	}
	locs := webhookFieldClauseRegex.FindAllStringSubmatchIndex(trimmed, -1)
	if len(locs) == 0 {
		return nil
	}
	causes := make([]metav1.StatusCause, 0, len(locs))
	for i, loc := range locs {
		fld := trimmed[loc[2]:loc[3]]
		msgStart := loc[4]
		msgEnd := len(trimmed)
		if i+1 < len(locs) {
			msgEnd = locs[i+1][0]
		}
		clauseMsg := strings.TrimSpace(strings.TrimRight(strings.TrimSpace(trimmed[msgStart:msgEnd]), ",;"))
		causes = append(causes, metav1.StatusCause{
			Field:   fld,
			Message: clauseMsg,
		})
	}
	return causes
}

type violationItem struct {
	fieldPath string
	message   string
}

func classifyAutoDeployCauses(causes []metav1.StatusCause, comp *openritiv1alpha1.Component) (devItems, ctItems, platformItems []violationItem) {
	for _, cause := range causes {
		fld := cause.Field
		msg := cleanCauseMessage(cause.Message)
		item := violationItem{
			fieldPath: mapWebhookPathToComponentPath(fld, comp),
			message:   msg,
		}

		switch {
		case isPlatformLimitCause(msg):
			platformItems = append(platformItems, item)
		case isComponentTypeCause(fld, msg):
			ctItems = append(ctItems, item)
		default:
			devItems = append(devItems, item)
		}
	}
	return devItems, ctItems, platformItems
}

func isPlatformLimitCause(msg string) bool {
	return strings.Contains(msg, schema.DefaultBoundsRejectionSuffix) ||
		strings.Contains(msg, "maximum allowable nesting depth") ||
		strings.Contains(msg, "exceeds maximum depth") ||
		strings.Contains(msg, "platform-wide limit") ||
		strings.Contains(msg, "exceeds maximum allowed payload size") ||
		strings.Contains(msg, "Request entity too large")
}

func isComponentTypeCause(fld, msg string) bool {
	if strings.HasPrefix(fld, "spec.componentType") || strings.HasPrefix(fld, "spec.traits") {
		return true
	}
	// Do not misclassify developer parameter unmarshal failures ("failed to parse parameters: ...")
	// under spec.componentProfile as ComponentType errors.
	return strings.Contains(msg, "invalid schema definition") ||
		strings.Contains(msg, "failed to parse OpenAPI") ||
		strings.Contains(msg, "but pattern is invalid") ||
		strings.Contains(msg, "error parsing regexp") ||
		strings.Contains(msg, "failed to create schema validator") ||
		strings.Contains(msg, "failed to resolve $ref") ||
		strings.Contains(msg, "failed to parse parameters schema") ||
		strings.Contains(msg, "failed to parse environmentConfigs schema")
}

func formatPlatformLimitRejection(platformItems []violationItem) string {
	lines := make([]string, 0, 2+len(platformItems))
	lines = append(lines, "Failed to handle autoDeploy: parameters exceed a platform-wide limit:")
	isNesting := false
	for _, item := range platformItems {
		if strings.Contains(item.message, "nesting depth") {
			isNesting = true
		}
		lines = append(lines, fmt.Sprintf("  • %s: %s\n    (this limit is not set by your ComponentType)", item.fieldPath, item.message))
	}
	if isNesting {
		lines = append(lines, "To fix: flatten the structure, or ask your platform team if the limit can change.")
	} else {
		lines = append(lines, "To fix: reduce parameter payload size, or ask your platform team if the limit can change.")
	}
	return strings.Join(lines, "\n")
}

func formatComponentTypeRejection(ctName string, ctItems []violationItem) string {
	displayName := ctName
	if displayName == "" {
		displayName = "specified"
	}
	lines := make([]string, 0, 2+len(ctItems))
	lines = append(lines, fmt.Sprintf("Failed to handle autoDeploy: the ComponentType %q can't be used as written:", displayName))
	for _, item := range ctItems {
		if item.fieldPath != "" {
			lines = append(lines, fmt.Sprintf("  • %s: %s", item.fieldPath, item.message))
		} else {
			lines = append(lines, fmt.Sprintf("  • %s", item.message))
		}
	}
	lines = append(lines, "To fix: your parameters are not the cause. Ask your platform team to correct the ComponentType.")
	return strings.Join(lines, "\n")
}

// mapWebhookPathToComponentPath translates ComponentRelease webhook field paths to the
// corresponding developer-facing Component field paths.
func mapWebhookPathToComponentPath(webhookPath string, comp *openritiv1alpha1.Component) string {
	if webhookPath == "" {
		return "spec.parameters"
	}

	// Replace spec.componentProfile.parameters -> spec.parameters
	if strings.HasPrefix(webhookPath, "spec.componentProfile.parameters") {
		return strings.Replace(webhookPath, "spec.componentProfile.parameters", "spec.parameters", 1)
	}

	// Match trait paths: spec.componentProfile.traits[<index>]
	if m := traitIndexRegex.FindStringSubmatch(webhookPath); len(m) > 1 {
		idx, err := strconv.Atoi(m[1])
		suffix := ""
		if len(m) > 2 {
			suffix = m[2]
		}
		if err == nil && comp != nil && idx >= 0 && idx < len(comp.Spec.Traits) {
			instanceName := comp.Spec.Traits[idx].InstanceName
			return fmt.Sprintf("spec.traits[instanceName=%q]%s", instanceName, suffix)
		}
		// If index is outside bounds or cannot match, fallback to standard indexing
		return fmt.Sprintf("spec.traits[%d]%s", idx, suffix)
	}

	// Remove spec.componentProfile prefix if present
	if strings.HasPrefix(webhookPath, "spec.componentProfile.") {
		return strings.Replace(webhookPath, "spec.componentProfile.", "spec.", 1)
	}

	return webhookPath
}
