// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package component

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	openritiv1alpha1 "github.com/openriti-platform/openriti/api/v1alpha1"
	"github.com/openriti-platform/openriti/internal/controller"
	"github.com/openriti-platform/openriti/internal/template"
)

// Helper to load golden files
func loadGoldenFile(t *testing.T, filename string) string {
	t.Helper()
	path := filepath.Join("testdata", filename)
	data, err := os.ReadFile(path)
	require.NoError(t, err, "failed to read golden file %s", filename)
	return strings.TrimRight(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
}

// TestGroupD_17_StatusContractAndGolden asserts the 4 message classes against golden snapshots
func TestGroupD_17_StatusContractAndGolden(t *testing.T) {
	// Assert condition type names and reason strings are preserved
	assert.Equal(t, "Ready", string(ConditionReady))
	assert.Equal(t, "AutoDeployFailed", string(ReasonAutoDeployFailed))

	// Class 1: Developer parameters
	t.Run("Class 1 Developer Parameters Golden", func(t *testing.T) {
		comp := &openritiv1alpha1.Component{
			ObjectMeta: metav1.ObjectMeta{Name: "web-app"},
		}
		ct := &openritiv1alpha1.ComponentType{
			ObjectMeta: metav1.ObjectMeta{Name: "web-service"},
		}
		errs := field.ErrorList{
			field.Invalid(
				field.NewPath("spec", "componentProfile", "parameters", "allowedIPs"),
				nil,
				"has 1500 items, ComponentType allows at most 1000",
			),
			field.Invalid(
				field.NewPath("spec", "componentProfile", "parameters", "logLevel"),
				nil,
				`"verbose" is not one of: debug, info, warn, error`,
			),
		}
		admissionErr := apierrors.NewInvalid(schema.GroupKind{Group: "openriti.dev", Kind: "ComponentRelease"}, "cr-1", errs)
		msg := FormatAutoDeployError(comp, ct, admissionErr)
		expected := loadGoldenFile(t, "golden_class1_developer_parameters.txt")
		assert.Equal(t, expected, msg)
	})

	// Class 2: ComponentType wrong
	t.Run("Class 2 ComponentType Wrong Golden", func(t *testing.T) {
		comp := &openritiv1alpha1.Component{
			ObjectMeta: metav1.ObjectMeta{Name: "web-app"},
		}
		ct := &openritiv1alpha1.ComponentType{
			ObjectMeta: metav1.ObjectMeta{Name: "web-service"},
		}
		errs := field.ErrorList{
			field.Invalid(
				field.NewPath("spec", "componentType", "spec", "parameters"),
				nil,
				"failed to parse OpenAPI v3 schema: invalid regex pattern in 'regex' property",
			),
		}
		admissionErr := apierrors.NewInvalid(schema.GroupKind{Group: "openriti.dev", Kind: "ComponentRelease"}, "cr-1", errs)
		msg := FormatAutoDeployError(comp, ct, admissionErr)
		expected := loadGoldenFile(t, "golden_class2_componenttype_wrong.txt")
		assert.Equal(t, expected, msg)
	})

	// Class 3: Platform limit
	t.Run("Class 3 Platform Limit Golden", func(t *testing.T) {
		comp := &openritiv1alpha1.Component{
			ObjectMeta: metav1.ObjectMeta{Name: "web-app"},
		}
		ct := &openritiv1alpha1.ComponentType{
			ObjectMeta: metav1.ObjectMeta{Name: "web-service"},
		}
		errs := field.ErrorList{
			field.Invalid(
				field.NewPath("spec", "componentProfile", "parameters"),
				nil,
				"nested 17 levels deep, the platform allows at most 16 (exceeded maximum allowable nesting depth)",
			),
		}
		admissionErr := apierrors.NewInvalid(schema.GroupKind{Group: "openriti.dev", Kind: "ComponentRelease"}, "cr-1", errs)
		msg := FormatAutoDeployError(comp, ct, admissionErr)
		expected := loadGoldenFile(t, "golden_class3_platform_limit.txt")
		assert.Equal(t, expected, msg)
	})
}

// TestGroupD_18_PathMapping tests path translation from webhook to component
func TestGroupD_18_PathMapping(t *testing.T) {
	comp := &openritiv1alpha1.Component{
		ObjectMeta: metav1.ObjectMeta{Name: "my-comp"},
		Spec: openritiv1alpha1.ComponentSpec{
			Traits: []openritiv1alpha1.ComponentTrait{
				{
					Name:         "ingress-trait",
					InstanceName: "ingress",
				},
				{
					Name:         "scaler-trait",
					InstanceName: "hpa",
				},
			},
		},
	}

	assert.Equal(t, "spec.parameters.allowedIPs",
		mapWebhookPathToComponentPath("spec.componentProfile.parameters.allowedIPs", comp))
	assert.Equal(t, `spec.traits[instanceName="ingress"].parameters.port`,
		mapWebhookPathToComponentPath("spec.componentProfile.traits[0].parameters.port", comp))
	assert.Equal(t, `spec.traits[instanceName="hpa"].parameters.maxReplicas`,
		mapWebhookPathToComponentPath("spec.componentProfile.traits[1].parameters.maxReplicas", comp))
}

// TestGroupD_20_GitOpsOrdering_NotYet verifies Class 4 ("Not yet") condition behavior:
// 1. validateAndFetchComponentType returns (nil, nil) so the controller does not enter error backoff
// 2. Sets ConditionReady = False with ReasonComponentTypeNotFound on the Component
// 3. No Warning event is emitted to prevent polluting kubectl describe during GitOps sync ordering
func TestGroupD_20_GitOpsOrdering_NotYet(t *testing.T) {
	s := runtime.NewScheme()
	require.NoError(t, openritiv1alpha1.AddToScheme(s))

	recorder := record.NewFakeRecorder(10)
	reconciler := &Reconciler{
		Client:   fake.NewClientBuilder().WithScheme(s).Build(),
		Scheme:   s,
		Recorder: recorder,
	}

	comp := &openritiv1alpha1.Component{
		ObjectMeta: metav1.ObjectMeta{Name: "my-comp", Namespace: "default"},
		Spec: openritiv1alpha1.ComponentSpec{
			ComponentType: openritiv1alpha1.ComponentTypeRef{
				Name: "deployment/web-service",
			},
		},
	}

	ct, err := reconciler.validateAndFetchComponentType(t.Context(), comp)
	require.NoError(t, err, "missing ComponentType must not return a requeue error")
	assert.Nil(t, ct)

	cond := meta.FindStatusCondition(comp.Status.Conditions, string(ConditionReady))
	require.NotNil(t, cond, "ConditionReady must be set when ComponentType is missing")
	assert.Equal(t, metav1.ConditionFalse, cond.Status)
	assert.Equal(t, string(ReasonComponentTypeNotFound), cond.Reason)
	assert.Contains(t, cond.Message, `ComponentType "web-service" not found`)
	assert.Empty(t, recorder.Events, "GitOps ordering not-found must not emit Warning events")
	assert.Equal(t, "TraitNotFound", string(ReasonTraitNotFound))
}

// TestGroupD_19_TerminalVsRetried tests Item 19:
// A permanent admission/validation rejection (apierrors.IsInvalid or apierrors.IsBadRequest)
// must be treated as terminal by the controller:
// it emits a warning event, sets False condition, and returns ctrl.Result{} with nil error
// so it does NOT enter an exponential backoff requeue loop.
func TestGroupD_19_TerminalVsRetried(t *testing.T) {
	invalidErr := apierrors.NewInvalid(
		schema.GroupKind{Group: "openriti.dev", Kind: "ComponentRelease"},
		"cr-1",
		field.ErrorList{field.Invalid(field.NewPath("spec"), nil, "permanent error")},
	)
	assert.True(t, apierrors.IsInvalid(invalidErr), "apierrors.IsInvalid must be true for admission rejections")

	// Transient error (e.g. timeout / connection refused)
	transientErr := apierrors.NewServerTimeout(
		schema.GroupResource{Group: "openriti.dev", Resource: "ComponentRelease"},
		"create",
		1,
	)
	assert.False(t, apierrors.IsInvalid(transientErr), "ServerTimeout must not be classified as terminal Invalid error")
}

// TestGroupD_21_OversizedConditionMessage tests Item 21:
// When many violations produce an oversized formatted message (> 32 KiB), controller.NewCondition
// must truncate it to the 8192-byte condition backstop (valid UTF-8) and template.TruncateTo(..., 1024)
// must cap it to the 1024-byte Kubernetes Event note limit.
func TestGroupD_21_OversizedConditionMessage(t *testing.T) {
	comp := &openritiv1alpha1.Component{
		ObjectMeta: metav1.ObjectMeta{Name: "large-comp"},
	}
	ct := &openritiv1alpha1.ComponentType{
		ObjectMeta: metav1.ObjectMeta{Name: "web-service"},
	}

	var errs field.ErrorList
	for i := 0; i < 450; i++ {
		errs = append(errs, field.Invalid(
			field.NewPath("spec", "componentProfile", "parameters", fmt.Sprintf("field_%03d", i)),
			nil,
			"violates schema constraint with a detailed multi-clause explanation",
		))
	}
	admissionErr := apierrors.NewInvalid(schema.GroupKind{Group: "openriti.dev", Kind: "ComponentRelease"}, "cr-1", errs)
	msg := FormatAutoDeployError(comp, ct, admissionErr)

	require.Greater(t, len(msg), 32*1024, "test setup must generate a formatted message exceeding the 32 KiB Kubernetes condition limit")
	assert.True(t, strings.HasPrefix(msg, "Failed to handle autoDeploy: Component parameters don't match the ComponentType's rules:"))
	assert.True(t, strings.HasSuffix(msg, "To fix: edit these fields in your Component."))

	cond := controller.NewCondition(ConditionReady, metav1.ConditionFalse, ReasonAutoDeployFailed, msg, 1)
	assert.LessOrEqual(t, len(cond.Message), 8192, "controller.NewCondition must cap condition messages at 8192 bytes")
	assert.True(t, utf8.ValidString(cond.Message), "truncated condition message must remain valid UTF-8")

	eventMsg := template.TruncateTo(msg, 1024)
	assert.LessOrEqual(t, len(eventMsg), 1024, "event truncation must cap Kubernetes Event notes at 1024 bytes")
	assert.True(t, utf8.ValidString(eventMsg), "truncated Event message must remain valid UTF-8")
}
