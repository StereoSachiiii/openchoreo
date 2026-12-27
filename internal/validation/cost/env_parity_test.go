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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	apiservercel "k8s.io/apiserver/pkg/cel"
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
	"github.com/openriti-platform/openriti/internal/validation/cost"
	endpointvalidation "github.com/openriti-platform/openriti/internal/validation/endpoint"
	"github.com/openriti-platform/openriti/internal/validation/resource"
	"github.com/openriti-platform/openriti/internal/validation/schemautil"
	"github.com/openriti-platform/openriti/internal/validation/workflow"
)

// TestCapsParity verifies that static and runtime paths share identical limits,
// cached base CEL environments, and custom ListsRangeLimit forwarding.
func TestCapsParity(t *testing.T) {
	assert.Equal(t, int64(10_000), limits.DefaultCELListsRangeLimit)
	assert.Equal(t, uint64(10_000), limits.DefaultCELForEachLimit)

	assert.Equal(t, uint64(1), limits.DefaultCELBudgetFactor)
	assert.Equal(t, 4_000_000*limits.DefaultCELBudgetFactor, limits.ReconcileBudget(4_000_000, 0))
	assert.Equal(t, limits.DefaultCELExpressionLimit*limits.DefaultCELBudgetFactor, limits.ReconcileBudget(0, 0))
	assert.Equal(t, uint64(4_000_000*3), limits.ReconcileBudget(4_000_000, 3))
	assert.Equal(t, uint64(math.MaxUint64), limits.ReconcileBudget(math.MaxUint64, 0))
	assert.Equal(t, uint64(math.MaxUint64), limits.ReconcileBudget(math.MaxUint64/2+1, 2))

	// BaseCELEnv caches by resolved ListsRangeLimit and enforces custom caps.
	env1, err := schemautil.BaseCELEnv(50)
	require.NoError(t, err)
	env2, err := schemautil.BaseCELEnv(50)
	require.NoError(t, err)
	assert.Same(t, env1, env2)

	okAST, okIssues := env1.Compile(`lists.range(50)`)
	require.NoError(t, okIssues.Err())
	okPrg, err := env1.Program(okAST)
	require.NoError(t, err)
	_, _, err = okPrg.Eval(cel.NoVars())
	require.NoError(t, err)

	overAST, overIssues := env1.Compile(`lists.range(51)`)
	require.NoError(t, overIssues.Err())
	overPrg, err := env1.Program(overAST)
	require.NoError(t, err)
	_, _, err = overPrg.Eval(cel.NoVars())
	require.Error(t, err, "lists.range(51) should fail when ListsRangeLimit is 50")
}

const kindComponentType = "ComponentType"

// TestEnvParity compiles CEL expressions from shipped samples through both the
// static schema-aware CEL environment and a runtime-style DynType CEL environment
// across ComponentType, Trait, ResourceType, and Workflow kinds.
func TestEnvParity(t *testing.T) {
	absPath, err := filepath.Abs("../../../samples")
	require.NoError(t, err)

	yamlFiles := collectSampleYAMLFiles(t, absPath)
	counts := map[string]int{}

	for _, file := range yamlFiles {
		content, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		for doc := range strings.SplitSeq(string(content), "\n---") {
			if strings.TrimSpace(doc) == "" {
				continue
			}
			kind, n := checkSampleDocParity(t, doc)
			if n > 0 {
				counts[kind] += n
			}
		}
	}

	t.Logf("Tested compile parity per kind: %v", counts)
	for _, kind := range []string{"ComponentType", "Trait", "ResourceType", "Workflow"} {
		assert.Greater(t, counts[kind], 0, "expected sample expressions for %s", kind)
	}
}

func collectSampleYAMLFiles(t *testing.T, root string) []string {
	t.Helper()
	var files []string
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		if strings.HasSuffix(path, ".yaml") || strings.HasSuffix(path, ".yml") {
			files = append(files, path)
		}
		return nil
	})
	require.NoError(t, err)
	return files
}

func checkSampleDocParity(t *testing.T, doc string) (string, int) {
	t.Helper()
	var header struct {
		Kind string `yaml:"kind"`
	}
	if yaml.Unmarshal([]byte(doc), &header) != nil {
		return "", 0
	}
	switch header.Kind {
	case "ComponentType", "ClusterComponentType":
		return "ComponentType", checkComponentTypeDoc(t, doc, header.Kind == "ClusterComponentType")
	case "Trait", "ClusterTrait":
		return "Trait", checkTraitDoc(t, doc, header.Kind == "ClusterTrait")
	case "ResourceType", "ClusterResourceType":
		return "ResourceType", checkResourceTypeDoc(t, doc)
	case "Workflow", "ClusterWorkflow":
		return "Workflow", checkWorkflowDoc(t, doc)
	default:
		return "", 0
	}
}

func decodeDocJSON(doc string, dst any) bool {
	jsonData, err := k8syaml.YAMLToJSON([]byte(doc))
	return err == nil && json.Unmarshal(jsonData, dst) == nil
}

func checkComponentTypeDoc(t *testing.T, doc string, cluster bool) int {
	t.Helper()
	var spec v1alpha1.ComponentTypeSpec
	if cluster {
		var obj v1alpha1.ClusterComponentType
		if !decodeDocJSON(doc, &obj) {
			return 0
		}
		spec = obj.Spec.ToComponentTypeSpec()
	} else {
		var obj v1alpha1.ComponentType
		if !decodeDocJSON(doc, &obj) {
			return 0
		}
		spec = obj.Spec
	}

	paramSchema, envSchema, _, _ := schemautil.ExtractAndValidateSchemas(
		spec.Parameters, spec.EnvironmentConfigs, field.NewPath("spec"), limits.DefaultSchemaDefaults(),
	)
	staticEnv, _, roots, err := component.BuildComponentCELEnvWithRoots(component.SchemaOptions{
		ParametersSchema:         paramSchema,
		EnvironmentConfigsSchema: envSchema,
	})
	require.NoError(t, err)
	runtimeEnv := buildRuntimeEnv(t, roots, true)

	exprs := collectValidationExprs(spec.Validations, spec.PreRenderValidations)
	exprs = append(exprs, collectResourceTemplateExprs(spec.Resources)...)
	return compileBothEnvs(t, exprs, staticEnv, runtimeEnv)
}

func checkTraitDoc(t *testing.T, doc string, cluster bool) int {
	t.Helper()
	var spec v1alpha1.TraitSpec
	if cluster {
		var obj v1alpha1.ClusterTrait
		if !decodeDocJSON(doc, &obj) {
			return 0
		}
		spec = obj.Spec.ToTraitSpec()
	} else {
		var obj v1alpha1.Trait
		if !decodeDocJSON(doc, &obj) {
			return 0
		}
		spec = obj.Spec
	}

	paramSchema, envSchema, _, _ := schemautil.ExtractAndValidateSchemas(
		spec.Parameters, spec.EnvironmentConfigs, field.NewPath("spec"), limits.DefaultSchemaDefaults(),
	)
	staticEnv, _, roots, err := component.BuildTraitCELEnvWithRoots(component.SchemaOptions{
		ParametersSchema:         paramSchema,
		EnvironmentConfigsSchema: envSchema,
	})
	require.NoError(t, err)
	runtimeEnv := buildRuntimeEnv(t, roots, true)

	exprs := collectValidationExprs(spec.Validations, spec.PreRenderValidations)
	for _, c := range spec.Creates {
		exprs = appendIfNonEmpty(exprs, c.IncludeWhen, c.ForEach)
		if c.ForEach == "" {
			exprs = append(exprs, extractRawTemplateExprs(c.Template)...)
		}
	}
	return compileBothEnvs(t, exprs, staticEnv, runtimeEnv)
}

func checkResourceTypeDoc(t *testing.T, doc string) int {
	t.Helper()
	var obj v1alpha1.ResourceType
	if !decodeDocJSON(doc, &obj) {
		return 0
	}
	spec := obj.Spec

	paramSchema, envSchema, _, _ := schemautil.ExtractAndValidateSchemas(
		spec.Parameters, spec.EnvironmentConfigs, field.NewPath("spec"), limits.DefaultSchemaDefaults(),
	)
	staticEnv, _, roots, err := resource.BuildResourceCELEnvWithRoots(resource.SchemaOptions{
		ParametersSchema:         paramSchema,
		EnvironmentConfigsSchema: envSchema,
	})
	require.NoError(t, err)
	runtimeEnv := buildRuntimeEnv(t, roots, false)

	var exprs []string
	for _, r := range spec.Resources {
		exprs = appendIfNonEmpty(exprs, r.IncludeWhen)
		exprs = append(exprs, extractRawTemplateExprs(r.Template)...)
	}
	return compileBothEnvs(t, exprs, staticEnv, runtimeEnv)
}

func checkWorkflowDoc(t *testing.T, doc string) int {
	t.Helper()
	var obj v1alpha1.Workflow
	if !decodeDocJSON(doc, &obj) {
		return 0
	}
	spec := obj.Spec

	paramSchema, _, _, _ := schemautil.ExtractAndValidateSchemas(
		spec.Parameters, nil, field.NewPath("spec"), limits.DefaultSchemaDefaults(),
	)
	staticEnv, _, roots, err := workflow.BuildWorkflowCELEnv(workflow.SchemaOptions{
		ParametersSchema: paramSchema,
	})
	require.NoError(t, err)
	runtimeEnv := buildRuntimeEnv(t, roots, false)

	exprs := extractRawTemplateExprs(spec.RunTemplate)
	for _, r := range spec.Resources {
		exprs = appendIfNonEmpty(exprs, r.IncludeWhen)
		exprs = append(exprs, extractRawTemplateExprs(r.Template)...)
	}
	return compileBothEnvs(t, exprs, staticEnv, runtimeEnv)
}

func buildRuntimeEnv(t *testing.T, roots map[string]*apiservercel.DeclType, includeComponentMacros bool) *cel.Env {
	t.Helper()
	opts := template.BaseCELExtensions()
	if includeComponentMacros {
		opts = append(opts, pipelinecontext.CELExtensions()...)
	}
	for name := range roots {
		opts = append(opts, cel.Variable(name, cel.DynType))
	}
	env, err := cel.NewEnv(opts...)
	require.NoError(t, err)
	return env
}

func collectValidationExprs(rules, preRender []v1alpha1.ValidationRule) []string {
	var out []string
	for _, r := range rules {
		out = appendIfNonEmpty(out, r.Rule)
	}
	for _, r := range preRender {
		out = appendIfNonEmpty(out, r.Rule)
	}
	return out
}

func collectResourceTemplateExprs(resources []v1alpha1.ResourceTemplate) []string {
	var out []string
	for _, r := range resources {
		out = appendIfNonEmpty(out, r.IncludeWhen, r.ForEach)
		if r.ForEach == "" {
			out = append(out, extractRawTemplateExprs(r.Template)...)
		}
	}
	return out
}

func appendIfNonEmpty(dst []string, items ...string) []string {
	for _, s := range items {
		if s != "" {
			dst = append(dst, s)
		}
	}
	return dst
}

func extractRawTemplateExprs(raw *runtime.RawExtension) []string {
	if raw == nil || len(raw.Raw) == 0 {
		return nil
	}
	var data any
	if json.Unmarshal(raw.Raw, &data) != nil {
		return nil
	}
	var out []string
	walkTemplateExprs(data, &out)
	return out
}

func walkTemplateExprs(data any, out *[]string) {
	switch v := data.(type) {
	case string:
		matches, err := template.FindCELExpressions(v)
		if err != nil {
			return
		}
		for _, m := range matches {
			*out = append(*out, m.InnerExpr)
		}
	case map[string]any:
		for k, val := range v {
			walkTemplateExprs(k, out)
			walkTemplateExprs(val, out)
		}
	case []any:
		for _, el := range v {
			walkTemplateExprs(el, out)
		}
	}
}

func compileBothEnvs(t *testing.T, rawExprs []string, staticEnv, runtimeEnv *cel.Env) int {
	t.Helper()
	count := 0
	for _, raw := range rawExprs {
		expr := cost.UnwrapCEL(raw)
		if expr == "" {
			continue
		}
		astStatic, issuesStatic := staticEnv.Compile(expr)
		astRuntime, issuesRuntime := runtimeEnv.Compile(expr)
		require.NoError(t, issuesStatic.Err(), "expr %q failed to compile in static env", expr)
		require.NoError(t, issuesRuntime.Err(), "expr %q failed to compile in runtime env", expr)
		assert.NotNil(t, astStatic)
		assert.NotNil(t, astRuntime)
		count++
	}
	return count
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
	resEnv, _, resRoots, err := resource.BuildResourceCELEnvWithRoots(resource.SchemaOptions{})
	require.NoError(t, err)
	_, _, resAppliedRoots, err := resource.ExtendEnvWithAppliedWithRoots(resEnv, resRoots, 1)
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
	_, _, wfRoots, err := workflow.BuildWorkflowCELEnv(workflow.SchemaOptions{})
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
