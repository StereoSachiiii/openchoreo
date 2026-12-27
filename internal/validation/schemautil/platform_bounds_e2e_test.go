// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package schemautil_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"

	"github.com/openriti-platform/openriti/api/v1alpha1"
	"github.com/openriti-platform/openriti/internal/limits"
	"github.com/openriti-platform/openriti/internal/validation/cost"
	"github.com/openriti-platform/openriti/internal/validation/endpoint"
	"github.com/openriti-platform/openriti/internal/validation/resource"
	"github.com/openriti-platform/openriti/internal/validation/schemautil"
	"github.com/openriti-platform/openriti/internal/validation/workflow"
)

func TestSharedTreeEstimator_SingleExpressionLimit(t *testing.T) {
	rawSchema := []byte(`{
		"type": "object",
		"properties": {
			"items": {
				"type": "array",
				"maxItems": 1000,
				"items": { "type": "string", "maxLength": 64 }
			}
		}
	}`)
	section := &v1alpha1.SchemaSection{
		OpenAPIV3Schema: &runtime.RawExtension{Raw: rawSchema},
	}
	paramSchema, _, _, pErrs := schemautil.ExtractAndValidateSchemas(section, nil, field.NewPath("spec"), limits.DefaultSchemaDefaults())
	require.Empty(t, pErrs)

	// Single expression with cost ~3.14M (> 1M single-expression limit, < 5M cumulative budget)
	// must be marked VerdictOverBudget across all domain estimators.
	singleOverExpr := `${parameters.items.map(x, parameters.items.map(y, y)).size() > 0}`

	rtEst, err := resource.Estimate(v1alpha1.ResourceTypeSpec{
		Resources: []v1alpha1.ResourceTypeManifest{
			{
				ID:          "db",
				IncludeWhen: singleOverExpr,
				Template:    &runtime.RawExtension{Raw: []byte(`{"apiVersion":"v1","kind":"ConfigMap"}`)},
			},
		},
	}, paramSchema, nil)
	require.NoError(t, err)
	assert.Equal(t, cost.VerdictOverBudget, rtEst.Verdict, "ResourceType must reject single expression > limit even when total < budget")

	wfEst, err := workflow.Estimate(v1alpha1.WorkflowSpec{
		RunTemplate: &runtime.RawExtension{
			Raw: []byte(`{"apiVersion":"argoproj.io/v1alpha1","kind":"Workflow","metadata":{"name":"${metadata.workflowRunName}","namespace":"${metadata.namespace}","labels":{"store":"${workflowplane.secretStore}"}}}`),
		},
		Resources: []v1alpha1.WorkflowResource{
			{
				ID:          "secret",
				IncludeWhen: singleOverExpr,
				Template:    &runtime.RawExtension{Raw: []byte(`{"apiVersion":"v1","kind":"Secret"}`)},
			},
		},
	}, paramSchema)
	require.NoError(t, err)
	assert.Equal(t, cost.VerdictOverBudget, wfEst.Verdict, "Workflow must reject single expression > limit even when total < budget")

	eptEst, err := endpoint.Estimate(v1alpha1.EndpointTypeSpec{
		Validations: []v1alpha1.ValidationRule{
			{
				Message: "check host",
				Rule:    singleOverExpr,
			},
		},
		Resources: []v1alpha1.ResourceTemplate{
			{
				ID:       "route",
				Template: &runtime.RawExtension{Raw: []byte(`{"apiVersion":"gateway.networking.k8s.io/v1","kind":"HTTPRoute"}`)},
			},
		},
	}, paramSchema, nil)
	require.NoError(t, err)
	assert.Equal(t, cost.VerdictOverBudget, eptEst.Verdict, "EndpointType must reject single expression > limit even when total < budget")
}

func TestAllOfIntersectionTakesTightestBound(t *testing.T) {
	rawSchema := []byte(`{
		"type": "object",
		"properties": {
			"tags": {
				"allOf": [
					{"type": "array", "maxItems": 10, "items": {"type": "string"}},
					{"type": "array", "items": {"type": "string"}}
				]
			},
			"tight": {
				"allOf": [
					{"type": "array", "maxItems": 50, "items": {"type": "string"}},
					{"type": "array", "maxItems": 12, "items": {"type": "string"}}
				]
			},
			"nestedObj": {
				"allOf": [
					{"type": "object", "properties": {"items": {"type": "array", "items": {"type": "string"}}}},
					{"type": "object", "properties": {"items": {"type": "array", "maxItems": 20, "items": {"type": "string"}}}}
				]
			}
		}
	}`)
	section := &v1alpha1.SchemaSection{
		OpenAPIV3Schema: &runtime.RawExtension{Raw: rawSchema},
	}

	structural, _, _, sErrs := schemautil.ExtractAndValidateSchemas(section, nil, field.NewPath("spec"), limits.DefaultSchemaDefaults())
	require.Empty(t, sErrs)

	dt := schemautil.SchemaToDeclType(structural, "Parameters")
	require.NotNil(t, dt)

	tagsField := dt.Fields["tags"]
	require.NotNil(t, tagsField)
	assert.Equal(t, int64(10), tagsField.Type.MaxElements, "allOf must preserve declared maxItems=10 even when sibling omits it")

	tightField := dt.Fields["tight"]
	require.NotNil(t, tightField)
	assert.Equal(t, int64(12), tightField.Type.MaxElements, "allOf must take minimum declared bound min(50, 12) = 12")

	nestedObj := dt.Fields["nestedObj"]
	require.NotNil(t, nestedObj)
	nestedItems := nestedObj.Type.Fields["items"]
	require.NotNil(t, nestedItems)
	assert.Equal(t, int64(20), nestedItems.Type.MaxElements, "allOf overlapping properties must intersect to tightest declared maxItems=20")
}
