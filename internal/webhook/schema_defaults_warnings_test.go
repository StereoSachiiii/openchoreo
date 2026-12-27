// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package webhook_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/openriti-platform/openriti/api/v1alpha1"
	"github.com/openriti-platform/openriti/internal/limits"
	"github.com/openriti-platform/openriti/internal/validation/cost"
	"github.com/openriti-platform/openriti/internal/webhook/clustercomponenttype"
	"github.com/openriti-platform/openriti/internal/webhook/clusterendpointtype"
	"github.com/openriti-platform/openriti/internal/webhook/clusterresourcetype"
	"github.com/openriti-platform/openriti/internal/webhook/clustertrait"
	"github.com/openriti-platform/openriti/internal/webhook/clusterworkflow"
	"github.com/openriti-platform/openriti/internal/webhook/componenttype"
	"github.com/openriti-platform/openriti/internal/webhook/endpointtype"
	"github.com/openriti-platform/openriti/internal/webhook/resourcetype"
	"github.com/openriti-platform/openriti/internal/webhook/trait"
	"github.com/openriti-platform/openriti/internal/webhook/workflow"
)

type validatorWithCreate interface {
	ValidateCreate(ctx context.Context, obj runtime.Object) (admission.Warnings, error)
}

func TestWebhooks_BoundWarningsInModeOff(t *testing.T) {
	// ModeOff: CEL cost checking is off, defaults are disabled.
	// No errors, no cost evaluation warnings.

	unboundedSection := &v1alpha1.SchemaSection{
		OpenAPIV3Schema: &runtime.RawExtension{
			Raw: []byte(`{
				"type": "object",
				"properties": {
					"items": {
						"type": "array",
						"items": {"type": "string", "maxLength": 8}
					}
				}
			}`),
		},
	}

	tests := []struct {
		name       string
		validator  validatorWithCreate
		obj        runtime.Object
		noWarnings bool
	}{
		{
			name:      "ComponentType",
			validator: componenttype.NewValidator(limits.DefaultSchemaDefaults(), cost.WithMode(cost.ModeOff)),
			obj: &v1alpha1.ComponentType{
				ObjectMeta: metav1.ObjectMeta{Name: "ct-warn", Namespace: "default"},
				Spec: v1alpha1.ComponentTypeSpec{
					WorkloadType: "deployment",
					Parameters:   unboundedSection,
					Resources:    []v1alpha1.ResourceTemplate{{ID: "deployment", Template: webhookDeploymentBody()}},
				},
			},
		},
		{
			name:      "ClusterComponentType",
			validator: clustercomponenttype.NewValidator(limits.DefaultSchemaDefaults(), cost.WithMode(cost.ModeOff)),
			obj: &v1alpha1.ClusterComponentType{
				ObjectMeta: metav1.ObjectMeta{Name: "cct-warn"},
				Spec: v1alpha1.ClusterComponentTypeSpec{
					WorkloadType: "deployment",
					Parameters:   unboundedSection,
					Resources:    []v1alpha1.ResourceTemplate{{ID: "deployment", Template: webhookDeploymentBody()}},
				},
			},
		},
		{
			name:      "Trait",
			validator: trait.NewValidator(limits.DefaultSchemaDefaults(), cost.WithMode(cost.ModeOff)),
			obj: &v1alpha1.Trait{
				ObjectMeta: metav1.ObjectMeta{Name: "trait-warn", Namespace: "default"},
				Spec: v1alpha1.TraitSpec{
					Parameters: unboundedSection,
					Creates:    []v1alpha1.TraitCreate{{Template: webhookTemplateBody()}},
				},
			},
		},
		{
			name:      "ClusterTrait",
			validator: clustertrait.NewValidator(limits.DefaultSchemaDefaults(), cost.WithMode(cost.ModeOff)),
			obj: &v1alpha1.ClusterTrait{
				ObjectMeta: metav1.ObjectMeta{Name: "ctrait-warn"},
				Spec: v1alpha1.ClusterTraitSpec{
					Parameters: unboundedSection,
					Creates:    []v1alpha1.TraitCreate{{Template: webhookTemplateBody()}},
				},
			},
		},
		{
			name:      "EndpointType",
			validator: endpointtype.NewValidator(limits.DefaultSchemaDefaults(), cost.WithMode(cost.ModeOff)),
			obj: &v1alpha1.EndpointType{
				ObjectMeta: metav1.ObjectMeta{Name: "et-warn", Namespace: "default"},
				Spec: v1alpha1.EndpointTypeSpec{
					Parameters: unboundedSection,
					Resources:  []v1alpha1.ResourceTemplate{{ID: "cm", Template: webhookTemplateBody()}},
				},
			},
		},
		{
			name:      "ClusterEndpointType",
			validator: clusterendpointtype.NewValidator(limits.DefaultSchemaDefaults(), cost.WithMode(cost.ModeOff)),
			obj: &v1alpha1.ClusterEndpointType{
				ObjectMeta: metav1.ObjectMeta{Name: "cet-warn"},
				Spec: v1alpha1.ClusterEndpointTypeSpec{
					Parameters: unboundedSection,
					Resources:  []v1alpha1.ResourceTemplate{{ID: "cm", Template: webhookTemplateBody()}},
				},
			},
		},
		{
			name:      "ResourceType",
			validator: resourcetype.NewValidator(limits.DefaultSchemaDefaults(), cost.WithMode(cost.ModeOff)),
			obj: &v1alpha1.ResourceType{
				ObjectMeta: metav1.ObjectMeta{Name: "rt-warn", Namespace: "default"},
				Spec: v1alpha1.ResourceTypeSpec{
					Parameters: unboundedSection,
					Resources:  []v1alpha1.ResourceTypeManifest{{ID: "cm", Template: webhookTemplateBody()}},
				},
			},
		},
		{
			name:      "ClusterResourceType",
			validator: clusterresourcetype.NewValidator(limits.DefaultSchemaDefaults(), cost.WithMode(cost.ModeOff)),
			obj: &v1alpha1.ClusterResourceType{
				ObjectMeta: metav1.ObjectMeta{Name: "crt-warn"},
				Spec: v1alpha1.ClusterResourceTypeSpec{
					Parameters: unboundedSection,
					Resources:  []v1alpha1.ResourceTypeManifest{{ID: "cm", Template: webhookTemplateBody()}},
				},
			},
		},
		{
			name:      "Workflow",
			validator: workflow.NewValidator(cost.WithMode(cost.ModeOff)),
			obj: &v1alpha1.Workflow{
				ObjectMeta: metav1.ObjectMeta{Name: "wf-warn", Namespace: "default"},
				Spec: v1alpha1.WorkflowSpec{
					Parameters:  unboundedSection,
					RunTemplate: webhookWorkflowRunTemplateBody(),
				},
			},
		},
		{
			name:      "ClusterWorkflow",
			validator: clusterworkflow.NewValidator(cost.WithMode(cost.ModeOff)),
			obj: &v1alpha1.ClusterWorkflow{
				ObjectMeta: metav1.ObjectMeta{Name: "cwf-warn"},
				Spec: v1alpha1.ClusterWorkflowSpec{
					Parameters:  unboundedSection,
					RunTemplate: webhookWorkflowRunTemplateBody(),
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			warnings, err := tt.validator.ValidateCreate(context.Background(), tt.obj)
			assert.NoError(t, err)
			assert.Empty(t, warnings, "in ModeOff with defaults disabled, no warnings should be emitted")
		})
	}
}

func TestWebhooks_BoundWarningsWhenDefaultsEnabled(t *testing.T) {
	enabled := limits.DefaultSchemaDefaults()
	enabled.Enabled = true

	unboundedSection := &v1alpha1.SchemaSection{
		OpenAPIV3Schema: &runtime.RawExtension{
			Raw: []byte(`{
				"type": "object",
				"properties": {
					"items": {
						"type": "array",
						"items": {"type": "string", "maxLength": 8}
					}
				}
			}`),
		},
	}

	tests := []struct {
		name       string
		validator  validatorWithCreate
		obj        runtime.Object
		noWarnings bool
	}{
		{
			name:      "ComponentType",
			validator: componenttype.NewValidator(enabled, cost.WithMode(cost.ModeOff)),
			obj: &v1alpha1.ComponentType{
				ObjectMeta: metav1.ObjectMeta{Name: "ct-warn", Namespace: "default"},
				Spec: v1alpha1.ComponentTypeSpec{
					WorkloadType: "deployment",
					Parameters:   unboundedSection,
					Resources:    []v1alpha1.ResourceTemplate{{ID: "deployment", Template: webhookDeploymentBody()}},
				},
			},
		},
		{
			name:      "ClusterComponentType",
			validator: clustercomponenttype.NewValidator(enabled, cost.WithMode(cost.ModeOff)),
			obj: &v1alpha1.ClusterComponentType{
				ObjectMeta: metav1.ObjectMeta{Name: "cct-warn"},
				Spec: v1alpha1.ClusterComponentTypeSpec{
					WorkloadType: "deployment",
					Parameters:   unboundedSection,
					Resources:    []v1alpha1.ResourceTemplate{{ID: "deployment", Template: webhookDeploymentBody()}},
				},
			},
		},
		{
			name:      "Trait",
			validator: trait.NewValidator(enabled, cost.WithMode(cost.ModeOff)),
			obj: &v1alpha1.Trait{
				ObjectMeta: metav1.ObjectMeta{Name: "trait-warn", Namespace: "default"},
				Spec: v1alpha1.TraitSpec{
					Parameters: unboundedSection,
					Creates:    []v1alpha1.TraitCreate{{Template: webhookTemplateBody()}},
				},
			},
		},
		{
			name:      "ClusterTrait",
			validator: clustertrait.NewValidator(enabled, cost.WithMode(cost.ModeOff)),
			obj: &v1alpha1.ClusterTrait{
				ObjectMeta: metav1.ObjectMeta{Name: "ctrait-warn"},
				Spec: v1alpha1.ClusterTraitSpec{
					Parameters: unboundedSection,
					Creates:    []v1alpha1.TraitCreate{{Template: webhookTemplateBody()}},
				},
			},
		},
		{
			name:      "EndpointType",
			validator: endpointtype.NewValidator(enabled, cost.WithMode(cost.ModeOff)),
			obj: &v1alpha1.EndpointType{
				ObjectMeta: metav1.ObjectMeta{Name: "et-warn", Namespace: "default"},
				Spec: v1alpha1.EndpointTypeSpec{
					Parameters: unboundedSection,
					Resources:  []v1alpha1.ResourceTemplate{{ID: "cm", Template: webhookTemplateBody()}},
				},
			},
		},
		{
			name:      "ClusterEndpointType",
			validator: clusterendpointtype.NewValidator(enabled, cost.WithMode(cost.ModeOff)),
			obj: &v1alpha1.ClusterEndpointType{
				ObjectMeta: metav1.ObjectMeta{Name: "cet-warn"},
				Spec: v1alpha1.ClusterEndpointTypeSpec{
					Parameters: unboundedSection,
					Resources:  []v1alpha1.ResourceTemplate{{ID: "cm", Template: webhookTemplateBody()}},
				},
			},
		},
		{
			name:      "ResourceType",
			validator: resourcetype.NewValidator(enabled, cost.WithMode(cost.ModeOff)),
			obj: &v1alpha1.ResourceType{
				ObjectMeta: metav1.ObjectMeta{Name: "rt-warn", Namespace: "default"},
				Spec: v1alpha1.ResourceTypeSpec{
					Parameters: unboundedSection,
					Resources:  []v1alpha1.ResourceTypeManifest{{ID: "cm", Template: webhookTemplateBody()}},
				},
			},
		},
		{
			name:      "ClusterResourceType",
			validator: clusterresourcetype.NewValidator(enabled, cost.WithMode(cost.ModeOff)),
			obj: &v1alpha1.ClusterResourceType{
				ObjectMeta: metav1.ObjectMeta{Name: "crt-warn"},
				Spec: v1alpha1.ClusterResourceTypeSpec{
					Parameters: unboundedSection,
					Resources:  []v1alpha1.ResourceTypeManifest{{ID: "cm", Template: webhookTemplateBody()}},
				},
			},
		},
		{
			name:       "Workflow",
			validator:  workflow.NewValidator(cost.WithMode(cost.ModeOff)),
			noWarnings: true,
			obj: &v1alpha1.Workflow{
				ObjectMeta: metav1.ObjectMeta{Name: "wf-warn", Namespace: "default"},
				Spec: v1alpha1.WorkflowSpec{
					Parameters:  unboundedSection,
					RunTemplate: webhookWorkflowRunTemplateBody(),
				},
			},
		},
		{
			name:       "ClusterWorkflow",
			validator:  clusterworkflow.NewValidator(cost.WithMode(cost.ModeOff)),
			noWarnings: true,
			obj: &v1alpha1.ClusterWorkflow{
				ObjectMeta: metav1.ObjectMeta{Name: "cwf-warn"},
				Spec: v1alpha1.ClusterWorkflowSpec{
					Parameters:  unboundedSection,
					RunTemplate: webhookWorkflowRunTemplateBody(),
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			warnings, err := tt.validator.ValidateCreate(context.Background(), tt.obj)
			assert.NoError(t, err)
			if tt.noWarnings {
				assert.Empty(t, warnings, "webhooks without release-time schemaDefaults enforcement must not emit bound warnings")
				return
			}
			assert.NotEmpty(t, warnings, "when schema defaults are enabled, missing bound warnings should be emitted")
			assert.Contains(t, warnings[0], "using platform default")
		})
	}
}
