// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package workflow

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiextschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"

	"github.com/openriti-platform/openriti/api/v1alpha1"
	"github.com/openriti-platform/openriti/internal/validation/cost"
)

func TestEstimateWorkflowSpec(t *testing.T) {
	spec := v1alpha1.WorkflowSpec{
		RunTemplate: &runtime.RawExtension{
			Raw: []byte(`{"apiVersion": "batch/v1", "kind": "Job", "spec": {"template": {"spec": {"containers": [{"name": "worker", "image": "${parameters.image}"}]}}}}`),
		},
	}

	paramSchema := &apiextschema.Structural{
		Generic: apiextschema.Generic{
			Type: "object",
		},
		Properties: map[string]apiextschema.Structural{
			"image": {
				Generic: apiextschema.Generic{
					Type: "string",
				},
			},
		},
	}

	est, err := Estimate(spec, paramSchema)
	require.NoError(t, err)
	require.Greater(t, est.TotalCost, uint64(0))
}

func TestEstimateWorkflowSpec_ExternalRefNameUsesPreliminaryEnv(t *testing.T) {
	paramSchema := &apiextschema.Structural{
		Generic: apiextschema.Generic{Type: "object"},
		Properties: map[string]apiextschema.Structural{
			"secretName": {
				Generic: apiextschema.Generic{Type: "string"},
				ValueValidation: &apiextschema.ValueValidation{
					MaxLength: ptrInt64(64),
				},
			},
		},
	}

	t.Run("externalRef name referencing parameters succeeds", func(t *testing.T) {
		spec := v1alpha1.WorkflowSpec{
			ExternalRefs: []v1alpha1.ExternalRef{
				{ID: "git-creds", APIVersion: "openriti.dev/v1alpha1", Kind: "SecretReference", Name: "${parameters.secretName}"},
			},
			RunTemplate: &runtime.RawExtension{
				Raw: []byte(`{"apiVersion":"argoproj.io/v1alpha1","kind":"Workflow","metadata":{"name":"${metadata.workflowRunName}","namespace":"${metadata.namespace}"},"spec":{"ref":"${'git-creds' in externalRefs ? externalRefs['git-creds'].metadata.name : ''}"}}`),
			},
		}
		est, err := Estimate(spec, paramSchema)
		require.NoError(t, err)
		assert.Equal(t, cost.VerdictWithinBudget, est.Verdict)
	})

	t.Run("externalRef name referencing externalRefs fails compile and is over-budget", func(t *testing.T) {
		spec := v1alpha1.WorkflowSpec{
			ExternalRefs: []v1alpha1.ExternalRef{
				{ID: "self-ref", APIVersion: "openriti.dev/v1alpha1", Kind: "SecretReference", Name: "${externalRefs['other'].name}"},
			},
			RunTemplate: &runtime.RawExtension{
				Raw: []byte(`{"apiVersion":"argoproj.io/v1alpha1","kind":"Workflow","metadata":{"name":"${metadata.workflowRunName}","namespace":"${metadata.namespace}"}}`),
			},
		}
		est, err := Estimate(spec, paramSchema)
		require.NoError(t, err)
		assert.Equal(t, cost.VerdictOverBudget, est.Verdict)
	})
}

func TestValidateWorkflowCEL(t *testing.T) {
	paramSchema := &apiextschema.Structural{
		Generic: apiextschema.Generic{Type: "object"},
		Properties: map[string]apiextschema.Structural{
			"image":      {Generic: apiextschema.Generic{Type: "string"}},
			"enablePush": {Generic: apiextschema.Generic{Type: "boolean"}},
		},
	}
	basePath := field.NewPath("spec")

	t.Run("valid workflow expressions", func(t *testing.T) {
		errs := ValidateWorkflowCEL(
			&runtime.RawExtension{Raw: []byte(`{"apiVersion":"argoproj.io/v1alpha1","kind":"Workflow","metadata":{"name":"${metadata.workflowRunName}","namespace":"${metadata.namespace}"},"spec":{"image":"${parameters.image}","hasRef":"${'creds' in externalRefs}"}}`)},
			[]v1alpha1.WorkflowResource{
				{
					ID:          "secret",
					IncludeWhen: "${parameters.enablePush}",
					Template:    &runtime.RawExtension{Raw: []byte(`{"apiVersion":"v1","kind":"Secret","metadata":{"name":"s","namespace":"${metadata.namespace}"}}`)},
				},
			},
			[]v1alpha1.ExternalRef{
				{ID: "creds", APIVersion: "openriti.dev/v1alpha1", Kind: "SecretReference", Name: "${parameters.image}"},
			},
			paramSchema,
			basePath,
		)
		assert.Empty(t, errs)
	})

	t.Run("rejects externalRefs in externalRefs[].name", func(t *testing.T) {
		errs := ValidateWorkflowCEL(
			&runtime.RawExtension{Raw: []byte(`{"apiVersion":"argoproj.io/v1alpha1","kind":"Workflow","metadata":{"name":"w","namespace":"${metadata.namespace}"}}`)},
			nil,
			[]v1alpha1.ExternalRef{
				{ID: "creds", APIVersion: "openriti.dev/v1alpha1", Kind: "SecretReference", Name: "${externalRefs['other'].name}"},
			},
			paramSchema,
			basePath,
		)
		require.NotEmpty(t, errs)
		assert.Contains(t, errs.ToAggregate().Error(), "spec.externalRefs[0].name")
		assert.Contains(t, errs.ToAggregate().Error(), "undeclared reference to 'externalRefs'")
	})

	t.Run("rejects invalid runTemplate CEL, non-boolean includeWhen, and invalid resource template CEL", func(t *testing.T) {
		errs := ValidateWorkflowCEL(
			&runtime.RawExtension{Raw: []byte(`{"apiVersion":"argoproj.io/v1alpha1","kind":"Workflow","metadata":{"name":"${parameters.doesNotExist}","namespace":"${metadata.namespace}"}}`)},
			[]v1alpha1.WorkflowResource{
				{
					ID:          "secret",
					IncludeWhen: "${parameters.image}",
					Template:    &runtime.RawExtension{Raw: []byte(`{"apiVersion":"v1","kind":"Secret","metadata":{"name":"${bad !!!}","namespace":"${metadata.namespace}"}}`)},
				},
			},
			nil,
			paramSchema,
			basePath,
		)
		require.Len(t, errs, 3)
		errStr := errs.ToAggregate().Error()
		assert.Contains(t, errStr, "spec.runTemplate")
		assert.Contains(t, errStr, "includeWhen must return boolean")
		assert.Contains(t, errStr, "spec.resources[0].template")
	})
}

func ptrInt64(v int64) *int64 { return &v }
