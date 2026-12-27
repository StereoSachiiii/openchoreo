// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package webhook_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/openriti-platform/openriti/api/v1alpha1"
	"github.com/openriti-platform/openriti/internal/validation/cost"
	"github.com/openriti-platform/openriti/internal/webhook/clusterworkflow"
	"github.com/openriti-platform/openriti/internal/webhook/componentrelease"
	"github.com/openriti-platform/openriti/internal/webhook/workflow"
)

func TestPR5Regressions_WorkflowEmptyParametersAndComponentReleaseStrictSchema(t *testing.T) {
	ctx := context.Background()

	t.Run("Workflow and ClusterWorkflow validate CEL syntax and types when parameters is empty or JSON null", func(t *testing.T) {
		emptyParamVariants := []struct {
			name string
			sec  *v1alpha1.SchemaSection
		}{
			{name: "empty SchemaSection", sec: &v1alpha1.SchemaSection{}},
			{name: "JSON null openAPIV3Schema", sec: &v1alpha1.SchemaSection{OpenAPIV3Schema: &runtime.RawExtension{Raw: []byte(`null`)}}},
		}

		badRunTemplate := &runtime.RawExtension{
			Raw: []byte(`{"apiVersion":"argoproj.io/v1alpha1","kind":"Workflow","metadata":{"name":"${metadata.workflowRunName}","namespace":"${metadata.namespace}"},"spec":{"arguments":{"parameters":[{"name":"bad","value":"${1 + }"}]}}}`),
		}
		badTypeRunTemplate := &runtime.RawExtension{
			Raw: []byte(`{"apiVersion":"argoproj.io/v1alpha1","kind":"Workflow","metadata":{"name":"${metadata.workflowRunName}","namespace":"${metadata.namespace}"},"spec":{"arguments":{"parameters":[{"name":"ok","value":"ok"}]}}}`),
		}
		badIncludeWhenResource := []v1alpha1.WorkflowResource{{
			ID:          "res",
			IncludeWhen: `${123}`,
			Template:    &runtime.RawExtension{Raw: []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"cm","namespace":"${metadata.namespace}"}}`)},
		}}

		wfVal := workflow.NewValidator(cost.WithMode(cost.ModeOff))
		cwfVal := clusterworkflow.NewValidator(cost.WithMode(cost.ModeEnforce))

		for _, v := range emptyParamVariants {
			t.Run("Workflow syntax "+v.name, func(t *testing.T) {
				wf := &v1alpha1.Workflow{
					ObjectMeta: metav1.ObjectMeta{Name: "wf-syntax", Namespace: "default"},
					Spec: v1alpha1.WorkflowSpec{
						Parameters:  v.sec,
						RunTemplate: badRunTemplate,
					},
				}
				_, err := wfVal.ValidateCreate(ctx, wf)
				require.Error(t, err, "Workflow with %s must reject invalid CEL syntax even in ModeOff", v.name)
			})

			t.Run("ClusterWorkflow includeWhen type "+v.name, func(t *testing.T) {
				cwf := &v1alpha1.ClusterWorkflow{
					ObjectMeta: metav1.ObjectMeta{Name: "cwf-type"},
					Spec: v1alpha1.ClusterWorkflowSpec{
						Parameters:  v.sec,
						RunTemplate: badTypeRunTemplate,
						Resources:   badIncludeWhenResource,
					},
				}
				_, err := cwfVal.ValidateCreate(ctx, cwf)
				require.Error(t, err, "ClusterWorkflow with %s must reject non-bool includeWhen", v.name)
			})
		}
	})

	t.Run("ComponentRelease rejects unknown OpenAPI keywords and negative bounds in embedded schemas", func(t *testing.T) {
		val := &componentrelease.Validator{}
		validCTTemplate := &runtime.RawExtension{
			Raw: []byte(`{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"app"}}`),
		}
		validTraitTemplate := &runtime.RawExtension{
			Raw: []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"cm"}}`),
		}

		badCTRel := &v1alpha1.ComponentRelease{
			ObjectMeta: metav1.ObjectMeta{Name: "cr-bad-ct", Namespace: "default"},
			Spec: v1alpha1.ComponentReleaseSpec{
				Workload: v1alpha1.WorkloadTemplateSpec{
					Container: v1alpha1.Container{Image: "nginx:1.25"},
				},
				ComponentType: v1alpha1.ComponentReleaseComponentType{
					Name: "deployment/svc",
					Spec: v1alpha1.ComponentTypeSpec{
						WorkloadType: "deployment",
						Parameters: &v1alpha1.SchemaSection{
							OpenAPIV3Schema: &runtime.RawExtension{
								Raw: []byte(`{"type":"object","properties":{"tags":{"type":"array","maxItem":10,"maxItems":-5,"items":{"type":"string"}}}}`),
							},
						},
						Resources: []v1alpha1.ResourceTemplate{{ID: "deployment", Template: validCTTemplate}},
					},
				},
			},
		}
		_, err := val.ValidateCreate(ctx, badCTRel)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unknown field")
		assert.Contains(t, err.Error(), "maxItems must be non-negative")

		badTraitRel := &v1alpha1.ComponentRelease{
			ObjectMeta: metav1.ObjectMeta{Name: "cr-bad-trait", Namespace: "default"},
			Spec: v1alpha1.ComponentReleaseSpec{
				Workload: v1alpha1.WorkloadTemplateSpec{
					Container: v1alpha1.Container{Image: "nginx:1.25"},
				},
				ComponentType: v1alpha1.ComponentReleaseComponentType{
					Name: "deployment/svc",
					Spec: v1alpha1.ComponentTypeSpec{
						WorkloadType: "deployment",
						Resources:    []v1alpha1.ResourceTemplate{{ID: "deployment", Template: validCTTemplate}},
					},
				},
				Traits: []v1alpha1.ComponentReleaseTrait{{
					Name: "bad-trait",
					Spec: v1alpha1.TraitSpec{
						Parameters: &v1alpha1.SchemaSection{
							OpenAPIV3Schema: &runtime.RawExtension{
								Raw: []byte(`{"type":"object","types":"typo","properties":{"x":{"type":"string","maxLength":-1}}}`),
							},
						},
						Creates: []v1alpha1.TraitCreate{{Template: validTraitTemplate}},
					},
				}},
			},
		}
		_, err = val.ValidateCreate(ctx, badTraitRel)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unknown field")
		assert.Contains(t, err.Error(), "maxLength must be non-negative")
	})
}
