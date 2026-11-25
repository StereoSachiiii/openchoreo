// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package cost_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiextschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	apiservercel "k8s.io/apiserver/pkg/cel"
	k8syaml "sigs.k8s.io/yaml"

	"github.com/openchoreo/openchoreo/api/v1alpha1"
	"github.com/openchoreo/openchoreo/internal/limits"
	workflowpipeline "github.com/openchoreo/openchoreo/internal/pipeline/workflow"
	"github.com/openchoreo/openchoreo/internal/validation/component"
	"github.com/openchoreo/openchoreo/internal/validation/cost"
	"github.com/openchoreo/openchoreo/internal/validation/decltype"
	"github.com/openchoreo/openchoreo/internal/validation/endpoint"
	"github.com/openchoreo/openchoreo/internal/validation/resource"
	"github.com/openchoreo/openchoreo/internal/validation/schemautil"
)

func TestPlatformBounds_SyncWithWorkloadCRD(t *testing.T) {
	// Verify reflect.go bounds match Workload CRD limits across all CEL context roots
	val, err := component.NewCELValidator(component.ComponentTypeResource, component.SchemaOptions{})
	require.NoError(t, err)
	roots := val.GetRootTypes()
	require.NotNil(t, roots)

	workloadType := roots["workload"]
	require.NotNil(t, workloadType)
	endpointsField := workloadType.Fields["endpoints"]
	require.NotNil(t, endpointsField)
	assert.Equal(t, int64(128), endpointsField.Type.MaxElements)

	configType := roots["configurations"]
	require.NotNil(t, configType)
	configsField := configType.Fields["configs"]
	require.NotNil(t, configsField)
	envsField := configsField.Type.Fields["envs"]
	require.NotNil(t, envsField)
	assert.Equal(t, int64(1024), envsField.Type.MaxElements)
	filesField := configsField.Type.Fields["files"]
	require.NotNil(t, filesField)
	assert.Equal(t, int64(256), filesField.Type.MaxElements)

	// Verify workload.endpoints value (WorkloadEndpoint / EndpointData) visibility slice limit = 4
	require.NotNil(t, endpointsField.Type.ElemType)
	visibilityField := endpointsField.Type.ElemType.Fields["visibility"]
	require.NotNil(t, visibilityField)
	assert.Equal(t, int64(4), visibilityField.Type.MaxElements)

	// Verify workload.container.{image,command,args} match CRD limits
	containerField := workloadType.Fields["container"]
	require.NotNil(t, containerField)
	assert.Equal(t, int64(1024), containerField.Type.Fields["image"].Type.MaxElements)
	assert.Equal(t, int64(32), containerField.Type.Fields["command"].Type.MaxElements)
	assert.Equal(t, int64(128), containerField.Type.Fields["args"].Type.MaxElements)

	// Verify dependencies.* match CRD limits
	depsType := roots["dependencies"]
	require.NotNil(t, depsType)
	assert.Equal(t, int64(50), depsType.Fields["items"].Type.MaxElements)
	assert.Equal(t, int64(50), depsType.Fields["resources"].Type.MaxElements)
	assert.Equal(t, int64(1024), depsType.Fields["envVars"].Type.MaxElements)
	assert.Equal(t, int64(256), depsType.Fields["volumeMounts"].Type.MaxElements)
	assert.Equal(t, int64(256), depsType.Fields["volumes"].Type.MaxElements)

	// Verify derived.* (macro targets for configurations.to*(), dependencies.to*(), workload.to*())
	derivedType := roots["derived"]
	require.NotNil(t, derivedType)
	assert.Equal(t, int64(1), derivedType.Fields["configEnvs"].Type.MaxElements)
	assert.Equal(t, int64(1), derivedType.Fields["secretEnvs"].Type.MaxElements)
	assert.Equal(t, int64(2), derivedType.Fields["containerEnvFrom"].Type.MaxElements)
	assert.Equal(t, int64(512), derivedType.Fields["configVolumeMounts"].Type.MaxElements)
	assert.Equal(t, int64(512), derivedType.Fields["configVolumes"].Type.MaxElements)
	assert.Equal(t, int64(128), derivedType.Fields["servicePorts"].Type.MaxElements)
	assert.Equal(t, int64(1024), derivedType.Fields["dependencyEnvVars"].Type.MaxElements)
	assert.Equal(t, int64(256), derivedType.Fields["dependencyVolumeMounts"].Type.MaxElements)
	assert.Equal(t, int64(256), derivedType.Fields["dependencyVolumes"].Type.MaxElements)
	assert.Equal(t, int64(128), derivedType.Fields["endpointResources"].Type.MaxElements)
	assert.Equal(t, int64(256), derivedType.Fields["endpointResources"].Type.ElemType.MaxElements)

	// Verify metadata.labels and metadata.annotations are intentionally unbounded (MaxElements == 0)
	metaType := roots["metadata"]
	require.NotNil(t, metaType)
	assert.Equal(t, int64(8), metaType.Fields["podSelectors"].Type.MaxElements)
	assert.Equal(t, int64(0), metaType.Fields["labels"].Type.MaxElements)
	assert.Equal(t, int64(0), metaType.Fields["annotations"].Type.MaxElements)
}

func TestWorkload_SingleContainerInvariant(t *testing.T) {
	// Guard against silent breakage of the configurations.toConfigEnvsByContainer outer loop bound = 1
	wType := reflect.TypeFor[v1alpha1.WorkloadTemplateSpec]()
	_, hasContainers := wType.FieldByName("Containers")
	assert.False(t, hasContainers, "WorkloadTemplateSpec has grown a Containers slice; update configurations.toConfigEnvsByContainer loop bound!")

	containerField, hasContainer := wType.FieldByName("Container")
	assert.True(t, hasContainer, "WorkloadTemplateSpec must have Container field")
	assert.Equal(t, reflect.TypeFor[v1alpha1.Container](), containerField.Type)
}

func TestStaticCost_QuadraticRejection(t *testing.T) {
	val, err := component.NewCELValidator(component.ComponentTypeResource, component.SchemaOptions{})
	assert.NoError(t, err)

	baseEnv := val.GetBaseEnv()

	// Negative Test: Quadratic loop over configurations.configs.envs (N=1024)
	// Calculated static cost is ~231M > 2,000,000 budget -> VerdictOverBudget
	exprEnv := `configurations.configs.envs.map(a, configurations.configs.envs.map(b, a.name + b.name)).size()`
	_, issues := baseEnv.Compile(exprEnv)
	if issues != nil && issues.Err() != nil {
		t.Logf("Compile error for exprEnv: %v", issues.Err())
	}
	estEnv := component.EstimateExpression(val, exprEnv, baseEnv, "resources[test].template.data")
	t.Logf("estEnv: cost=%d, verdict=%s", estEnv.Cost, estEnv.Verdict)
	assert.Equal(t, cost.VerdictOverBudget, estEnv.Verdict, "quadratic over 1024 env vars must be rejected as OVER budget")
	assert.Greater(t, estEnv.Cost, cost.MaxCumulativeRenderBudget)
}

func TestStaticCost_LinearFilterEndpointsAdmission(t *testing.T) {
	val, err := component.NewCELValidator(component.ComponentTypeResource, component.SchemaOptions{})
	assert.NoError(t, err)

	baseEnv := val.GetBaseEnv()

	// Positive Test: Legitimate linear transformMap with filtering over workload.endpoints (N=128)
	// (This matches the HTTPRoute endpoint filtering pattern used in service.yaml)
	exprEndpoints := `workload.endpoints.transformMap(name, ep, "external" in ep.visibility, ep).size()`
	_, issues2 := baseEnv.Compile(exprEndpoints)
	if issues2 != nil && issues2.Err() != nil {
		t.Logf("Compile error for exprEndpoints: %v", issues2.Err())
	}
	estEndpoints := component.EstimateExpression(val, exprEndpoints, baseEnv, "resources[test].template.data")
	t.Logf("estEndpoints: cost=%d, verdict=%s", estEndpoints.Cost, estEndpoints.Verdict)
	assert.Equal(t, cost.VerdictWithinBudget, estEndpoints.Verdict, "linear filter over 128 endpoints must be admitted as WITHIN budget")
	assert.LessOrEqual(t, estEndpoints.Cost, cost.MaxCumulativeRenderBudget)
}

func TestServiceComponentType_StaticCostWithinBudget(t *testing.T) {
	serviceYAMLPath := "../../../samples/getting-started/component-types/service.yaml"
	data, err := os.ReadFile(serviceYAMLPath)
	assert.NoError(t, err)

	var ct v1alpha1.ComponentType
	// Convert YAML to JSON so runtime.RawExtension (Template.Raw) is properly populated
	jsonData, err := k8syaml.YAMLToJSON(data)
	assert.NoError(t, err)
	err = json.Unmarshal(jsonData, &ct)
	assert.NoError(t, err)

	valPath := field.NewPath("spec")
	paramSchema, envConfigSchema, _ := schemautil.ExtractAndValidateSchemas(ct.Spec.Parameters, ct.Spec.EnvironmentConfigs, valPath)

	est, err := component.EstimateComponentType(ct.Spec, paramSchema, envConfigSchema)
	assert.NoError(t, err)

	t.Logf("service.yaml overall: TotalCost=%d, Verdict=%s", est.TotalCost, est.Verdict)
	for _, r := range est.Resources {
		t.Logf("  resource %s: Cost=%d, Verdict=%s, LoopBound=%d, ExprCount=%d", r.ID, r.TotalCost, r.Verdict, r.LoopBound, len(r.Expressions))
		for _, e := range r.Expressions {
			t.Logf("    expr at %s: verdict=%s, cost=%d, expr=%s", e.FieldPath, e.Verdict, e.Cost, e.Expression)
		}
	}

	// All resources in service.yaml evaluate to VerdictWithinBudget
	assert.Equal(t, cost.VerdictWithinBudget, est.Verdict)
	assert.LessOrEqual(t, est.TotalCost, cost.MaxCumulativeRenderBudget)

	for _, r := range est.Resources {
		assert.Equal(t, cost.VerdictWithinBudget, r.Verdict, "resource %s must be VerdictWithinBudget", r.ID)
		assert.LessOrEqual(t, r.TotalCost, cost.MaxCumulativeRenderBudget, "resource %s cost must be within budget", r.ID)
		assert.Greater(t, r.TotalCost, uint64(0), "resource %s cost must be non-zero", r.ID)
	}

	// Validate with WebhookCostChecker in warn mode (default mode) - admits without warnings
	checkerWarn := cost.NewWebhookCostChecker(cost.WithMode(cost.ModeWarn))
	schemas := cost.SchemaPair{Parameters: paramSchema, EnvironmentConfigs: envConfigSchema}
	warnings, err := checkerWarn.CheckCreate(context.Background(), "ComponentType", ct.Name, schemas, estCT(&ct, schemas))
	assert.NoError(t, err, "service.yaml must be admitted under default warn mode")
	assert.Empty(t, warnings, "service.yaml produces zero ratchet/UNKNOWN warnings under warn mode")

	// Validate with WebhookCostChecker in enforce mode - must admit cleanly!
	checkerEnforce := cost.NewWebhookCostChecker(cost.WithMode(cost.ModeEnforce))
	warningsEnforce, errEnforce := checkerEnforce.CheckCreate(context.Background(), "ComponentType", ct.Name, schemas, estCT(&ct, schemas))
	assert.NoError(t, errEnforce, "service.yaml must be admitted under enforce mode")
	assert.Empty(t, warningsEnforce)

	// Verify all getting-started component-types admit cleanly under ModeEnforce with Option A default
	for _, sampleFile := range []string{"service.yaml", "webapp.yaml", "worker.yaml", "scheduled-task.yaml"} {
		samplePath := "../../../samples/getting-started/component-types/" + sampleFile
		rawSample, err := os.ReadFile(samplePath)
		assert.NoError(t, err, sampleFile)
		var sampleCT v1alpha1.ComponentType
		sampleJSON, err := k8syaml.YAMLToJSON(rawSample)
		assert.NoError(t, err, sampleFile)
		assert.NoError(t, json.Unmarshal(sampleJSON, &sampleCT), sampleFile)
		pSchema, eSchema, _ := schemautil.ExtractAndValidateSchemas(sampleCT.Spec.Parameters, sampleCT.Spec.EnvironmentConfigs, valPath)
		s := cost.SchemaPair{Parameters: pSchema, EnvironmentConfigs: eSchema}
		w, err := checkerEnforce.CheckCreate(context.Background(), "ComponentType", sampleCT.Name, s, estCT(&sampleCT, s))
		assert.NoError(t, err, "%s must be admitted under enforce mode with Option A default", sampleFile)
		assert.Empty(t, w, "%s should emit no warnings under enforce mode", sampleFile)
	}
}

func TestStaticCost_GatewayHostnamesWithinBudget(t *testing.T) {
	val, err := component.NewCELValidator(component.ComponentTypeResource, component.SchemaOptions{})
	assert.NoError(t, err)

	baseEnv := val.GetBaseEnv()

	expr := `[gateway.ingress.external.?http, gateway.ingress.external.?https]
          .filter(g, g.hasValue()).map(g, g.value().host).distinct()
          .map(h, metadata.environmentName + "-" + metadata.componentNamespace + "." + h)`

	est := component.EstimateExpression(val, expr, baseEnv, "resources[test].template.spec.hostnames")
	assert.Equal(t, cost.VerdictWithinBudget, est.Verdict)
	assert.LessOrEqual(t, est.Cost, cost.MaxCumulativeRenderBudget)
}

func TestStaticCost_DistinctChainedComprehensionPreservesSize(t *testing.T) {
	val, err := component.NewCELValidator(component.ComponentTypeResource, component.SchemaOptions{})
	assert.NoError(t, err)

	baseEnv := val.GetBaseEnv()

	// Regression guard: distinct() must propagate ResultSize so subsequent comprehensions stay known and within budget.
	expr := `["a", "b"].distinct().map(h, h)`
	est := component.EstimateExpression(val, expr, baseEnv, "resources[test].template.data")
	assert.Equal(t, cost.VerdictWithinBudget, est.Verdict, "comprehensions chained on distinct() must evaluate as known and within budget")
	assert.LessOrEqual(t, est.Cost, cost.MaxCumulativeRenderBudget)
}

func TestLoopVariableRenameInvariance(t *testing.T) {
	val, err := component.NewCELValidator(component.ComponentTypeResource, component.SchemaOptions{})
	assert.NoError(t, err)

	// Original variable name: envConfig
	resOriginal := v1alpha1.ResourceTemplate{
		ID:      "env-config",
		ForEach: "${configurations.toConfigEnvsByContainer()}",
		Var:     "envConfig",
		Template: &runtime.RawExtension{
			Raw: []byte(`{"data": "${envConfig.envs.transformMapEntry(index, env, {env.name: env.value})}", "metadata": {"name": "${envConfig.resourceName}"}}`),
		},
	}
	estOriginal, err := component.EstimateResource(val, resOriginal)
	assert.NoError(t, err)

	// Renamed variable name: cfg (arbitrary author choice)
	resRenamed := v1alpha1.ResourceTemplate{
		ID:      "env-config",
		ForEach: "${configurations.toConfigEnvsByContainer()}",
		Var:     "cfg",
		Template: &runtime.RawExtension{
			Raw: []byte(`{"data": "${cfg.envs.transformMapEntry(index, env, {env.name: env.value})}", "metadata": {"name": "${cfg.resourceName}"}}`),
		},
	}
	estRenamed, err := component.EstimateResource(val, resRenamed)
	assert.NoError(t, err)

	assert.Equal(t, cost.VerdictWithinBudget, estOriginal.Verdict)
	assert.Equal(t, cost.VerdictWithinBudget, estRenamed.Verdict)
	assert.Equal(t, estOriginal.TotalCost, estRenamed.TotalCost, "renaming loop variable must produce identical cost")
}

func TestAggregator_ForEachPathEdgeCases(t *testing.T) {
	val, err := component.NewCELValidator(component.ComponentTypeResource, component.SchemaOptions{})
	assert.NoError(t, err)

	// Case 1: Method argument containing dots, e.g. foo.bar(nested.arg) -> shape rejected, falls back to UNKNOWN
	resWithDotsInArg := v1alpha1.ResourceTemplate{
		ID:      "dot-arg-loop",
		ForEach: "${configurations.toConfigEnvsByContainer(extra.arg.foo)}",
		Var:     "item",
		Template: &runtime.RawExtension{
			Raw: []byte(`{"metadata": {"name": "test"}}`),
		},
	}
	est1, _ := component.EstimateResource(val, resWithDotsInArg)
	assert.Equal(t, cost.VerdictUnknown, est1.Verdict, "dots in method args must fall back to UNKNOWN")
	assert.Equal(t, cost.MaxForEachItemsPerLoop, est1.LoopBound)

	// Case 2: Nested parens in method call -> shape rejected, falls back to UNKNOWN
	resNestedParens := v1alpha1.ResourceTemplate{
		ID:      "nested-paren-loop",
		ForEach: "${configurations.toConfigEnvsByContainer(foo())}",
		Var:     "item",
		Template: &runtime.RawExtension{
			Raw: []byte(`{"metadata": {"name": "test"}}`),
		},
	}
	est2, _ := component.EstimateResource(val, resNestedParens)
	assert.Equal(t, cost.VerdictUnknown, est2.Verdict, "nested parens must fall back to UNKNOWN")
	assert.Equal(t, cost.MaxForEachItemsPerLoop, est2.LoopBound)
}

func TestWebhookCostChecker_DetailedDiagnostics(t *testing.T) {
	checker := cost.NewWebhookCostChecker(cost.WithMode(cost.ModeEnforce))

	// Construct ComponentType with unbounded list parameter
	ct := &v1alpha1.ComponentType{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-diagnostic-unknown",
		},
		Spec: v1alpha1.ComponentTypeSpec{
			WorkloadType: "deployment",
			Resources: []v1alpha1.ResourceTemplate{
				{
					ID: "test-res",
					Template: &runtime.RawExtension{
						Raw: []byte(`{"command": "${parameters.unboundedList.map(a, a + '-suff')}"}`),
					},
				},
			},
		},
	}

	_, err := checker.CheckCreate(context.Background(), "ComponentType", ct.Name, cost.SchemaPair{}, estCT(ct, cost.SchemaPair{}))
	assert.Error(t, err)
	errMsg := err.Error()

	// Assert that the message identifies the verdict, the offending expression, field path, and hint
	assert.Contains(t, errMsg, `ComponentType "test-diagnostic-unknown" CEL cost verdict: UNKNOWN`)
	assert.Contains(t, errMsg, `Resource "test-res"`)
	assert.Contains(t, errMsg, `parameters.unboundedList.map(a, a + '-suff')`)
	assert.Contains(t, errMsg, `resources[test-res].template.command`)
	assert.Contains(t, errMsg, `add 'maxItems' to array parameters in spec.parameters.openAPIV3Schema`)
}

func TestWebhookCostChecker_ActionableMissingSchemaDiagnostics(t *testing.T) {
	checker := cost.NewWebhookCostChecker(cost.WithMode(cost.ModeEnforce))

	// Array with maxItems: 15, but missing maxLength on its string elements
	// (15^3 = 3,375 iterations * ~825 units per 4096-byte string concat = ~2.78M > 2,000,000 limit)
	fifteen := int64(15)
	paramSchema := &apiextschema.Structural{
		Generic: apiextschema.Generic{Type: "object"},
		Properties: map[string]apiextschema.Structural{
			"items": {
				Generic: apiextschema.Generic{Type: "array"},
				ValueValidation: &apiextschema.ValueValidation{
					MaxItems: &fifteen,
				},
				Items: &apiextschema.Structural{
					Generic: apiextschema.Generic{Type: "string"},
					// Intentionally missing maxLength
				},
			},
		},
	}

	ct := &v1alpha1.ComponentType{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-missing-maxlength",
		},
		Spec: v1alpha1.ComponentTypeSpec{
			WorkloadType: "deployment",
			Resources: []v1alpha1.ResourceTemplate{
				{
					ID: "deployment",
					Template: &runtime.RawExtension{
						Raw: []byte(`{"name": "${parameters.items.map(x, parameters.items.map(y, parameters.items.map(z, x + y + z))).size() > 0 ? 'app' : 'empty'}"}`),
					},
				},
			},
		},
	}

	s := cost.SchemaPair{Parameters: paramSchema}
	_, err := checker.CheckCreate(context.Background(), "ComponentType", ct.Name, s, estCT(ct, s))
	assert.Error(t, err)
	errMsg := err.Error()

	// 1. Should identify missing maxLength on parameters.items[]
	assert.Contains(t, errMsg, `Field "parameters.items[]": missing maxLength`)
	assert.Contains(t, errMsg, `spec.parameters.openAPIV3Schema.properties.items.items`)
	assert.Contains(t, errMsg, `maxLength: 100`)

	// 2. Should NOT complain about maxItems on parameters.items because maxItems: 3 was declared
	assert.NotContains(t, errMsg, `Field "parameters.items": missing maxItems`)
}

func TestWebhookCostChecker_TimeoutBehavior(t *testing.T) {
	slowEstimate := func(...cost.Option) (cost.TemplateEstimate, error) {
		time.Sleep(50 * time.Millisecond)
		return cost.TemplateEstimate{}, nil
	}

	// 1. Enforce mode with short timeout -> fails closed with error
	checkerEnforce := cost.NewWebhookCostChecker(cost.WithMode(cost.ModeEnforce), cost.WithTimeout(time.Millisecond))
	warningsEnforce, errEnforce := checkerEnforce.CheckCreate(context.Background(), "ComponentType", "test-timeout-ct", cost.SchemaPair{}, slowEstimate)
	assert.Error(t, errEnforce)
	assert.Contains(t, errEnforce.Error(), "evaluation deadline of 1ms exceeded")
	assert.Empty(t, warningsEnforce)

	// 2. Warn mode with short timeout -> admits with warning
	checkerWarn := cost.NewWebhookCostChecker(cost.WithMode(cost.ModeWarn), cost.WithTimeout(time.Millisecond))
	warningsWarn, errWarn := checkerWarn.CheckCreate(context.Background(), "ComponentType", "test-timeout-ct", cost.SchemaPair{}, slowEstimate)
	assert.NoError(t, errWarn)
	assert.Contains(t, warningsWarn[0], "evaluation deadline of 1ms exceeded")
}

func TestValidateTraitCreate_CostEnforcement(t *testing.T) {
	// Construct an over-budget Trait with N=100 cubic patch expression (>2M operations)
	var loopList []int
	for i := 0; i < 100; i++ {
		loopList = append(loopList, i)
	}
	loopBytes, err := json.Marshal(loopList)
	assert.NoError(t, err)

	trait := &v1alpha1.Trait{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-cubic-trait",
		},
		Spec: v1alpha1.TraitSpec{
			Patches: []v1alpha1.TraitPatch{
				{
					Target: v1alpha1.PatchTarget{
						Group:   "apps",
						Version: "v1",
						Kind:    "Deployment",
					},
					Operations: []v1alpha1.JSONPatchOperation{
						{
							Op:   "add",
							Path: "/metadata/annotations/cost",
							Value: &runtime.RawExtension{
								Raw: func() []byte {
									s := fmt.Sprintf("${%s.all(i, %s.all(j, %s.all(k, true)))}", string(loopBytes), string(loopBytes), string(loopBytes))
									b, _ := json.Marshal(s)
									return b
								}(),
							},
						},
					},
				},
			},
		},
	}

	rawEst, rawErr := component.EstimateTrait(trait.Spec, nil, nil)
	t.Logf("rawEst: TotalCost=%d, Verdict=%s, rawErr=%v, resCount=%d", rawEst.TotalCost, rawEst.Verdict, rawErr, len(rawEst.Resources))
	if len(rawEst.Resources) > 0 {
		t.Logf("res[0]: TotalCost=%d, ExprCount=%d", rawEst.Resources[0].TotalCost, len(rawEst.Resources[0].Expressions))
		for _, e := range rawEst.Resources[0].Expressions {
			t.Logf("  expr: %s cost=%d verdict=%s", e.Expression, e.Cost, e.Verdict)
		}
	}

	estTrait := func(opts ...cost.Option) (cost.TemplateEstimate, error) {
		return component.EstimateTrait(trait.Spec, nil, nil, opts...)
	}

	// 1. Enforce mode rejects over-budget Trait
	checkerEnforce := cost.NewWebhookCostChecker(cost.WithMode(cost.ModeEnforce))
	warningsEnforce, errEnforce := checkerEnforce.CheckCreate(context.Background(), "Trait", trait.Name, cost.SchemaPair{}, estTrait)
	t.Logf("errEnforce: %v, warnings: %v", errEnforce, warningsEnforce)
	if assert.Error(t, errEnforce) {
		assert.Contains(t, errEnforce.Error(), `Trait "test-cubic-trait" CEL cost verdict: OVER BUDGET`)
	}
	assert.Empty(t, warningsEnforce)

	// 2. Warn mode admits with warning
	checkerWarn := cost.NewWebhookCostChecker(cost.WithMode(cost.ModeWarn))
	warningsWarn, errWarn := checkerWarn.CheckCreate(context.Background(), "Trait", trait.Name, cost.SchemaPair{}, estTrait)
	assert.NoError(t, errWarn)
	assert.NotEmpty(t, warningsWarn)
	assert.Contains(t, warningsWarn[0], `Trait "test-cubic-trait" CEL cost verdict: OVER BUDGET`)
}

// TestPlatformBounds_CRDMarkersMatchLimits fails CI if any CRD-mirrored constant in
// internal/limits/limits.go drifts from the embedded Workload CRD schema.
func TestPlatformBounds_CRDMarkersMatchLimits(t *testing.T) {
	b := decltype.ActiveWorkloadCRDBounds()
	assert.Equal(t, limits.MaxContainerImageLength, b.ImageLength, "workload.container.image drift")
	assert.Equal(t, limits.MaxContainerCommands, b.Commands, "workload.container.command drift")
	assert.Equal(t, limits.MaxContainerArgs, b.Args, "workload.container.args drift")
	assert.Equal(t, limits.MaxWorkloadEnvVars, b.EnvVars, "workload.container.env drift")
	assert.Equal(t, limits.MaxWorkloadFileVars, b.FileVars, "workload.container.files drift")
	assert.Equal(t, limits.MaxWorkloadEndpoints, b.Endpoints, "workload.endpoints drift")
	assert.Equal(t, limits.MaxEndpointVisibilities, b.Visibilities, "workload.endpoints.visibility drift")
	assert.Equal(t, limits.MaxWorkloadDependencies, b.EndpointDependencies, "workload.dependencies.endpoints drift")
	assert.Equal(t, limits.MaxWorkloadDependencies, b.ResourceDependencies, "workload.dependencies.resources drift")
}

// TestPlatformBounds_AllReflectedCollectionsBounded walks every non-schema reflected DeclType
// across Component, Endpoint, Resource, and Workflow contexts and fails CI if a new slice or map
// lacks a bound without being explicitly allowlisted as intentionally unbounded.
func TestPlatformBounds_AllReflectedCollectionsBounded(t *testing.T) {
	compVal, err := component.NewCELValidator(component.ComponentTypeResource, component.SchemaOptions{})
	require.NoError(t, err)

	_, _, endpointRoots, err := endpoint.BuildEndpointCELEnv(endpoint.SchemaOptions{})
	require.NoError(t, err)

	_, _, resourceRoots, err := resource.BuildResourceCELEnvWithRoots(resource.SchemaOptions{})
	require.NoError(t, err)

	workflowFields := decltype.ExtractFields(
		reflect.TypeFor[workflowpipeline.WorkflowCELContext](),
		map[string]bool{"parameters": true},
	)
	workflowRoots := make(map[string]*apiservercel.DeclType, len(workflowFields))
	for _, f := range workflowFields {
		workflowRoots[f.Name] = f.DeclType
	}

	// Explicit allowlist of platform collections that are intentionally unbounded
	// (O(1) key lookup allowed; iteration rejected at admission).
	intentionallyUnbounded := map[string]bool{
		"metadata.labels":      true,
		"metadata.annotations": true,
	}

	contexts := map[string]map[string]*apiservercel.DeclType{
		"Component": compVal.GetRootTypes(),
		"Endpoint":  endpointRoots,
		"Resource":  resourceRoots,
		"Workflow":  workflowRoots,
	}

	var checkNode func(t *testing.T, ctxName, path string, dt *apiservercel.DeclType, visited map[*apiservercel.DeclType]bool)
	checkNode = func(t *testing.T, ctxName, path string, dt *apiservercel.DeclType, visited map[*apiservercel.DeclType]bool) {
		if dt == nil || visited[dt] {
			return
		}
		visited[dt] = true
		defer delete(visited, dt)

		if dt.IsList() || dt.IsMap() {
			if dt.MaxElements <= 0 {
				assert.Truef(t, intentionallyUnbounded[path],
					"unbounded platform collection %q in %s CEL context: add a bound in internal/limits/limits.go + internal/validation/decltype/reflect.go, or explicitly allowlist it",
					path, ctxName)
			} else {
				assert.Falsef(t, intentionallyUnbounded[path],
					"collection %q in %s CEL context is allowlisted as unbounded but has MaxElements=%d",
					path, ctxName, dt.MaxElements)
			}
			if dt.ElemType != nil {
				checkNode(t, ctxName, path+".@values", dt.ElemType, visited)
			}
			return
		}

		for fieldName, f := range dt.Fields {
			if f == nil || f.Type == nil {
				continue
			}
			checkNode(t, ctxName, path+"."+fieldName, f.Type, visited)
		}
	}

	for ctxName, roots := range contexts {
		t.Run(ctxName, func(t *testing.T) {
			for rootName, rootType := range roots {
				if rootName == "parameters" || rootName == "environmentConfigs" {
					continue
				}
				checkNode(t, ctxName, rootName, rootType, make(map[*apiservercel.DeclType]bool))
			}
		})
	}
}
