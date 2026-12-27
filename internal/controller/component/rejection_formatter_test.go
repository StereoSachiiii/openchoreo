// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package component

import (
	"testing"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"

	openritiv1alpha1 "github.com/openriti-platform/openriti/api/v1alpha1"
)

func TestFormatAutoDeployError_Class1_DeveloperParameters(t *testing.T) {
	comp := &openritiv1alpha1.Component{
		ObjectMeta: metav1.ObjectMeta{Name: "my-comp"},
		Spec: openritiv1alpha1.ComponentSpec{
			Traits: []openritiv1alpha1.ComponentTrait{
				{
					Name:         "ingress-trait",
					InstanceName: "ingress",
				},
			},
		},
	}
	ct := &openritiv1alpha1.ComponentType{
		ObjectMeta: metav1.ObjectMeta{Name: "web-service"},
	}

	errs := field.ErrorList{
		field.Invalid(
			field.NewPath("spec", "componentProfile", "parameters", "allowedIPs"),
			"1500 items",
			"has 1500 items, ComponentType allows at most 1000",
		),
		field.Invalid(
			field.NewPath("spec", "componentProfile", "parameters", "logLevel"),
			"verbose",
			`"verbose" is not one of: debug, info, warn, error`,
		),
		field.Invalid(
			field.NewPath("spec", "componentProfile", "traits").Index(0).Child("parameters", "timeoutSeconds"),
			120,
			"120 exceeds maximum 60",
		),
	}
	admissionErr := apierrors.NewInvalid(schema.GroupKind{Group: "openriti.dev", Kind: "ComponentRelease"}, "cr-1", errs)

	msg := FormatAutoDeployError(comp, ct, admissionErr)

	expected := `Failed to handle autoDeploy: Component parameters don't match the ComponentType's rules:
  • spec.parameters.allowedIPs: has 1500 items, ComponentType allows at most 1000
  • spec.parameters.logLevel: "verbose" is not one of: debug, info, warn, error
  • spec.traits[instanceName="ingress"].parameters.timeoutSeconds: 120 exceeds maximum 60
To fix: edit these fields in your Component.`

	require.Equal(t, expected, msg)
}

func TestFormatAutoDeployError_Class2_ComponentTypeWrong(t *testing.T) {
	comp := &openritiv1alpha1.Component{
		ObjectMeta: metav1.ObjectMeta{Name: "my-comp"},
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

	expected := `Failed to handle autoDeploy: the ComponentType "web-service" can't be used as written:
  • spec.componentType.spec.parameters: failed to parse OpenAPI v3 schema: invalid regex pattern in 'regex' property
To fix: your parameters are not the cause. Ask your platform team to correct the ComponentType.`

	require.Equal(t, expected, msg)
}

func TestFormatAutoDeployError_Class3_PlatformLimit(t *testing.T) {
	comp := &openritiv1alpha1.Component{
		ObjectMeta: metav1.ObjectMeta{Name: "my-comp"},
	}
	ct := &openritiv1alpha1.ComponentType{
		ObjectMeta: metav1.ObjectMeta{Name: "web-service"},
	}

	errs := field.ErrorList{
		field.Invalid(
			field.NewPath("spec", "componentProfile", "parameters"),
			17,
			"nested 17 levels deep, the platform allows at most 16 (exceeded maximum allowable nesting depth)",
		),
	}
	admissionErr := apierrors.NewInvalid(schema.GroupKind{Group: "openriti.dev", Kind: "ComponentRelease"}, "cr-1", errs)

	msg := FormatAutoDeployError(comp, ct, admissionErr)

	expected := `Failed to handle autoDeploy: parameters exceed a platform-wide limit:
  • spec.parameters: nested 17 levels deep, the platform allows at most 16 (exceeded maximum allowable nesting depth)
    (this limit is not set by your ComponentType)
To fix: flatten the structure, or ask your platform team if the limit can change.`

	require.Equal(t, expected, msg)
}

func TestFormatAutoDeployError_Regressions(t *testing.T) {
	comp := &openritiv1alpha1.Component{
		ObjectMeta: metav1.ObjectMeta{Name: "my-comp"},
	}
	ct := &openritiv1alpha1.ComponentType{
		ObjectMeta: metav1.ObjectMeta{Name: "web-service"},
	}

	t.Run("developer parameter parse failure stays Class 1 instead of blaming ComponentType", func(t *testing.T) {
		errs := field.ErrorList{
			field.Invalid(
				field.NewPath("spec", "componentProfile", "parameters"),
				field.OmitValueType{},
				"failed to parse parameters: invalid JSON",
			),
		}
		err := apierrors.NewInvalid(schema.GroupKind{Group: "openriti.dev", Kind: "ComponentRelease"}, "cr-1", errs)
		msg := FormatAutoDeployError(comp, ct, err)
		require.Contains(t, msg, "Component parameters don't match the ComponentType's rules")
		require.NotContains(t, msg, "your parameters are not the cause")
	})

	t.Run("quoted invalid value containing colon strips prefix cleanly", func(t *testing.T) {
		errs := field.ErrorList{
			field.Invalid(
				field.NewPath("spec", "componentProfile", "parameters", "image"),
				"nginx:1.25",
				"tag not allowed",
			),
		}
		err := apierrors.NewInvalid(schema.GroupKind{Group: "openriti.dev", Kind: "ComponentRelease"}, "cr-1", errs)
		msg := FormatAutoDeployError(comp, ct, err)
		require.Contains(t, msg, "• spec.parameters.image: tag not allowed")
	})

	t.Run("real kube-apiserver validating webhook error without Details.Causes is parsed and rewritten", func(t *testing.T) {
		statusErr := &apierrors.StatusError{
			ErrStatus: metav1.Status{
				Status:  metav1.StatusFailure,
				Reason:  metav1.StatusReasonForbidden,
				Message: `admission webhook "vcomponentrelease-v1alpha1.kb.io" denied the request: ComponentRelease.openriti.dev "cr-1" is invalid: spec.componentProfile.parameters: Invalid value: "null": parameters do not match ComponentType schema: tags: must have at most 2 items`,
			},
		}
		msg := FormatAutoDeployError(comp, ct, statusErr)
		require.Contains(t, msg, "Component parameters don't match the ComponentType's rules")
		require.Contains(t, msg, "• spec.parameters: parameters do not match ComponentType schema: tags: must have at most 2 items")
	})

	t.Run("mixed Class 1 and Class 2 errors separate ComponentType guidance", func(t *testing.T) {
		errs := field.ErrorList{
			field.Invalid(field.NewPath("spec", "componentProfile", "parameters", "port"), 0, "must be >= 1"),
			field.Invalid(field.NewPath("spec", "componentType", "spec", "parameters"), nil, "invalid schema definition"),
		}
		err := apierrors.NewInvalid(schema.GroupKind{Group: "openriti.dev", Kind: "ComponentRelease"}, "cr-1", errs)
		msg := FormatAutoDeployError(comp, ct, err)
		require.Contains(t, msg, "To fix: edit these fields in your Component.")
		require.Contains(t, msg, `the ComponentType "web-service" can't be used as written:`)
	})

	t.Run("OmitValueType details preserve schema-invalid classification and property names", func(t *testing.T) {
		// ComponentRelease webhook emits field.OmitValueType{} for invalid schema definitions ($ref depth, etc.).
		schemaErrs := field.ErrorList{
			field.Invalid(
				field.NewPath("spec", "componentProfile", "parameters"),
				field.OmitValueType{},
				"ComponentType snapshot has invalid schema definition: failed to resolve $ref: maximum depth 64 exceeded",
			),
		}
		msgSchema := FormatAutoDeployError(comp, ct, apierrors.NewInvalid(schema.GroupKind{Group: "openriti.dev", Kind: "ComponentRelease"}, "cr-1", schemaErrs))
		require.Contains(t, msgSchema, `the ComponentType "web-service" can't be used as written:`)
		require.Contains(t, msgSchema, "ComponentType snapshot has invalid schema definition: failed to resolve $ref: maximum depth 64 exceeded")
		require.NotContains(t, msgSchema, "Component parameters don't match")

		// OmitValueType with property name prefix ("tags: must have at most 2 items") and no-colon detail ("must be a JSON object").
		paramErrs := field.ErrorList{
			field.Invalid(field.NewPath("spec", "componentProfile", "parameters"), field.OmitValueType{}, "tags: must have at most 2 items"),
			field.Invalid(field.NewPath("spec", "componentProfile", "parameters"), field.OmitValueType{}, "must be a JSON object"),
			field.Invalid(field.NewPath("spec", "componentProfile", "parameters", "env"), map[string]any{"url": "https://a:8080"}, "invalid env map"),
		}
		msgParam := FormatAutoDeployError(comp, ct, apierrors.NewInvalid(schema.GroupKind{Group: "openriti.dev", Kind: "ComponentRelease"}, "cr-1", paramErrs))
		require.Contains(t, msgParam, "• spec.parameters: tags: must have at most 2 items")
		require.Contains(t, msgParam, "• spec.parameters: must be a JSON object")
		require.NotContains(t, msgParam, "Invalid value:")
		require.Contains(t, msgParam, "• spec.parameters.env: invalid env map")
	})

	t.Run("real ValidateWithJSONSchema invalid regex pattern is classified as Class 2 ComponentType error", func(t *testing.T) {
		errs := field.ErrorList{
			field.Invalid(
				field.NewPath("spec", "componentProfile", "parameters"),
				field.OmitValueType{},
				"parameters do not match ComponentType schema: regex in body should match '[invalid', but pattern is invalid: error parsing regexp: missing closing ]: `[invalid`",
			),
		}
		msg := FormatAutoDeployError(comp, ct, apierrors.NewInvalid(schema.GroupKind{Group: "openriti.dev", Kind: "ComponentRelease"}, "cr-1", errs))
		require.Contains(t, msg, `the ComponentType "web-service" can't be used as written:`)
		require.Contains(t, msg, "To fix: your parameters are not the cause.")
		require.NotContains(t, msg, "Component parameters don't match")
	})

	t.Run("flat webhook message parses hyphenated paths and never splits embedded spec.<x>: inside CEL error", func(t *testing.T) {
		hyphenErr := &apierrors.StatusError{
			ErrStatus: metav1.Status{
				Status:  metav1.StatusFailure,
				Reason:  metav1.StatusReasonForbidden,
				Message: `admission webhook "vcomponentrelease-v1alpha1.kb.io" denied the request: ComponentRelease.openriti.dev "cr-1" is invalid: spec.componentProfile.parameters.allowed-ips: Invalid value: "1500": must have at most 1000 items`,
			},
		}
		msgHyphen := FormatAutoDeployError(comp, ct, hyphenErr)
		require.Contains(t, msgHyphen, "• spec.parameters.allowed-ips: must have at most 1000 items")

		celErr := &apierrors.StatusError{
			ErrStatus: metav1.Status{
				Status:  metav1.StatusFailure,
				Reason:  metav1.StatusReasonForbidden,
				Message: `admission webhook "vcomponentrelease-v1alpha1.kb.io" denied the request: ComponentRelease.openriti.dev "cr-1" is invalid: spec.componentType.spec.resources[0].template: Invalid value: "cel": compilation failed near spec.replicas: undeclared reference`,
			},
		}
		msgCEL := FormatAutoDeployError(comp, ct, celErr)
		require.Contains(t, msgCEL, `the ComponentType "web-service" can't be used as written:`)
		require.Contains(t, msgCEL, "spec.replicas: undeclared reference")
		require.NotContains(t, msgCEL, "Component parameters don't match")
	})

	t.Run("mixed Class 1 and Class 3 separates platform-wide limit attribution and guidance", func(t *testing.T) {
		errs := field.ErrorList{
			field.Invalid(field.NewPath("spec", "componentProfile", "parameters", "port"), 0, "must be >= 1"),
			field.Invalid(field.NewPath("spec", "componentProfile", "parameters"), 17, "nested 17 levels deep (exceeded maximum allowable nesting depth)"),
		}
		msg := FormatAutoDeployError(comp, ct, apierrors.NewInvalid(schema.GroupKind{Group: "openriti.dev", Kind: "ComponentRelease"}, "cr-1", errs))
		require.Contains(t, msg, "Component parameters don't match the ComponentType's rules:")
		require.Contains(t, msg, "parameters exceed a platform-wide limit:")
		require.Contains(t, msg, "(this limit is not set by your ComponentType)")
		require.Contains(t, msg, "To fix: flatten the structure, or ask your platform team if the limit can change.")
	})
}
