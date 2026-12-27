// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package cost_test

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/cel-go/cel"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/util/validation/field"
	k8syaml "sigs.k8s.io/yaml"

	"github.com/openriti-platform/openriti/api/v1alpha1"
	"github.com/openriti-platform/openriti/internal/limits"
	pipelinecontext "github.com/openriti-platform/openriti/internal/pipeline/component/context"
	endpointpipeline "github.com/openriti-platform/openriti/internal/pipeline/endpoint"
	projectpipeline "github.com/openriti-platform/openriti/internal/pipeline/project"
	resourcepipeline "github.com/openriti-platform/openriti/internal/pipeline/resource"
	workflowpipeline "github.com/openriti-platform/openriti/internal/pipeline/workflow"
	"github.com/openriti-platform/openriti/internal/template"
	"github.com/openriti-platform/openriti/internal/validation/component"
	endpointvalidation "github.com/openriti-platform/openriti/internal/validation/endpoint"
	resourcevalidation "github.com/openriti-platform/openriti/internal/validation/resource"
	"github.com/openriti-platform/openriti/internal/validation/schemautil"
	workflowvalidation "github.com/openriti-platform/openriti/internal/validation/workflow"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	apiservercel "k8s.io/apiserver/pkg/cel"
)

// TestCapsParity verifies that static and runtime paths share identical limits.
func TestCapsParity(t *testing.T) {
	// Lists.range cap parity
	assert.Equal(t, int64(10_000), limits.DefaultCELListsRangeLimit)

	// ForEach cap parity (DefaultCELForEachLimit = 10000)
	assert.Equal(t, uint64(10_000), limits.DefaultCELForEachLimit)

	// Render budget factor & ReconcileBudget derivation (including overflow saturation)
	assert.Equal(t, uint64(1), limits.DefaultCELBudgetFactor)
	assert.Equal(t, 4_000_000*limits.DefaultCELBudgetFactor, limits.ReconcileBudget(4_000_000, 0))
	assert.Equal(t, limits.DefaultCELExpressionLimit*limits.DefaultCELBudgetFactor, limits.ReconcileBudget(0, 0))
	assert.Equal(t, uint64(4_000_000*3), limits.ReconcileBudget(4_000_000, 3))
	assert.Equal(t, uint64(math.MaxUint64), limits.ReconcileBudget(math.MaxUint64, 0))
	assert.Equal(t, uint64(math.MaxUint64), limits.ReconcileBudget(math.MaxUint64/2+1, 2))
}

const kindComponentType = "ComponentType"

// TestEnvParity compiles every shipped sample's CEL expressions through both:
// 1) The static validator's BaseEnv (GetBaseEnv())
// 2) The runtime engine's BaseCELExtensions()
func TestEnvParity(t *testing.T) {
	samplesDir := "../../../samples"
	absPath, err := filepath.Abs(samplesDir)
	require.NoError(t, err)

	var yamlFiles []string
	err = filepath.Walk(absPath, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		if strings.HasSuffix(path, ".yaml") || strings.HasSuffix(path, ".yml") {
			yamlFiles = append(yamlFiles, path)
		}
		return nil
	})
	require.NoError(t, err)

	engineCompOpts := append(template.BaseCELExtensions(), pipelinecontext.CELExtensions()...)
	for _, v := range []string{"metadata", "workload", "configurations", "dependencies", "dataplane", "environment", "gateway", "parameters", "environmentConfigs", "defaultNotificationChannel"} {
		engineCompOpts = append(engineCompOpts, cel.Variable(v, cel.DynType))
	}
	engineBaseEnv, err := cel.NewEnv(engineCompOpts...)
	require.NoError(t, err, "failed to build engine component CEL env")

	testedCount := 0

	for _, file := range yamlFiles {
		content, err := os.ReadFile(file)
		if err != nil {
			continue
		}

		docs := strings.Split(string(content), "\n---")
		for _, doc := range docs {
			if strings.TrimSpace(doc) == "" {
				continue
			}

			var header struct {
				Kind string `yaml:"kind"`
			}
			if yaml.Unmarshal([]byte(doc), &header) != nil {
				continue
			}

			if header.Kind == kindComponentType || header.Kind == "ClusterComponentType" {
				var ctSpec v1alpha1.ComponentTypeSpec
				if header.Kind == kindComponentType {
					var ct v1alpha1.ComponentType
					jsonData, err := k8syaml.YAMLToJSON([]byte(doc))
					if err != nil || json.Unmarshal(jsonData, &ct) != nil {
						continue
					}
					ctSpec = ct.Spec
				} else {
					var cct v1alpha1.ClusterComponentType
					jsonData, err := k8syaml.YAMLToJSON([]byte(doc))
					if err != nil || json.Unmarshal(jsonData, &cct) != nil {
						continue
					}
					ctSpec = cct.Spec.ToComponentTypeSpec()
				}

				paramSchema, envConfigSchema, _ := schemautil.ExtractAndValidateSchemas(
					ctSpec.Parameters, ctSpec.EnvironmentConfigs, field.NewPath("spec"),
				)

				val, err := component.NewCELValidator(component.ComponentTypeResource, component.SchemaOptions{
					ParametersSchema:         paramSchema,
					EnvironmentConfigsSchema: envConfigSchema,
				})
				if err != nil {
					continue
				}

				staticBaseEnv := val.GetBaseEnv()

				// Extract expressions from validations
				for _, r := range ctSpec.Validations {
					if r.Rule != "" {
						expr := strings.TrimSuffix(strings.TrimPrefix(r.Rule, "${"), "}")
						checkBothEnvs(t, expr, staticBaseEnv, engineBaseEnv)
						testedCount++
					}
				}
				for _, r := range ctSpec.PreRenderValidations {
					if r.Rule != "" {
						expr := strings.TrimSuffix(strings.TrimPrefix(r.Rule, "${"), "}")
						checkBothEnvs(t, expr, staticBaseEnv, engineBaseEnv)
						testedCount++
					}
				}
			}
		}
	}

	t.Logf("Tested env parity over %d expressions", testedCount)
	assert.Greater(t, testedCount, 0)
}

func checkBothEnvs(t *testing.T, expr string, staticEnv, engineEnv *cel.Env) {
	t.Helper()
	astStatic, issuesStatic := staticEnv.Compile(expr)
	astEngine, issuesEngine := engineEnv.Compile(expr)

	if issuesStatic != nil && issuesStatic.Err() != nil {
		assert.Error(t, issuesEngine.Err(), "expr %q compile failed in static but succeeded in engine", expr)
		return
	}
	require.NoError(t, issuesEngine.Err(), "expr %q compiled in static but failed in engine", expr)
	assert.NotNil(t, astStatic)
	assert.NotNil(t, astEngine)
}

// TestStaticVsRuntimeContextFieldParity verifies that every top-level root variable and
// nested runtime context field matches its static DeclType across all 5 template domains.
func TestStaticVsRuntimeContextFieldParity(t *testing.T) {
	fullGW := &v1alpha1.GatewaySpec{
		Ingress: &v1alpha1.GatewayNetworkSpec{
			External: &v1alpha1.GatewayEndpointSpec{
				Name: "ext", Namespace: "ns",
				HTTP:  &v1alpha1.GatewayListenerSpec{ListenerName: "http", Port: 80, Host: "h"},
				HTTPS: &v1alpha1.GatewayListenerSpec{ListenerName: "https", Port: 443, Host: "hs"},
				TLS:   &v1alpha1.GatewayListenerSpec{ListenerName: "tls", Port: 443, Host: "t"},
			},
			Internal: &v1alpha1.GatewayEndpointSpec{
				Name: "int", Namespace: "ns",
				HTTP: &v1alpha1.GatewayListenerSpec{ListenerName: "http", Port: 80, Host: "h"},
			},
		},
		Egress: &v1alpha1.GatewayNetworkSpec{
			External: &v1alpha1.GatewayEndpointSpec{Name: "e", Namespace: "ns", HTTP: &v1alpha1.GatewayListenerSpec{ListenerName: "http", Port: 80, Host: "h"}},
		},
	}
	dp := &v1alpha1.DataPlane{
		ObjectMeta: metav1.ObjectMeta{Name: "dp", Annotations: map[string]string{"k": "v"}},
		Spec: v1alpha1.DataPlaneSpec{
			SecretStoreRef:        &v1alpha1.SecretStoreRef{Name: "ss"},
			ObservabilityPlaneRef: &v1alpha1.ObservabilityPlaneRef{Kind: "ObservabilityPlane", Name: "op"},
			Gateway:               *fullGW,
		},
	}
	envObj := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{Name: "dev"},
		Spec:       v1alpha1.EnvironmentSpec{Gateway: *fullGW},
	}
	meta := pipelinecontext.MetadataContext{
		ComponentName: "c", ComponentUID: "u1", ProjectName: "p", ProjectUID: "u2",
		DataPlaneName: "dp", DataPlaneUID: "u3", EnvironmentName: "dev", EnvironmentUID: "u4",
		Name: "c-dev", Namespace: "dp-ns", ComponentNamespace: "default",
		Labels: map[string]string{"a": "b"}, Annotations: map[string]string{"k": "v"}, PodSelectors: map[string]string{"a": "b"},
	}

	// 1. Component
	_, _, compRoots, err := component.BuildComponentCELEnvWithRoots(component.SchemaOptions{})
	require.NoError(t, err)
	compCtx, err := pipelinecontext.BuildComponentContext(&pipelinecontext.ComponentContextInput{
		Component:     &v1alpha1.Component{ObjectMeta: metav1.ObjectMeta{Name: "c"}},
		ComponentType: &v1alpha1.ComponentType{ObjectMeta: metav1.ObjectMeta{Name: "ct"}},
		DataPlane:     dp,
		Environment:   envObj,
		Metadata:      meta,
	})
	require.NoError(t, err)
	assertDeepContextParity(t, "Component", compRoots, compCtx.ToMap())

	// 2. Trait
	_, _, traitRoots, err := component.BuildTraitCELEnvWithRoots(component.SchemaOptions{})
	require.NoError(t, err)
	traitCtx, err := pipelinecontext.BuildTraitContext(&pipelinecontext.TraitContextInput{
		TraitContextBase: pipelinecontext.TraitContextBase{DataPlane: dp, Environment: envObj, Metadata: meta},
		Trait:            &v1alpha1.Trait{ObjectMeta: metav1.ObjectMeta{Name: "tr"}},
		InstanceName:     "tr-1",
	})
	require.NoError(t, err)
	assertDeepContextParity(t, "Trait", traitRoots, traitCtx.ToMap())

	// 3. Endpoint
	_, _, epRoots, err := endpointvalidation.BuildEndpointCELEnv(endpointvalidation.SchemaOptions{})
	require.NoError(t, err)
	epBytes, err := json.Marshal(endpointpipeline.BaseContext{
		Metadata:           endpointpipeline.MetadataContext{Name: "n", Namespace: "ns", Labels: map[string]string{"a": "b"}, Annotations: map[string]string{"k": "v"}},
		Parameters:         map[string]any{},
		EnvironmentConfigs: map[string]any{},
		Visibility:         []string{"external"},
		Backends:           []endpointpipeline.Backend{{Name: "b", ServiceName: "s", Namespace: "ns", Port: 80, BasePath: "/"}},
		Rules:              []endpointpipeline.Rule{{Name: "r", Backends: []endpointpipeline.Backend{{Name: "b"}}}},
		DataPlane:          projectpipeline.BuildDataPlaneContext(dp),
		Environment:        projectpipeline.BuildEnvironmentContext(envObj, dp),
		Gateway:            projectpipeline.BuildEnvironmentContext(envObj, dp).Gateway,
	})
	require.NoError(t, err)
	var epMap map[string]any
	require.NoError(t, json.Unmarshal(epBytes, &epMap))
	assertDeepContextParity(t, "Endpoint", epRoots, epMap)

	// 4. Resource
	resEnv, _, resRoots, err := resourcevalidation.BuildResourceCELEnvWithRoots(resourcevalidation.SchemaOptions{})
	require.NoError(t, err)
	_, _, resAppliedRoots, err := resourcevalidation.ExtendEnvWithAppliedWithRoots(resEnv, resRoots, 1)
	require.NoError(t, err)
	resBytes, err := json.Marshal(resourcepipeline.BaseContext{
		Metadata:           resourcepipeline.MetadataContext{Name: "n", Namespace: "ns", Labels: map[string]string{"a": "b"}, Annotations: map[string]string{"k": "v"}},
		Parameters:         map[string]any{},
		EnvironmentConfigs: map[string]any{},
		DataPlane:          resourcepipeline.BuildDataPlaneContext(dp),
		Environment:        resourcepipeline.BuildEnvironmentContext(envObj, dp),
		Gateway:            resourcepipeline.BuildEnvironmentContext(envObj, dp).Gateway,
	})
	require.NoError(t, err)
	var resMap map[string]any
	require.NoError(t, json.Unmarshal(resBytes, &resMap))
	assertDeepContextParity(t, "Resource(base)", resRoots, resMap)
	resMap["applied"] = map[string]any{}
	assertDeepContextParity(t, "Resource(applied)", resAppliedRoots, resMap)

	// 5. Workflow
	_, _, wfRoots, err := workflowvalidation.BuildWorkflowCELEnv(workflowvalidation.SchemaOptions{})
	require.NoError(t, err)
	wfMap, err := workflowpipeline.NewPipeline().BuildCELContext(&workflowpipeline.RenderInput{
		Workflow:    &v1alpha1.Workflow{},
		WorkflowRun: &v1alpha1.WorkflowRun{},
		Context:     workflowpipeline.WorkflowContext{NamespaceName: "ns", WorkflowRunName: "run", Labels: map[string]string{"a": "b"}},
	})
	require.NoError(t, err)
	assertDeepContextParity(t, "Workflow", wfRoots, wfMap)
}

func assertDeepContextParity(t *testing.T, domain string, roots map[string]*apiservercel.DeclType, rt map[string]any) {
	t.Helper()
	for k, v := range rt {
		dt, ok := roots[k]
		if !assert.True(t, ok, "[%s] runtime root %q missing from static DeclType roots", domain, k) {
			continue
		}
		assertDeepContextNode(t, domain+"."+k, dt, v)
	}
	for k := range roots {
		assert.Contains(t, rt, k, "[%s] static root %q missing from runtime context map", domain, k)
	}
}

func assertDeepContextNode(t *testing.T, path string, dt *apiservercel.DeclType, val any) {
	t.Helper()
	if dt == nil || dt.CelType() == cel.DynType {
		return
	}
	if m, ok := val.(map[string]any); ok {
		if dt.IsMap() {
			for k, elem := range m {
				assertDeepContextNode(t, path+"["+k+"]", dt.ElemType, elem)
			}
			return
		}
		if dt.IsObject() {
			for k, elem := range m {
				f, ok := dt.Fields[k]
				if !assert.True(t, ok, "%s.%s present in runtime map, missing in static DeclType %s", path, k, dt.TypeName()) {
					continue
				}
				assertDeepContextNode(t, path+"."+k, f.Type, elem)
			}
		}
	}
	if list, ok := val.([]any); ok && dt.IsList() && len(list) > 0 {
		assertDeepContextNode(t, path+"[0]", dt.ElemType, list[0])
	}
}
