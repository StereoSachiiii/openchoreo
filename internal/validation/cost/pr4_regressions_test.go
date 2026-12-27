// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package cost_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiextschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	k8syaml "sigs.k8s.io/yaml"

	"github.com/openriti-platform/openriti/api/v1alpha1"
	"github.com/openriti-platform/openriti/internal/limits"
	"github.com/openriti-platform/openriti/internal/validation/component"
	"github.com/openriti-platform/openriti/internal/validation/cost"
	endpointvalidation "github.com/openriti-platform/openriti/internal/validation/endpoint"
	resourcevalidation "github.com/openriti-platform/openriti/internal/validation/resource"
	"github.com/openriti-platform/openriti/internal/validation/schemautil"
	workflowvalidation "github.com/openriti-platform/openriti/internal/validation/workflow"
)

func mustExtractSchema(t *testing.T, rawJSON string) (*v1alpha1.SchemaSection, *apiextschema.Structural) {
	t.Helper()
	sec := &v1alpha1.SchemaSection{OpenAPIV3Schema: &runtime.RawExtension{Raw: []byte(rawJSON)}}
	st, _, _, errs := schemautil.ExtractAndValidateSchemas(sec, nil, field.NewPath("spec"), limits.SchemaDefaults{})
	require.Empty(t, errs)
	return sec, st
}

// TestPR4Regressions_TraitCreatesMultipliersAndKindMatching verifies that EstimateTrait scales
// Patches (ops + where), Removes (where), and PostRenderValidations by matching spec.Creates
// expansions, and that extractStaticKind uses exact case-sensitive "kind" matching.
func TestPR4Regressions_TraitCreatesMultipliersAndKindMatching(t *testing.T) {
	sec, paramSchema := mustExtractSchema(t, `{
		"type": "object",
		"properties": {
			"creates": {"type": "array", "maxItems": 100, "items": {"type": "string", "maxLength": 16}},
			"loops": {"type": "array", "maxItems": 100, "items": {"type": "string", "maxLength": 16}},
			"nums": {"type": "array", "maxItems": 65, "items": {"type": "string", "maxLength": 8}}
		}
	}`)
	mediumExpr := `${size(parameters.nums.map(a, parameters.nums.map(b, a + b))) >= 0 && resource.kind == 'ConfigMap'}`
	creates := []v1alpha1.TraitCreate{{
		ForEach:  "${parameters.creates}",
		Var:      "c",
		Template: &runtime.RawExtension{Raw: []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"cm-${c}"}}`)},
	}}

	t.Run("Trait Patches RecordPatchOps scales by Creates expansions", func(t *testing.T) {
		est, err := component.EstimateTrait(v1alpha1.TraitSpec{
			Parameters: sec,
			Creates:    creates,
			Patches: []v1alpha1.TraitPatch{{
				ForEach: "${parameters.loops}",
				Var:     "l",
				Target:  v1alpha1.PatchTarget{Version: "v1", Kind: "ConfigMap"},
				Operations: []v1alpha1.JSONPatchOperation{
					{Op: "add", Path: "/metadata/labels/a-${l}", Value: &runtime.RawExtension{Raw: []byte(`"v"`)}},
					{Op: "add", Path: "/metadata/labels/b-${l}", Value: &runtime.RawExtension{Raw: []byte(`"v"`)}},
				},
			}},
		}, paramSchema, nil)
		require.NoError(t, err)
		assert.Equal(t, uint64(20_000), est.TotalPatchOps, "100 creates x 100 loops x 2 ops = 20,000")
		assert.Equal(t, cost.VerdictOverBudget, est.Verdict)
	})

	t.Run("Trait Patches where, Removes where, and PostRenderValidations scale by Creates expansions", func(t *testing.T) {
		estPRV, err := component.EstimateTrait(v1alpha1.TraitSpec{
			Parameters: sec,
			Creates:    creates,
			PostRenderValidations: []v1alpha1.PostRenderValidation{{
				Target:  v1alpha1.PostRenderTarget{PatchTarget: v1alpha1.PatchTarget{Version: "v1", Kind: "ConfigMap"}},
				Rule:    mediumExpr,
				Message: "fail",
			}},
		}, paramSchema, nil)
		require.NoError(t, err)
		assert.Equal(t, cost.VerdictOverBudget, estPRV.Verdict)

		estPatchWhere, err := component.EstimateTrait(v1alpha1.TraitSpec{
			Parameters: sec,
			Creates:    creates,
			Patches: []v1alpha1.TraitPatch{{
				Target:     v1alpha1.PatchTarget{Version: "v1", Kind: "ConfigMap", Where: mediumExpr},
				Operations: []v1alpha1.JSONPatchOperation{{Op: "add", Path: "/data/a", Value: &runtime.RawExtension{Raw: []byte(`"v"`)}}},
			}},
		}, paramSchema, nil)
		require.NoError(t, err)
		assert.Equal(t, cost.VerdictOverBudget, estPatchWhere.Verdict)

		estRemWhere, err := component.EstimateTrait(v1alpha1.TraitSpec{
			Parameters: sec,
			Creates:    creates,
			Removes: []v1alpha1.TraitRemove{{
				Target: v1alpha1.PatchTarget{Version: "v1", Kind: "ConfigMap", Where: mediumExpr},
			}},
		}, paramSchema, nil)
		require.NoError(t, err)
		assert.Equal(t, cost.VerdictOverBudget, estRemWhere.Verdict)
	})

	t.Run("extractStaticKind ignores case-insensitive Kind key shadowing", func(t *testing.T) {
		est, err := component.EstimateComponentType(v1alpha1.ComponentTypeSpec{
			WorkloadType: "proxy",
			Parameters:   sec,
			Resources: []v1alpha1.ResourceTemplate{{
				ID:      "cms",
				ForEach: "${parameters.creates}",
				Var:     "c",
				Template: &runtime.RawExtension{
					Raw: []byte(`{"apiVersion":"v1","kind":"ConfigMap","Kind":"Dummy","metadata":{"name":"cm-${c}"}}`),
				},
			}},
			PostRenderValidations: []v1alpha1.PostRenderValidation{{
				Target:  v1alpha1.PostRenderTarget{PatchTarget: v1alpha1.PatchTarget{Version: "v1", Kind: "ConfigMap"}},
				Rule:    mediumExpr,
				Message: "fail",
			}},
		}, paramSchema, nil)
		require.NoError(t, err)
		assert.Equal(t, cost.VerdictOverBudget, est.Verdict)
		assert.Equal(t, uint64(100), est.Resources[1].BodyMultiplier)
	})
}

// TestPR4Regressions_ForEachAndDynamicPlatformBounds verifies all forEach bypasses (orValue,
// flatten(depth), transformList IterVar2, non-schema platform/computed strings) and
// applied.*/externalRefs.* CR subtree bounds end-to-end.
func TestPR4Regressions_ForEachAndDynamicPlatformBounds(t *testing.T) {
	_, paramSchema := mustExtractSchema(t, `{
		"type": "object",
		"properties": {
			"small": {"type": "array", "maxItems": 2, "items": {"type": "string", "maxLength": 4}},
			"huge": {"type": "array", "maxItems": 2, "items": {"type": "string"}},
			"hugeMap": {"type": "object", "maxProperties": 2, "additionalProperties": {"type": "string"}},
			"matrix": {"type": "array", "maxItems": 2, "items": {"type": "array", "items": {"type": "string", "maxLength": 4}}},
			"cube": {"type": "array", "maxItems": 2, "items": {"type": "array", "maxItems": 2, "items": {"type": "array", "maxItems": 2, "items": {"type": "string"}}}}
		}
	}`)

	for _, tc := range []struct {
		name    string
		forEach string
		body    string
	}{
		{"orValue huge fallback", "${parameters.?small.orValue(parameters.huge)}", `${string(s.contains(s))}`},
		{"flatten(0) unbounded inner row", "${parameters.matrix.flatten(0)}", `${string(size(s.map(a, s.map(b, 1))))}`},
		{"flatten(2) unbounded leaf string", "${parameters.cube.flatten(2)}", `${string(s.contains(s))}`},
		{"transformList IterVar2 shadow", "${parameters.small.map(v, parameters.hugeMap.transformList(k, v, v))[0]}", `${string(s.contains(s))}`},
		{"computed 100KB string literal", "${[lists.range(5000).map(i, 'aaaaaaaaaaaaaaaaaaaa').join()]}", `${string(s.contains(s + 'x'))}`},
		{"platform file value in list literal", "${[configurations.configs.files[0].value]}", `${string(lists.range(20).exists(i, s.contains('needle')))}`},
		{"platform annotation in list literal", "${[metadata.annotations['big']]}", `${string(s.contains(s + 'x'))}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			est, err := component.EstimateComponentType(v1alpha1.ComponentTypeSpec{
				WorkloadType: "proxy",
				Resources: []v1alpha1.ResourceTemplate{{
					ID:       "cm",
					ForEach:  tc.forEach,
					Var:      "s",
					Template: &runtime.RawExtension{Raw: []byte(fmt.Sprintf(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"cm"},"data":{"ok":%q}}`, tc.body))},
				}},
			}, paramSchema, nil)
			require.NoError(t, err)
			assert.Equal(t, cost.VerdictOverBudget, est.Verdict, "expected OVER BUDGET for %s (cost=%d)", tc.name, est.TotalCost)
		})
	}

	t.Run("EndpointType forEach over platform basePath fails closed", func(t *testing.T) {
		est, err := endpointvalidation.Estimate(v1alpha1.EndpointTypeSpec{
			Resources: []v1alpha1.ResourceTemplate{{
				ID:      "route",
				ForEach: `${[backends[0].basePath]}`,
				Var:     "bp",
				Template: &runtime.RawExtension{
					Raw: []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"cm"},"data":{"hit":"${string(lists.range(20).exists(i, bp.contains('needle')))}"}}`),
				},
			}},
		}, nil, nil)
		require.NoError(t, err)
		assert.Equal(t, cost.VerdictOverBudget, est.Verdict)
	})

	t.Run("Workflow externalRefs and ResourceType applied CR subtrees reject quadratic and 250KB split bombs", func(t *testing.T) {
		wfQuad, err := workflowvalidation.Estimate(v1alpha1.WorkflowSpec{
			ExternalRefs: []v1alpha1.ExternalRef{{ID: "creds", APIVersion: "openriti.dev/v1alpha1", Kind: "SecretReference", Name: "sec"}},
			RunTemplate: &runtime.RawExtension{
				Raw: []byte(`{"apiVersion":"argoproj.io/v1alpha1","kind":"Workflow","metadata":{"name":"w"},"spec":{"q":"${string(externalRefs['creds'].spec.data.map(a, externalRefs['creds'].spec.data.map(b, a.k + b.k)).size())}"}}`),
			},
		}, nil)
		require.NoError(t, err)
		assert.Equal(t, cost.VerdictOverBudget, wfQuad.Verdict)

		wfSplit, err := workflowvalidation.Estimate(v1alpha1.WorkflowSpec{
			ExternalRefs: []v1alpha1.ExternalRef{{ID: "creds", APIVersion: "openriti.dev/v1alpha1", Kind: "SecretReference", Name: "sec"}},
			RunTemplate: &runtime.RawExtension{
				Raw: []byte(`{"apiVersion":"argoproj.io/v1alpha1","kind":"Workflow","metadata":{"name":"w"},"spec":{"s":"${string(externalRefs['creds'].spec.data[0].remoteRef.key.split('').map(c, [c == 'a', c == 'b', c == 'c']).size())}"}}`),
			},
		}, nil)
		require.NoError(t, err)
		assert.Equal(t, cost.VerdictOverBudget, wfSplit.Verdict)

		rtEst, err := resourcevalidation.Estimate(v1alpha1.ResourceTypeSpec{
			Resources: []v1alpha1.ResourceTypeManifest{{
				ID:        "db",
				ReadyWhen: `${applied.db.status.blob.split('').map(c, [c == 'a', c == 'b', c == 'c']).size() > 0}`,
				Template:  &runtime.RawExtension{Raw: []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"cm"}}`)},
			}},
			Outputs: []v1alpha1.ResourceTypeOutput{{
				Name:  "summary",
				Value: `${string(applied.db.status.items.map(a, applied.db.status.items.map(b, a + b)).size())}`,
			}},
		}, nil, nil)
		require.NoError(t, err)
		assert.Equal(t, cost.VerdictOverBudget, rtEst.Verdict)
	})
}

// TestPR4Regressions_ScopeCollisionsEndpointURLsWorkflowTypesAndIstioSplit covers synthetic scope ID
// collision ratchet checks, EndpointType URL includeWhen, Workflow non-string externalRef/map key
// validation, and bounded split()[i] pricing on shipped Istio VirtualService sample.
func TestPR4Regressions_ScopeCollisionsEndpointURLsWorkflowTypesAndIstioSplit(t *testing.T) {
	sec, paramSchema := mustExtractSchema(t, `{
		"type": "object",
		"properties": {
			"dynList": {},
			"dynOther": {},
			"items": {"type": "array", "maxItems": 200, "items": {"type": "string", "maxLength": 8}},
			"count": {"type": "integer"}
		}
	}`)

	t.Run("EndpointType resource ID colliding with validations or spec.urls cannot bypass CheckUpdate ratchet", func(t *testing.T) {
		heavyRule := `${parameters.items.map(a, parameters.items.map(b, a + b)).size() > 0}`
		heavyHost := `${string(parameters.items.map(a, parameters.items.map(b, a + b)).size())}.example.com`
		checker := cost.NewWebhookCostChecker(cost.WithMode(cost.ModeEnforce))

		for _, tc := range []struct {
			id      string
			smuggle string
		}{
			{"validations", "validations"},
			{"spec.urls", "urls"},
		} {
			oldSpec := v1alpha1.EndpointTypeSpec{
				Parameters:  sec,
				Validations: []v1alpha1.ValidationRule{{Rule: `${size(metadata.name) > 0}`, Message: "ok"}},
				URLs:        &v1alpha1.EndpointTypeURLs{External: &v1alpha1.EndpointURLTemplate{Scheme: "https", Host: `${metadata.name}.example.com`}},
				Resources: []v1alpha1.ResourceTemplate{
					{ID: tc.id, ForEach: `${parameters.dynList}`, Var: "x", Template: &runtime.RawExtension{Raw: []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"cm"}}`)}},
					{ID: "other", Template: &runtime.RawExtension{Raw: []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"cm"},"data":{"x":"${string(parameters.dynOther.map(x, x).size())}"}}`)}},
				},
			}
			newSpec := oldSpec
			newSpec.Resources = []v1alpha1.ResourceTemplate{
				oldSpec.Resources[0],
				{ID: "other", Template: &runtime.RawExtension{Raw: []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"cm"},"data":{"x":"fixed"}}`)}},
			}
			if tc.smuggle == "validations" {
				newSpec.Validations = append(append([]v1alpha1.ValidationRule{}, oldSpec.Validations...),
					v1alpha1.ValidationRule{Rule: heavyRule, Message: "s1"},
					v1alpha1.ValidationRule{Rule: heavyRule, Message: "s2"},
					v1alpha1.ValidationRule{Rule: heavyRule, Message: "s3"},
				)
			} else {
				newSpec.URLs = &v1alpha1.EndpointTypeURLs{
					Project:   &v1alpha1.EndpointURLTemplate{Scheme: "https", Host: heavyHost},
					Namespace: &v1alpha1.EndpointURLTemplate{Scheme: "https", Host: heavyHost},
					Internal:  &v1alpha1.EndpointURLTemplate{Scheme: "https", Host: heavyHost},
					External:  oldSpec.URLs.External,
				}
			}
			_, err := checker.CheckUpdate(
				context.Background(), "EndpointType", "collide-"+tc.id,
				func(opts ...cost.Option) (cost.TemplateEstimate, error) {
					return endpointvalidation.Estimate(oldSpec, paramSchema, nil, opts...)
				},
				func(opts ...cost.Option) (cost.TemplateEstimate, error) {
					return endpointvalidation.Estimate(newSpec, paramSchema, nil, opts...)
				},
			)
			require.Error(t, err, "scope ID collision %q must not bypass CheckUpdate ratchet", tc.id)
		}
	})

	t.Run("EndpointType URLs includeWhen prices unwrapped bombs and rejects multi-expr consistently", func(t *testing.T) {
		unboundedSec, unboundedSchema := mustExtractSchema(t, `{"type":"object","properties":{"items":{"type":"array","items":{"type":"string"}}}}`)
		estUnwrapped, err := endpointvalidation.Estimate(v1alpha1.EndpointTypeSpec{
			Parameters: unboundedSec,
			URLs: &v1alpha1.EndpointTypeURLs{External: &v1alpha1.EndpointURLTemplate{
				IncludeWhen: `parameters.items.map(a, parameters.items.map(b, a + b)).size() > 0`,
				Scheme:      "https",
				Host:        "example.com",
			}},
		}, unboundedSchema, nil)
		require.NoError(t, err)
		assert.Equal(t, cost.VerdictOverBudget, estUnwrapped.Verdict)

		estMulti, err := endpointvalidation.Estimate(v1alpha1.EndpointTypeSpec{
			Parameters: unboundedSec,
			URLs: &v1alpha1.EndpointTypeURLs{External: &v1alpha1.EndpointURLTemplate{
				IncludeWhen: `${'external' in visibility} && ${size(metadata.name) > 0}`,
				Scheme:      "https",
				Host:        "example.com",
			}},
		}, unboundedSchema, nil)
		require.NoError(t, err)
		assert.Equal(t, cost.VerdictOverBudget, estMulti.Verdict)
	})

	t.Run("ValidateWorkflowCEL rejects non-string externalRef.name and dynamic map keys", func(t *testing.T) {
		errsExt := workflowvalidation.ValidateWorkflowCEL(
			&runtime.RawExtension{Raw: []byte(`{"apiVersion":"argoproj.io/v1alpha1","kind":"Workflow","metadata":{"name":"w"}}`)},
			nil,
			[]v1alpha1.ExternalRef{{ID: "c", APIVersion: "openriti.dev/v1alpha1", Kind: "SecretReference", Name: "${parameters.count}"}},
			paramSchema,
			field.NewPath("spec"),
		)
		require.NotEmpty(t, errsExt)
		assert.Contains(t, errsExt.ToAggregate().Error(), "must evaluate to string")

		errsKey := workflowvalidation.ValidateWorkflowCEL(
			&runtime.RawExtension{Raw: []byte(`{"apiVersion":"argoproj.io/v1alpha1","kind":"Workflow","metadata":{"name":"w","labels":{"${parameters.count}":"v"}}}`)},
			nil, nil, paramSchema, field.NewPath("spec"),
		)
		require.NotEmpty(t, errsKey)
		assert.Contains(t, errsKey.ToAggregate().Error(), "must evaluate to string")
	})

	t.Run("shipped istio-virtualservice hosts[0] split()[i] stays bounded (no 5.5 quintillion blowup)", func(t *testing.T) {
		rawYAML, err := os.ReadFile(filepath.Join("..", "..", "..", "samples", "progressive-delivery", "endpoint-types", "istio-virtualservice.yaml"))
		require.NoError(t, err)
		jsonBytes, err := k8syaml.YAMLToJSON(rawYAML)
		require.NoError(t, err)
		var cet v1alpha1.ClusterEndpointType
		require.NoError(t, json.Unmarshal(jsonBytes, &cet))
		pS, eS, _, valErrs := endpointvalidation.ValidateClusterEndpointTypeSpecWithSchemas(&cet.Spec, field.NewPath("spec"), limits.SchemaDefaults{})
		require.Empty(t, valErrs)
		est, err := endpointvalidation.Estimate(v1alpha1.EndpointTypeSpec(cet.Spec), pS, eS)
		require.NoError(t, err)
		for _, v := range est.Violations {
			assert.NotContains(t, v.FieldPath, "hosts[0]", "svc.split('/')[1] must stay within budget (got %+v)", v)
		}
	})
}
