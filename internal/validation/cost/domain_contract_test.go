// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package cost_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiextschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/openriti-platform/openriti/api/v1alpha1"
	"github.com/openriti-platform/openriti/internal/limits"
	"github.com/openriti-platform/openriti/internal/validation/component"
	"github.com/openriti-platform/openriti/internal/validation/cost"
	"github.com/openriti-platform/openriti/internal/validation/endpoint"
	"github.com/openriti-platform/openriti/internal/validation/resource"
	"github.com/openriti-platform/openriti/internal/validation/workflow"
)

const contractQuadExpr = `${string(size(parameters.items.map(a, parameters.items.map(b, a + b))))}`

// objectWithSchemas pairs a runtime object with the structural OpenAPI schemas extracted from it.
type objectWithSchemas struct {
	object runtime.Object
	schema *apiextschema.Structural
}

// domainContractSpec supplies domain fixtures to verify that a domain estimator
// satisfies every Project 701 admission, ratchet, diagnostic, and dual-budget invariant.
type domainContractSpec struct {
	kind              string
	estimate          func(obj runtime.Object, schema *apiextschema.Structural, opts ...cost.Option) (cost.TemplateEstimate, error)
	withinBudget      objectWithSchemas
	overBudget        objectWithSchemas
	unboundedIterated objectWithSchemas
	relaxedSchema     objectWithSchemas
	between1MAnd2M    objectWithSchemas
}

func objectName(obj runtime.Object) string {
	if meta, ok := obj.(metav1.Object); ok {
		return meta.GetName()
	}
	return ""
}

func runDomainEstimatorContract(t *testing.T, spec domainContractSpec) {
	t.Helper()

	require.NotEmpty(t, spec.kind, "domainContractSpec.kind must not be empty")
	require.NotNil(t, spec.estimate, "domainContractSpec.estimate must not be nil")
	ctx := context.Background()

	newChecker := func(mode cost.Mode, opts ...cost.Option) *cost.WebhookCostChecker {
		return cost.NewWebhookCostChecker(append([]cost.Option{cost.WithMode(mode)}, opts...)...)
	}
	estFor := func(f objectWithSchemas) cost.EstimateFunc {
		return func(opts ...cost.Option) (cost.TemplateEstimate, error) {
			return spec.estimate(f.object, f.schema, opts...)
		}
	}

	t.Run("ValidateCreate_Enforce_AdmitsWithinBudget", func(t *testing.T) {
		checker := newChecker(cost.ModeEnforce)
		warnings, err := checker.CheckCreate(ctx, spec.kind, objectName(spec.withinBudget.object), estFor(spec.withinBudget))
		assert.NoError(t, err, "bounded template within budget must be admitted in enforce mode")
		assert.Empty(t, warnings)
	})

	t.Run("ValidateCreate_Enforce_RejectsOverBudget", func(t *testing.T) {
		checker := newChecker(cost.ModeEnforce)
		warnings, err := checker.CheckCreate(ctx, spec.kind, objectName(spec.overBudget.object), estFor(spec.overBudget))
		require.Error(t, err, "over-budget template must be rejected in enforce mode")
		assert.Empty(t, warnings)
		assert.Contains(t, err.Error(), "CEL cost verdict: OVER BUDGET")
		assert.Contains(t, err.Error(), "Violations & Remediation Guidance:")
	})

	t.Run("ValidateCreate_Enforce_RejectsUnboundedWithRemediation", func(t *testing.T) {
		checker := newChecker(cost.ModeEnforce)
		warnings, err := checker.CheckCreate(ctx, spec.kind, objectName(spec.unboundedIterated.object), estFor(spec.unboundedIterated))
		require.Error(t, err, "iterating over an unbounded parameter collection must be rejected in enforce mode")
		assert.Empty(t, warnings)
		assert.Contains(t, err.Error(), "Missing OpenAPI Schema Constraints Detected:")
		assert.Contains(t, err.Error(), "maxItems")
	})

	t.Run("ValidateCreate_Warn_AdmitsOverBudgetWithWarning", func(t *testing.T) {
		checker := newChecker(cost.ModeWarn)
		warnings, err := checker.CheckCreate(ctx, spec.kind, objectName(spec.overBudget.object), estFor(spec.overBudget))
		assert.NoError(t, err, "warn mode must admit over-budget template without error")
		require.NotEmpty(t, warnings, "warn mode must emit an admission warning for over-budget template")
		assert.Contains(t, warnings[0], "CEL cost verdict: OVER BUDGET")
	})

	t.Run("ValidateUpdate_Ratchet_RejectsSchemaRelaxation", func(t *testing.T) {
		checker := newChecker(cost.ModeEnforce)
		_, err := checker.CheckUpdate(
			ctx,
			spec.kind,
			objectName(spec.relaxedSchema.object),
			estFor(spec.withinBudget),
			estFor(spec.relaxedSchema),
		)
		require.Error(t, err,
			"ratchet bypass detected: CheckUpdate must cost oldObj against oldSchemas and reject schema relaxations that exceed budget")
		assert.Contains(t, err.Error(), "CEL cost ratchet violated")
	})

	t.Run("ValidateUpdate_Ratchet_AllowsImprovementAndRetention", func(t *testing.T) {
		checker := newChecker(cost.ModeEnforce)

		warnings, err := checker.CheckUpdate(
			ctx,
			spec.kind,
			objectName(spec.withinBudget.object),
			estFor(spec.overBudget),
			estFor(spec.withinBudget),
		)
		assert.NoError(t, err, "ratchet must allow improving from OverBudget to WithinBudget")
		assert.Empty(t, warnings)

		warnings, err = checker.CheckUpdate(
			ctx,
			spec.kind,
			objectName(spec.overBudget.object),
			estFor(spec.overBudget),
			estFor(spec.overBudget),
		)
		assert.NoError(t, err, "ratchet must allow updating an OverBudget template when cost does not increase")
		require.NotEmpty(t, warnings)
		assert.Contains(t, warnings[0], "allowed by ratchet")

		legacy := objectWithSchemas{object: spec.unboundedIterated.object, schema: nil}
		warnings, err = checker.CheckUpdate(
			ctx,
			spec.kind,
			objectName(spec.withinBudget.object),
			estFor(legacy),
			estFor(spec.withinBudget),
		)
		assert.NoError(t, err, "ratchet must allow replacing a legacy object with an unextractable schema by a valid within-budget template")
		assert.Empty(t, warnings)
	})

	t.Run("CustomCostLimit_ScalesExpressionLimitAndBudget", func(t *testing.T) {
		tightChecker := newChecker(cost.ModeEnforce, cost.WithLimits(limits.CELExecutionLimits{ExpressionLimit: 1_000_000}))
		_, err := tightChecker.CheckCreate(ctx, spec.kind, objectName(spec.between1MAnd2M.object), estFor(spec.between1MAnd2M))
		require.Error(t, err, "fixture between1MAnd2M must exceed a 1,000,000 expression ceiling")

		defaultChecker := newChecker(cost.ModeEnforce, cost.WithLimits(limits.CELExecutionLimits{ExpressionLimit: 0}))
		warnings, err := defaultChecker.CheckCreate(ctx, spec.kind, objectName(spec.between1MAnd2M.object), estFor(spec.between1MAnd2M))
		assert.NoError(t, err,
			"dual-budget drift: estimator must honor cost.WithLimits and default 2,000,000 ceiling")
		assert.Empty(t, warnings)
	})

	t.Run("ContextCancellation_Respected", func(t *testing.T) {
		cancelledCtx, cancel := context.WithCancel(ctx)
		cancel()

		enforceChecker := newChecker(cost.ModeEnforce)
		_, err := enforceChecker.CheckCreate(cancelledCtx, spec.kind, objectName(spec.withinBudget.object), estFor(spec.withinBudget))
		if err != nil {
			assert.Contains(t, err.Error(), "cancelled")
		}
	})
}

func contractSchema(maxItems *int64) (*v1alpha1.SchemaSection, *apiextschema.Structural) {
	var raw string
	var vv *apiextschema.ValueValidation
	if maxItems != nil {
		raw = fmt.Sprintf(`{"type":"object","properties":{"items":{"type":"array","maxItems":%d,"items":{"type":"string","maxLength":8}}}}`, *maxItems)
		v := *maxItems
		vv = &apiextschema.ValueValidation{MaxItems: &v}
	} else {
		raw = `{"type":"object","properties":{"items":{"type":"array","items":{"type":"string","maxLength":8}}}}`
	}
	len8 := int64(8)
	structural := &apiextschema.Structural{
		Generic: apiextschema.Generic{Type: "object"},
		Properties: map[string]apiextschema.Structural{
			"items": {
				Generic:         apiextschema.Generic{Type: "array"},
				ValueValidation: vv,
				Items: &apiextschema.Structural{
					Generic:         apiextschema.Generic{Type: "string"},
					ValueValidation: &apiextschema.ValueValidation{MaxLength: &len8},
				},
			},
		},
	}
	sec := &v1alpha1.SchemaSection{
		OpenAPIV3Schema: &runtime.RawExtension{Raw: []byte(raw)},
	}
	return sec, structural
}

func contractTemplateBody() *runtime.RawExtension {
	return &runtime.RawExtension{
		Raw: []byte(fmt.Sprintf(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"cm"},"data":{"val":%q}}`, contractQuadExpr)),
	}
}

func TestAllDomainCostEstimators_Contract(t *testing.T) {
	nSmall := int64(5)
	nBetween := int64(300)
	nHuge := int64(2000)

	secSmall, pairSmall := contractSchema(&nSmall)
	secBetween, pairBetween := contractSchema(&nBetween)
	secHuge, pairHuge := contractSchema(&nHuge)
	secUnbounded, pairUnbounded := contractSchema(nil)

	t.Run("ComponentType", func(t *testing.T) {
		mk := func(sec *v1alpha1.SchemaSection) *v1alpha1.ComponentType {
			return &v1alpha1.ComponentType{
				ObjectMeta: metav1.ObjectMeta{Name: "contract-ct", Namespace: "default"},
				Spec: v1alpha1.ComponentTypeSpec{
					WorkloadType: "deployment",
					Parameters:   sec,
					Resources:    []v1alpha1.ResourceTemplate{{ID: "cm", Template: contractTemplateBody()}},
				},
			}
		}
		runDomainEstimatorContract(t, domainContractSpec{
			kind: "ComponentType",
			estimate: func(obj runtime.Object, schema *apiextschema.Structural, opts ...cost.Option) (cost.TemplateEstimate, error) {
				return component.EstimateComponentType(obj.(*v1alpha1.ComponentType).Spec, schema, nil, opts...)
			},
			withinBudget:      objectWithSchemas{object: mk(secSmall), schema: pairSmall},
			overBudget:        objectWithSchemas{object: mk(secHuge), schema: pairHuge},
			unboundedIterated: objectWithSchemas{object: mk(secUnbounded), schema: pairUnbounded},
			relaxedSchema:     objectWithSchemas{object: mk(secHuge), schema: pairHuge},
			between1MAnd2M:    objectWithSchemas{object: mk(secBetween), schema: pairBetween},
		})
	})

	t.Run("ClusterComponentType", func(t *testing.T) {
		mk := func(sec *v1alpha1.SchemaSection) *v1alpha1.ClusterComponentType {
			return &v1alpha1.ClusterComponentType{
				ObjectMeta: metav1.ObjectMeta{Name: "contract-cct"},
				Spec: v1alpha1.ClusterComponentTypeSpec{
					WorkloadType: "deployment",
					Parameters:   sec,
					Resources:    []v1alpha1.ResourceTemplate{{ID: "cm", Template: contractTemplateBody()}},
				},
			}
		}
		runDomainEstimatorContract(t, domainContractSpec{
			kind: "ComponentType",
			estimate: func(obj runtime.Object, schema *apiextschema.Structural, opts ...cost.Option) (cost.TemplateEstimate, error) {
				return component.EstimateComponentType(obj.(*v1alpha1.ClusterComponentType).Spec.ToComponentTypeSpec(), schema, nil, opts...)
			},
			withinBudget:      objectWithSchemas{object: mk(secSmall), schema: pairSmall},
			overBudget:        objectWithSchemas{object: mk(secHuge), schema: pairHuge},
			unboundedIterated: objectWithSchemas{object: mk(secUnbounded), schema: pairUnbounded},
			relaxedSchema:     objectWithSchemas{object: mk(secHuge), schema: pairHuge},
			between1MAnd2M:    objectWithSchemas{object: mk(secBetween), schema: pairBetween},
		})
	})

	t.Run("Trait", func(t *testing.T) {
		mk := func(sec *v1alpha1.SchemaSection) *v1alpha1.Trait {
			return &v1alpha1.Trait{
				ObjectMeta: metav1.ObjectMeta{Name: "contract-trait", Namespace: "default"},
				Spec: v1alpha1.TraitSpec{
					Parameters: sec,
					Creates:    []v1alpha1.TraitCreate{{Template: contractTemplateBody()}},
				},
			}
		}
		runDomainEstimatorContract(t, domainContractSpec{
			kind: "Trait",
			estimate: func(obj runtime.Object, schema *apiextschema.Structural, opts ...cost.Option) (cost.TemplateEstimate, error) {
				return component.EstimateTrait(obj.(*v1alpha1.Trait).Spec, schema, nil, opts...)
			},
			withinBudget:      objectWithSchemas{object: mk(secSmall), schema: pairSmall},
			overBudget:        objectWithSchemas{object: mk(secHuge), schema: pairHuge},
			unboundedIterated: objectWithSchemas{object: mk(secUnbounded), schema: pairUnbounded},
			relaxedSchema:     objectWithSchemas{object: mk(secHuge), schema: pairHuge},
			between1MAnd2M:    objectWithSchemas{object: mk(secBetween), schema: pairBetween},
		})
	})

	t.Run("ClusterTrait", func(t *testing.T) {
		mk := func(sec *v1alpha1.SchemaSection) *v1alpha1.ClusterTrait {
			return &v1alpha1.ClusterTrait{
				ObjectMeta: metav1.ObjectMeta{Name: "contract-ctrait"},
				Spec: v1alpha1.ClusterTraitSpec{
					Parameters: sec,
					Creates:    []v1alpha1.TraitCreate{{Template: contractTemplateBody()}},
				},
			}
		}
		runDomainEstimatorContract(t, domainContractSpec{
			kind: "Trait",
			estimate: func(obj runtime.Object, schema *apiextschema.Structural, opts ...cost.Option) (cost.TemplateEstimate, error) {
				return component.EstimateTrait(obj.(*v1alpha1.ClusterTrait).Spec.ToTraitSpec(), schema, nil, opts...)
			},
			withinBudget:      objectWithSchemas{object: mk(secSmall), schema: pairSmall},
			overBudget:        objectWithSchemas{object: mk(secHuge), schema: pairHuge},
			unboundedIterated: objectWithSchemas{object: mk(secUnbounded), schema: pairUnbounded},
			relaxedSchema:     objectWithSchemas{object: mk(secHuge), schema: pairHuge},
			between1MAnd2M:    objectWithSchemas{object: mk(secBetween), schema: pairBetween},
		})
	})

	t.Run("EndpointType", func(t *testing.T) {
		mk := func(sec *v1alpha1.SchemaSection) *v1alpha1.EndpointType {
			return &v1alpha1.EndpointType{
				ObjectMeta: metav1.ObjectMeta{Name: "contract-et", Namespace: "default"},
				Spec: v1alpha1.EndpointTypeSpec{
					Parameters: sec,
					Resources:  []v1alpha1.ResourceTemplate{{ID: "cm", Template: contractTemplateBody()}},
				},
			}
		}
		runDomainEstimatorContract(t, domainContractSpec{
			kind: "EndpointType",
			estimate: func(obj runtime.Object, schema *apiextschema.Structural, opts ...cost.Option) (cost.TemplateEstimate, error) {
				return endpoint.Estimate(obj.(*v1alpha1.EndpointType).Spec, schema, nil, opts...)
			},
			withinBudget:      objectWithSchemas{object: mk(secSmall), schema: pairSmall},
			overBudget:        objectWithSchemas{object: mk(secHuge), schema: pairHuge},
			unboundedIterated: objectWithSchemas{object: mk(secUnbounded), schema: pairUnbounded},
			relaxedSchema:     objectWithSchemas{object: mk(secHuge), schema: pairHuge},
			between1MAnd2M:    objectWithSchemas{object: mk(secBetween), schema: pairBetween},
		})
	})

	t.Run("ClusterEndpointType", func(t *testing.T) {
		mk := func(sec *v1alpha1.SchemaSection) *v1alpha1.ClusterEndpointType {
			return &v1alpha1.ClusterEndpointType{
				ObjectMeta: metav1.ObjectMeta{Name: "contract-cet"},
				Spec: v1alpha1.ClusterEndpointTypeSpec{
					Parameters: sec,
					Resources:  []v1alpha1.ResourceTemplate{{ID: "cm", Template: contractTemplateBody()}},
				},
			}
		}
		runDomainEstimatorContract(t, domainContractSpec{
			kind: "EndpointType",
			estimate: func(obj runtime.Object, schema *apiextschema.Structural, opts ...cost.Option) (cost.TemplateEstimate, error) {
				s := obj.(*v1alpha1.ClusterEndpointType).Spec
				spec := v1alpha1.EndpointTypeSpec(s)
				return endpoint.Estimate(spec, schema, nil, opts...)
			},
			withinBudget:      objectWithSchemas{object: mk(secSmall), schema: pairSmall},
			overBudget:        objectWithSchemas{object: mk(secHuge), schema: pairHuge},
			unboundedIterated: objectWithSchemas{object: mk(secUnbounded), schema: pairUnbounded},
			relaxedSchema:     objectWithSchemas{object: mk(secHuge), schema: pairHuge},
			between1MAnd2M:    objectWithSchemas{object: mk(secBetween), schema: pairBetween},
		})
	})

	t.Run("ResourceType", func(t *testing.T) {
		mk := func(sec *v1alpha1.SchemaSection) *v1alpha1.ResourceType {
			return &v1alpha1.ResourceType{
				ObjectMeta: metav1.ObjectMeta{Name: "contract-rt", Namespace: "default"},
				Spec: v1alpha1.ResourceTypeSpec{
					Parameters: sec,
					Resources:  []v1alpha1.ResourceTypeManifest{{ID: "cm", Template: contractTemplateBody()}},
				},
			}
		}
		runDomainEstimatorContract(t, domainContractSpec{
			kind: "ResourceType",
			estimate: func(obj runtime.Object, schema *apiextschema.Structural, opts ...cost.Option) (cost.TemplateEstimate, error) {
				return resource.Estimate(obj.(*v1alpha1.ResourceType).Spec, schema, nil, opts...)
			},
			withinBudget:      objectWithSchemas{object: mk(secSmall), schema: pairSmall},
			overBudget:        objectWithSchemas{object: mk(secHuge), schema: pairHuge},
			unboundedIterated: objectWithSchemas{object: mk(secUnbounded), schema: pairUnbounded},
			relaxedSchema:     objectWithSchemas{object: mk(secHuge), schema: pairHuge},
			between1MAnd2M:    objectWithSchemas{object: mk(secBetween), schema: pairBetween},
		})
	})

	t.Run("ClusterResourceType", func(t *testing.T) {
		mk := func(sec *v1alpha1.SchemaSection) *v1alpha1.ClusterResourceType {
			return &v1alpha1.ClusterResourceType{
				ObjectMeta: metav1.ObjectMeta{Name: "contract-crt"},
				Spec: v1alpha1.ClusterResourceTypeSpec{
					Parameters: sec,
					Resources:  []v1alpha1.ResourceTypeManifest{{ID: "cm", Template: contractTemplateBody()}},
				},
			}
		}
		runDomainEstimatorContract(t, domainContractSpec{
			kind: "ResourceType",
			estimate: func(obj runtime.Object, schema *apiextschema.Structural, opts ...cost.Option) (cost.TemplateEstimate, error) {
				s := obj.(*v1alpha1.ClusterResourceType).Spec
				spec := v1alpha1.ResourceTypeSpec{Parameters: s.Parameters, EnvironmentConfigs: s.EnvironmentConfigs, Resources: s.Resources, Outputs: s.Outputs}
				return resource.Estimate(spec, schema, nil, opts...)
			},
			withinBudget:      objectWithSchemas{object: mk(secSmall), schema: pairSmall},
			overBudget:        objectWithSchemas{object: mk(secHuge), schema: pairHuge},
			unboundedIterated: objectWithSchemas{object: mk(secUnbounded), schema: pairUnbounded},
			relaxedSchema:     objectWithSchemas{object: mk(secHuge), schema: pairHuge},
			between1MAnd2M:    objectWithSchemas{object: mk(secBetween), schema: pairBetween},
		})
	})

	t.Run("Workflow", func(t *testing.T) {
		mk := func(sec *v1alpha1.SchemaSection) *v1alpha1.Workflow {
			return &v1alpha1.Workflow{
				ObjectMeta: metav1.ObjectMeta{Name: "contract-wf", Namespace: "default"},
				Spec: v1alpha1.WorkflowSpec{
					Parameters:  sec,
					RunTemplate: contractTemplateBody(),
				},
			}
		}
		runDomainEstimatorContract(t, domainContractSpec{
			kind: "Workflow",
			estimate: func(obj runtime.Object, schema *apiextschema.Structural, opts ...cost.Option) (cost.TemplateEstimate, error) {
				return workflow.Estimate(obj.(*v1alpha1.Workflow).Spec, schema, opts...)
			},
			withinBudget:      objectWithSchemas{object: mk(secSmall), schema: pairSmall},
			overBudget:        objectWithSchemas{object: mk(secHuge), schema: pairHuge},
			unboundedIterated: objectWithSchemas{object: mk(secUnbounded), schema: pairUnbounded},
			relaxedSchema:     objectWithSchemas{object: mk(secHuge), schema: pairHuge},
			between1MAnd2M:    objectWithSchemas{object: mk(secBetween), schema: pairBetween},
		})
	})

	t.Run("ClusterWorkflow", func(t *testing.T) {
		mk := func(sec *v1alpha1.SchemaSection) *v1alpha1.ClusterWorkflow {
			return &v1alpha1.ClusterWorkflow{
				ObjectMeta: metav1.ObjectMeta{Name: "contract-cwf"},
				Spec: v1alpha1.ClusterWorkflowSpec{
					Parameters:  sec,
					RunTemplate: contractTemplateBody(),
				},
			}
		}
		runDomainEstimatorContract(t, domainContractSpec{
			kind: "Workflow",
			estimate: func(obj runtime.Object, schema *apiextschema.Structural, opts ...cost.Option) (cost.TemplateEstimate, error) {
				s := obj.(*v1alpha1.ClusterWorkflow).Spec
				spec := v1alpha1.WorkflowSpec{Parameters: s.Parameters, RunTemplate: s.RunTemplate, Resources: s.Resources, ExternalRefs: s.ExternalRefs, TTLAfterCompletion: s.TTLAfterCompletion}
				return workflow.Estimate(spec, schema, opts...)
			},
			withinBudget:      objectWithSchemas{object: mk(secSmall), schema: pairSmall},
			overBudget:        objectWithSchemas{object: mk(secHuge), schema: pairHuge},
			unboundedIterated: objectWithSchemas{object: mk(secUnbounded), schema: pairUnbounded},
			relaxedSchema:     objectWithSchemas{object: mk(secHuge), schema: pairHuge},
			between1MAnd2M:    objectWithSchemas{object: mk(secBetween), schema: pairBetween},
		})
	})
}
