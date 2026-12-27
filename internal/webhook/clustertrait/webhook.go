// Copyright 2025 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package clustertrait

import (
	"context"
	"fmt"

	apiextschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrl "sigs.k8s.io/controller-runtime"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	openritidevv1alpha1 "github.com/openriti-platform/openriti/api/v1alpha1"
	"github.com/openriti-platform/openriti/internal/limits"
	"github.com/openriti-platform/openriti/internal/validation/component"
	"github.com/openriti-platform/openriti/internal/validation/cost"
	"github.com/openriti-platform/openriti/internal/validation/schemautil"
	webhookutil "github.com/openriti-platform/openriti/internal/webhook"
)

// nolint:unused
// log is for logging in this package.
var clustertraitlog = logf.Log.WithName("clustertrait-resource")

// SetupClusterTraitWebhookWithManager registers the webhook for ClusterTrait in the manager.
func SetupClusterTraitWebhookWithManager(mgr ctrl.Manager, sd limits.SchemaDefaults, opts ...cost.Option) error {
	return ctrl.NewWebhookManagedBy(mgr, &openritidevv1alpha1.ClusterTrait{}).
		WithCustomValidator(NewValidator(sd, opts...)).
		Complete()
}

// +kubebuilder:webhook:path=/validate-openriti-dev-v1alpha1-clustertrait,mutating=false,failurePolicy=fail,sideEffects=None,groups=openriti.dev,resources=clustertraits,verbs=create;update,versions=v1alpha1,name=vclustertrait-v1alpha1.kb.io,admissionReviewVersions=v1

// Validator validates ClusterTrait resources
// +kubebuilder:object:generate=false
type Validator struct {
	costChecker    *cost.WebhookCostChecker
	schemaDefaults limits.SchemaDefaults
}

// NewValidator constructs a Validator configured with the given cost options.
func NewValidator(sd limits.SchemaDefaults, opts ...cost.Option) *Validator {
	return &Validator{
		costChecker:    cost.NewWebhookCostChecker(opts...),
		schemaDefaults: sd,
	}
}

var _ webhook.CustomValidator = &Validator{}

// ValidateCreate implements webhook.CustomValidator so a webhook will be registered for the type ClusterTrait.
func (v *Validator) ValidateCreate(ctx context.Context, obj runtime.Object) (admission.Warnings, error) {
	ct, ok := obj.(*openritidevv1alpha1.ClusterTrait)
	if !ok {
		return nil, fmt.Errorf("expected a ClusterTrait object but got %T", obj)
	}
	clustertraitlog.Info("Validation for ClusterTrait upon creation", "name", ct.GetName())

	allErrs := field.ErrorList{}

	// Extract and validate schemas, getting structural schemas for CEL validation
	paramSchema, envSchema, boundWarnings, schemaErrs := schemautil.ExtractAndValidateSchemas(
		ct.Spec.Parameters, ct.Spec.EnvironmentConfigs, field.NewPath("spec"), v.schemaDefaults,
	)
	allErrs = append(allErrs, schemaErrs...)

	allErrs = append(allErrs, component.ValidateTraitCreateTemplates(
		ct.Spec.Creates, field.NewPath("spec", "creates"))...)

	allErrs = append(allErrs, component.ValidateClusterTraitCreatesAndPatchesWithSchema(
		ct, paramSchema, envSchema,
	)...)

	if len(allErrs) > 0 {
		return nil, apierrors.NewInvalid(ct.GroupVersionKind().GroupKind(), ct.GetName(), allErrs)
	}

	costWarnings, err := v.costChecker.CheckCreate(ctx, "ClusterTrait", ct.GetName(),
		func(opts ...cost.Option) (cost.TemplateEstimate, error) {
			return component.EstimateTrait(ct.Spec.ToTraitSpec(), paramSchema, envSchema, opts...)
		})
	return append(boundWarnings, costWarnings...), err
}

// ValidateUpdate implements webhook.CustomValidator so a webhook will be registered for the type ClusterTrait.
func (v *Validator) ValidateUpdate(ctx context.Context, oldObj, newObj runtime.Object) (admission.Warnings, error) {
	var paramSchema, envSchema *apiextschema.Structural
	return webhookutil.ValidateTemplateUpdate(ctx, oldObj, newObj, webhookutil.TemplateUpdateHooks[*openritidevv1alpha1.ClusterTrait, openritidevv1alpha1.ClusterTraitSpec]{
		Kind:    "ClusterTrait",
		Checker: v.costChecker,
		SpecOf:  func(ct *openritidevv1alpha1.ClusterTrait) openritidevv1alpha1.ClusterTraitSpec { return ct.Spec },
		ValidateNew: func(newCT *openritidevv1alpha1.ClusterTrait) (admission.Warnings, field.ErrorList) {
			clustertraitlog.Info("Validation for ClusterTrait upon update", "name", newCT.GetName())
			allErrs := field.ErrorList{}
			var boundWarnings admission.Warnings
			var schemaErrs field.ErrorList
			paramSchema, envSchema, boundWarnings, schemaErrs = schemautil.ExtractAndValidateSchemas(
				newCT.Spec.Parameters, newCT.Spec.EnvironmentConfigs, field.NewPath("spec"), v.schemaDefaults,
			)
			allErrs = append(allErrs, schemaErrs...)
			allErrs = append(allErrs, component.ValidateTraitCreateTemplates(newCT.Spec.Creates, field.NewPath("spec", "creates"))...)
			allErrs = append(allErrs, component.ValidateClusterTraitCreatesAndPatchesWithSchema(newCT, paramSchema, envSchema)...)
			return boundWarnings, allErrs
		},
		EstimateOld: func(oldCT *openritidevv1alpha1.ClusterTrait, opts ...cost.Option) (cost.TemplateEstimate, error) {
			oldParamSchema, oldEnvSchema, err := schemautil.ExtractSchemasStrict(
				oldCT.Spec.Parameters, oldCT.Spec.EnvironmentConfigs, v.schemaDefaults,
			)
			if err != nil {
				return cost.TemplateEstimate{}, err
			}
			return component.EstimateTrait(oldCT.Spec.ToTraitSpec(), oldParamSchema, oldEnvSchema, opts...)
		},
		EstimateNew: func(newCT *openritidevv1alpha1.ClusterTrait, opts ...cost.Option) (cost.TemplateEstimate, error) {
			return component.EstimateTrait(newCT.Spec.ToTraitSpec(), paramSchema, envSchema, opts...)
		},
	})
}

// ValidateDelete implements webhook.CustomValidator so a webhook will be registered for the type ClusterTrait.
func (v *Validator) ValidateDelete(_ context.Context, obj runtime.Object) (admission.Warnings, error) {
	ct, ok := obj.(*openritidevv1alpha1.ClusterTrait)
	if !ok {
		return nil, fmt.Errorf("expected a ClusterTrait object but got %T", obj)
	}
	clustertraitlog.Info("Validation for ClusterTrait upon deletion", "name", ct.GetName())

	// No special validation needed for deletion
	return nil, nil
}
