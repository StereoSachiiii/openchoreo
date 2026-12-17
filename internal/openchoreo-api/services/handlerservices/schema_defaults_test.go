// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package handlerservices

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	openchoreov1alpha1 "github.com/openchoreo/openchoreo/api/v1alpha1"
	authzcore "github.com/openchoreo/openchoreo/internal/authz/core"
	"github.com/openchoreo/openchoreo/internal/limits"
	"github.com/openchoreo/openchoreo/internal/openchoreo-api/config"
)

type allowAllPDP struct{}

func (allowAllPDP) Evaluate(context.Context, *authzcore.EvaluateRequest) (*authzcore.Decision, error) {
	return &authzcore.Decision{Decision: true, Context: &authzcore.DecisionContext{}}, nil
}

func (allowAllPDP) BatchEvaluate(context.Context, *authzcore.BatchEvaluateRequest) (*authzcore.BatchEvaluateResponse, error) {
	return &authzcore.BatchEvaluateResponse{}, nil
}

func (allowAllPDP) GetSubjectProfile(context.Context, *authzcore.ProfileRequest) (*authzcore.UserCapabilitiesResponse, error) {
	return &authzcore.UserCapabilitiesResponse{}, nil
}

// TestNewServices_SchemaDefaultsScopeGuardrail locks which API schema services inject
// platform schemaDefaults when enabled=true (the 8 release-enforced template kinds)
// and which stay unbounded to match admission webhooks (ProjectType, ClusterProjectType,
// Workflow, ClusterWorkflow).
func TestNewServices_SchemaDefaultsScopeGuardrail(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, openchoreov1alpha1.AddToScheme(scheme))

	unboundedParams := &openchoreov1alpha1.SchemaSection{
		OpenAPIV3Schema: &runtime.RawExtension{
			Raw: []byte(`{"type":"object","properties":{"tags":{"type":"array","items":{"type":"string"}}}}`),
		},
	}

	const ns, name = "default", "sample"
	nsMeta := metav1.ObjectMeta{Name: name, Namespace: ns}
	clusterMeta := metav1.ObjectMeta{Name: name}

	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&openchoreov1alpha1.ComponentType{ObjectMeta: nsMeta, Spec: openchoreov1alpha1.ComponentTypeSpec{Parameters: unboundedParams}},
		&openchoreov1alpha1.ClusterComponentType{ObjectMeta: clusterMeta, Spec: openchoreov1alpha1.ClusterComponentTypeSpec{Parameters: unboundedParams}},
		&openchoreov1alpha1.Trait{ObjectMeta: nsMeta, Spec: openchoreov1alpha1.TraitSpec{Parameters: unboundedParams}},
		&openchoreov1alpha1.ClusterTrait{ObjectMeta: clusterMeta, Spec: openchoreov1alpha1.ClusterTraitSpec{Parameters: unboundedParams}},
		&openchoreov1alpha1.EndpointType{ObjectMeta: nsMeta, Spec: openchoreov1alpha1.EndpointTypeSpec{Parameters: unboundedParams}},
		&openchoreov1alpha1.ClusterEndpointType{ObjectMeta: clusterMeta, Spec: openchoreov1alpha1.ClusterEndpointTypeSpec{Parameters: unboundedParams}},
		&openchoreov1alpha1.ResourceType{ObjectMeta: nsMeta, Spec: openchoreov1alpha1.ResourceTypeSpec{Parameters: unboundedParams}},
		&openchoreov1alpha1.ClusterResourceType{ObjectMeta: clusterMeta, Spec: openchoreov1alpha1.ClusterResourceTypeSpec{Parameters: unboundedParams}},
		&openchoreov1alpha1.ProjectType{ObjectMeta: nsMeta, Spec: openchoreov1alpha1.ProjectTypeSpec{Parameters: unboundedParams}},
		&openchoreov1alpha1.ClusterProjectType{ObjectMeta: clusterMeta, Spec: openchoreov1alpha1.ClusterProjectTypeSpec{Parameters: unboundedParams}},
		&openchoreov1alpha1.Workflow{ObjectMeta: nsMeta, Spec: openchoreov1alpha1.WorkflowSpec{Parameters: unboundedParams}},
		&openchoreov1alpha1.ClusterWorkflow{ObjectMeta: clusterMeta, Spec: openchoreov1alpha1.ClusterWorkflowSpec{Parameters: unboundedParams}},
	).Build()

	sd := limits.DefaultSchemaDefaults()
	sd.Enabled = true
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	svcs := NewServices(k8sClient, nil, allowAllPDP{}, nil, config.SecretManagementConfig{}, logger, nil, nil, config.ResourceTreeConfig{}, config.AuditConfig{}, sd)

	ctx := context.Background()
	cases := []struct {
		name           string
		expectInjected bool
		fetch          func() (map[string]any, error)
	}{
		{"ComponentType", true, func() (map[string]any, error) { return svcs.ComponentTypeService.GetComponentTypeSchema(ctx, ns, name) }},
		{"ClusterComponentType", true, func() (map[string]any, error) {
			return svcs.ClusterComponentTypeService.GetClusterComponentTypeSchema(ctx, name)
		}},
		{"Trait", true, func() (map[string]any, error) { return svcs.TraitService.GetTraitSchema(ctx, ns, name) }},
		{"ClusterTrait", true, func() (map[string]any, error) { return svcs.ClusterTraitService.GetClusterTraitSchema(ctx, name) }},
		{"EndpointType", true, func() (map[string]any, error) { return svcs.EndpointTypeService.GetEndpointTypeSchema(ctx, ns, name) }},
		{"ClusterEndpointType", true, func() (map[string]any, error) {
			return svcs.ClusterEndpointTypeService.GetClusterEndpointTypeSchema(ctx, name)
		}},
		{"ResourceType", true, func() (map[string]any, error) { return svcs.ResourceTypeService.GetResourceTypeSchema(ctx, ns, name) }},
		{"ClusterResourceType", true, func() (map[string]any, error) {
			return svcs.ClusterResourceTypeService.GetClusterResourceTypeSchema(ctx, name)
		}},
		{"ProjectType", false, func() (map[string]any, error) { return svcs.ProjectTypeService.GetProjectTypeSchema(ctx, ns, name) }},
		{"ClusterProjectType", false, func() (map[string]any, error) {
			return svcs.ClusterProjectTypeService.GetClusterProjectTypeSchema(ctx, name)
		}},
		{"Workflow", false, func() (map[string]any, error) { return svcs.WorkflowService.GetWorkflowSchema(ctx, ns, name) }},
		{"ClusterWorkflow", false, func() (map[string]any, error) { return svcs.ClusterWorkflowService.GetClusterWorkflowSchema(ctx, name) }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := tc.fetch()
			require.NoError(t, err)
			props, ok := raw["properties"].(map[string]any)
			require.True(t, ok, "schema must contain properties")
			tags, ok := props["tags"].(map[string]any)
			require.True(t, ok, "schema must contain tags property")

			_, hasMaxItems := tags["maxItems"]
			assert.Equal(t, tc.expectInjected, hasMaxItems, "unexpected maxItems injection state for %s", tc.name)
		})
	}
}
