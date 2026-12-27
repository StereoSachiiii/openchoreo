// Copyright 2025 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package trait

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
var traitlog = logf.Log.WithName("trait-resource")

// SetupTraitWebhookWithManager registers the webhook for Trait in the manager.
func SetupTraitWebhookWithManager(mgr ctrl.Manager, sd limits.SchemaDefaults, opts ...cost.Option) error {
	return ctrl.NewWebhookManagedBy(mgr, &openritidevv1alpha1.Trait{}).
		WithCustomValidator(NewValidator(sd, opts...)).
		Complete()
}

// +kubebuilder:webhook:path=/validate-openriti-dev-v1alpha1-trait,mutating=false,failurePolicy=fail,sideEffects=None,groups=openriti.dev,resources=traits,verbs=create;update,versions=v1alpha1,name=vtrait-v1alpha1.kb.io,admissionReviewVersions=v1

// Validator validates Trait resources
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

// ValidateCreate implements webhook.CustomValidator so a webhook will be registered for the type Trait.
func (v *Validator) ValidateCreate(ctx context.Context, obj runtime.Object) (admission.Warnings, error) {
	trait, ok := obj.(*openritidevv1alpha1.Trait)
	if !ok {
		return nil, fmt.Errorf("expected a Trait object but got %T", obj)
	}
	traitlog.Info("Validation for Trait upon creation", "name", trait.GetName())

	allErrs := field.ErrorList{}

	// Extract and validate schemas, getting structural schemas for CEL validation
	paramSchema, envSchema, boundWarnings, schemaErrs := schemautil.ExtractAndValidateSchemas(
		trait.Spec.Parameters, trait.Spec.EnvironmentConfigs, field.NewPath("spec"), v.schemaDefaults,
	)
	allErrs = append(allErrs, schemaErrs...)

	allErrs = append(allErrs, component.ValidateTraitCreateTemplates(
		trait.Spec.Creates, field.NewPath("spec", "creates"))...)

	allErrs = append(allErrs, component.ValidateTraitCreatesAndPatchesWithSchema(
		trait, paramSchema, envSchema,
	)...)

	if len(allErrs) > 0 {
		return nil, apierrors.NewInvalid(trait.GroupVersionKind().GroupKind(), trait.GetName(), allErrs)
	}

	costWarnings, err := v.costChecker.CheckCreate(ctx, "Trait", trait.GetName(),
		func(opts ...cost.Option) (cost.TemplateEstimate, error) {
			return component.EstimateTrait(trait.Spec, paramSchema, envSchema, opts...)
		})
	return append(boundWarnings, costWarnings...), err
}

// ValidateUpdate implements webhook.CustomValidator so a webhook will be registered for the type Trait.
func (v *Validator) ValidateUpdate(ctx context.Context, oldObj, newObj runtime.Object) (admission.Warnings, error) {
	var paramSchema, envSchema *apiextschema.Structural
	return webhookutil.ValidateTemplateUpdate(ctx, oldObj, newObj, webhookutil.TemplateUpdateHooks[*openritidevv1alpha1.Trait, openritidevv1alpha1.TraitSpec]{
		Kind:    "Trait",
		Checker: v.costChecker,
		SpecOf:  func(t *openritidevv1alpha1.Trait) openritidevv1alpha1.TraitSpec { return t.Spec },
		ValidateNew: func(newTrait *openritidevv1alpha1.Trait) (admission.Warnings, field.ErrorList) {
			traitlog.Info("Validation for Trait upon update", "name", newTrait.GetName())
			allErrs := field.ErrorList{}
			var boundWarnings admission.Warnings
			var schemaErrs field.ErrorList
			paramSchema, envSchema, boundWarnings, schemaErrs = schemautil.ExtractAndValidateSchemas(
				newTrait.Spec.Parameters, newTrait.Spec.EnvironmentConfigs, field.NewPath("spec"), v.schemaDefaults,
			)
			allErrs = append(allErrs, schemaErrs...)
			allErrs = append(allErrs, component.ValidateTraitCreateTemplates(newTrait.Spec.Creates, field.NewPath("spec", "creates"))...)
			allErrs = append(allErrs, component.ValidateTraitCreatesAndPatchesWithSchema(newTrait, paramSchema, envSchema)...)
			return boundWarnings, allErrs
		},
		EstimateOld: func(oldTrait *openritidevv1alpha1.Trait, opts ...cost.Option) (cost.TemplateEstimate, error) {
			oldParamSchema, oldEnvSchema, err := schemautil.ExtractSchemasStrict(
				oldTrait.Spec.Parameters, oldTrait.Spec.EnvironmentConfigs, v.schemaDefaults,
			)
			if err != nil {
				return cost.TemplateEstimate{}, err
			}
			return component.EstimateTrait(oldTrait.Spec, oldParamSchema, oldEnvSchema, opts...)
		},
		EstimateNew: func(newTrait *openritidevv1alpha1.Trait, opts ...cost.Option) (cost.TemplateEstimate, error) {
			return component.EstimateTrait(newTrait.Spec, paramSchema, envSchema, opts...)
		},
	})
}

// ValidateDelete implements webhook.CustomValidator so a webhook will be registered for the type Trait.
func (v *Validator) ValidateDelete(ctx context.Context, obj runtime.Object) (admission.Warnings, error) {
	trait, ok := obj.(*openritidevv1alpha1.Trait)
	if !ok {
		return nil, fmt.Errorf("expected a Trait object but got %T", obj)
	}
	traitlog.Info("Validation for Trait upon deletion", "name", trait.GetName())

	// No special validation needed for deletion
	return nil, nil
}
