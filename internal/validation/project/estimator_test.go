// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package project

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiextschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/openchoreo/openchoreo/api/v1alpha1"
	"github.com/openchoreo/openchoreo/internal/limits"
	"github.com/openchoreo/openchoreo/internal/validation/cost"
)

func TestBuildProjectCELEnv_CompilesContextExpressions(t *testing.T) {
	maxLen := int64(64)
	paramSchema := &apiextschema.Structural{
		Generic: apiextschema.Generic{Type: "object"},
		Properties: map[string]apiextschema.Structural{
			"tier": {
				Generic: apiextschema.Generic{Type: "string"},
				ValueValidation: &apiextschema.ValueValidation{
					MaxLength: &maxLen,
				},
			},
		},
	}

	env, _, roots, err := BuildProjectCELEnv(SchemaOptions{
		ParametersSchema: paramSchema,
	})
	require.NoError(t, err)
	require.Contains(t, roots, "metadata")
	require.Contains(t, roots, "dataplane")
	require.Contains(t, roots, "environment")
	require.Contains(t, roots, "gateway")
	require.Contains(t, roots, "parameters")
	require.Contains(t, roots, "environmentConfigs")

	for _, expr := range []string{
		`metadata.namespace`,
		`parameters.tier`,
		`has(environment.gateway)`,
		`dataplane.secretStore`,
	} {
		_, issues := env.Compile(expr)
		require.NoError(t, issues.Err(), "expr %q should compile", expr)
	}
}

func TestEstimate_ProjectTypeSpec(t *testing.T) {
	maxItems := int64(5)
	maxLen := int64(32)
	paramSchema := &apiextschema.Structural{
		Generic: apiextschema.Generic{Type: "object"},
		Properties: map[string]apiextschema.Structural{
			"namespaces": {
				Generic: apiextschema.Generic{Type: "array"},
				ValueValidation: &apiextschema.ValueValidation{
					MaxItems: &maxItems,
				},
				Items: &apiextschema.Structural{
					Generic: apiextschema.Generic{Type: "string"},
					ValueValidation: &apiextschema.ValueValidation{
						MaxLength: &maxLen,
					},
				},
			},
		},
	}

	spec := v1alpha1.ProjectTypeSpec{
		Validations: []v1alpha1.ValidationRule{
			{Rule: `${size(parameters.namespaces) > 0}`, Message: "at least one namespace"},
		},
		Resources: []v1alpha1.ResourceTemplate{
			{
				ID:          "ns",
				IncludeWhen: `${size(parameters.namespaces) > 0}`,
				ForEach:     `${parameters.namespaces}`,
				Var:         "ns",
				Template: &runtime.RawExtension{
					Raw: []byte(`{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"${metadata.namespace}-${ns}"}}`),
				},
			},
		},
	}

	est, err := Estimate(spec, paramSchema, nil, cost.WithLimits(limits.CELExecutionLimits{ListsRangeLimit: 500}))
	require.NoError(t, err)
	assert.Equal(t, cost.VerdictWithinBudget, est.Verdict)
	assert.Equal(t, uint64(5), est.TotalForEachExpansions)
}

func TestEstimate_ProjectTypeOverBudget(t *testing.T) {
	spec := v1alpha1.ProjectTypeSpec{
		Resources: []v1alpha1.ResourceTemplate{
			{
				ID:      "unbounded",
				ForEach: `${parameters.items}`,
				Var:     "item",
				Template: &runtime.RawExtension{
					Raw: []byte(`{"metadata":{"name":"${item}"}}`),
				},
			},
		},
	}

	unboundedSchema := &apiextschema.Structural{
		Generic: apiextschema.Generic{Type: "object"},
		Properties: map[string]apiextschema.Structural{
			"items": {
				Generic: apiextschema.Generic{Type: "array"},
				Items:   &apiextschema.Structural{Generic: apiextschema.Generic{Type: "string"}},
			},
		},
	}

	est, err := Estimate(spec, unboundedSchema, nil)
	require.NoError(t, err)
	assert.Equal(t, cost.VerdictOverBudget, est.Verdict)
}
