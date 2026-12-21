// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package resourcetype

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

	openchoreodevv1alpha1 "github.com/openchoreo/openchoreo/api/v1alpha1"
	"github.com/openchoreo/openchoreo/internal/limits"
	"github.com/openchoreo/openchoreo/internal/validation/cost"
	resourcevalidation "github.com/openchoreo/openchoreo/internal/validation/resource"
	"github.com/openchoreo/openchoreo/internal/validation/schemautil"
	webhookutil "github.com/openchoreo/openchoreo/internal/webhook"
)

// log is for logging in this package.
//
//nolint:unused // exported via webhook bootstrap; keeps parity with sibling webhooks
var resourcetypelog = logf.Log.WithName("resourcetype-resource")

// SetupResourceTypeWebhookWithManager registers the validating webhook for
// ResourceType in the manager.
func SetupResourceTypeWebhookWithManager(mgr ctrl.Manager, sd limits.SchemaDefaults, opts ...cost.Option) error {
	return ctrl.NewWebhookManagedBy(mgr, &openchoreodevv1alpha1.ResourceType{}).
		WithCustomValidator(NewValidator(sd, opts...)).
		Complete()
}

// +kubebuilder:webhook:path=/validate-openchoreo-dev-v1alpha1-resourcetype,mutating=false,failurePolicy=fail,sideEffects=None,groups=openchoreo.dev,resources=resourcetypes,verbs=create;update,versions=v1alpha1,name=vresourcetype-v1alpha1.kb.io,admissionReviewVersions=v1

// Validator validates ResourceType resources.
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

// ValidateCreate runs the resource-type spec validator on creation.
func (v *Validator) ValidateCreate(ctx context.Context, obj runtime.Object) (admission.Warnings, error) {
	rt, ok := obj.(*openchoreodevv1alpha1.ResourceType)
	if !ok {
		return nil, fmt.Errorf("expected a ResourceType object but got %T", obj)
	}
	resourcetypelog.Info("Validation for ResourceType upon creation", "name", rt.GetName())

	paramSchema, envSchema, boundWarnings, errs := resourcevalidation.ValidateResourceTypeSpecWithSchemas(&rt.Spec, field.NewPath("spec"), v.schemaDefaults)
	errs = append(errs, resourcevalidation.ValidateLocalDevAddressesAnnotation(
		rt.Annotations, rt.Spec.Outputs, field.NewPath("metadata", "annotations"))...)
	if len(errs) > 0 {
		return nil, apierrors.NewInvalid(rt.GroupVersionKind().GroupKind(), rt.GetName(), errs)
	}

	costWarnings, err := v.costChecker.CheckCreate(ctx, "ResourceType", rt.GetName(),
		func(opts ...cost.Option) (cost.TemplateEstimate, error) {
			return resourcevalidation.Estimate(rt.Spec, paramSchema, envSchema, opts...)
		})
	return append(boundWarnings, costWarnings...), err
}

// ValidateUpdate re-runs the validator on the new object. Spec immutability
// for individual fields is enforced by CRD CEL markers; the rest of the spec
// is re-validated to catch CEL drift introduced by an update.
func (v *Validator) ValidateUpdate(ctx context.Context, oldObj, newObj runtime.Object) (admission.Warnings, error) {
	var paramSchema, envSchema *apiextschema.Structural
	return webhookutil.ValidateTemplateUpdate(ctx, oldObj, newObj, webhookutil.TemplateUpdateHooks[*openchoreodevv1alpha1.ResourceType, openchoreodevv1alpha1.ResourceTypeSpec]{
		Kind:    "ResourceType",
		Checker: v.costChecker,
		SpecOf:  func(rt *openchoreodevv1alpha1.ResourceType) openchoreodevv1alpha1.ResourceTypeSpec { return rt.Spec },
		ValidateNew: func(rt *openchoreodevv1alpha1.ResourceType) (admission.Warnings, field.ErrorList) {
			resourcetypelog.Info("Validation for ResourceType upon update", "name", rt.GetName())
			var boundWarnings admission.Warnings
			var errs field.ErrorList
			paramSchema, envSchema, boundWarnings, errs = resourcevalidation.ValidateResourceTypeSpecWithSchemas(&rt.Spec, field.NewPath("spec"), v.schemaDefaults)
			errs = append(errs, resourcevalidation.ValidateLocalDevAddressesAnnotation(
				rt.Annotations, rt.Spec.Outputs, field.NewPath("metadata", "annotations"))...)
			return boundWarnings, errs
		},
		EstimateOld: func(oldRT *openchoreodevv1alpha1.ResourceType, opts ...cost.Option) (cost.TemplateEstimate, error) {
			oldParamSchema, oldEnvSchema, err := schemautil.ExtractSchemasStrict(
				oldRT.Spec.Parameters, oldRT.Spec.EnvironmentConfigs, v.schemaDefaults,
			)
			if err != nil {
				return cost.TemplateEstimate{}, err
			}
			return resourcevalidation.Estimate(oldRT.Spec, oldParamSchema, oldEnvSchema, opts...)
		},
		EstimateNew: func(rt *openchoreodevv1alpha1.ResourceType, opts ...cost.Option) (cost.TemplateEstimate, error) {
			return resourcevalidation.Estimate(rt.Spec, paramSchema, envSchema, opts...)
		},
	})
}

// ValidateDelete is a no-op. ResourceType deletion is gated by RBAC and the
// runtime impact is bounded by the existing finalizer logic on consumers.
func (v *Validator) ValidateDelete(_ context.Context, obj runtime.Object) (admission.Warnings, error) {
	rt, ok := obj.(*openchoreodevv1alpha1.ResourceType)
	if !ok {
		return nil, fmt.Errorf("expected a ResourceType object but got %T", obj)
	}
	resourcetypelog.Info("Validation for ResourceType upon deletion", "name", rt.GetName())
	return nil, nil
}
