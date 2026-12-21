// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package endpointtype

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
	endpointvalidation "github.com/openchoreo/openchoreo/internal/validation/endpoint"
	"github.com/openchoreo/openchoreo/internal/validation/schemautil"
	webhookutil "github.com/openchoreo/openchoreo/internal/webhook"
)

var endpointtypelog = logf.Log.WithName("endpointtype-resource")

// SetupEndpointTypeWebhookWithManager registers the validating webhook for
// EndpointType in the manager.
func SetupEndpointTypeWebhookWithManager(mgr ctrl.Manager, sd limits.SchemaDefaults, opts ...cost.Option) error {
	return ctrl.NewWebhookManagedBy(mgr, &openchoreodevv1alpha1.EndpointType{}).
		WithCustomValidator(NewValidator(sd, opts...)).
		Complete()
}

// +kubebuilder:webhook:path=/validate-openchoreo-dev-v1alpha1-endpointtype,mutating=false,failurePolicy=fail,sideEffects=None,groups=openchoreo.dev,resources=endpointtypes,verbs=create;update,versions=v1alpha1,name=vendpointtype-v1alpha1.kb.io,admissionReviewVersions=v1

// Validator validates EndpointType resources.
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

// ValidateCreate runs the endpoint-type spec validator on creation.
func (v *Validator) ValidateCreate(ctx context.Context, obj runtime.Object) (admission.Warnings, error) {
	et, ok := obj.(*openchoreodevv1alpha1.EndpointType)
	if !ok {
		return nil, fmt.Errorf("expected an EndpointType object but got %T", obj)
	}
	endpointtypelog.Info("Validation for EndpointType upon creation", "name", et.GetName())

	paramSchema, envSchema, boundWarnings, err := v.validate(et)
	if err != nil {
		return nil, err
	}

	costWarnings, err := v.costChecker.CheckCreate(ctx, "EndpointType", et.GetName(),
		func(opts ...cost.Option) (cost.TemplateEstimate, error) {
			return endpointvalidation.Estimate(et.Spec, paramSchema, envSchema, opts...)
		})
	return append(boundWarnings, costWarnings...), err
}

// ValidateUpdate re-runs the validator on the new object. Endpoints pin a
// snapshot of the type in their EndpointRelease, so an update affects only
// releases cut after it; validating it here keeps those releases renderable.
func (v *Validator) ValidateUpdate(ctx context.Context, oldObj, newObj runtime.Object) (admission.Warnings, error) {
	var paramSchema, envSchema *apiextschema.Structural
	return webhookutil.ValidateTemplateUpdate(ctx, oldObj, newObj, webhookutil.TemplateUpdateHooks[*openchoreodevv1alpha1.EndpointType, openchoreodevv1alpha1.EndpointTypeSpec]{
		Kind:    "EndpointType",
		Checker: v.costChecker,
		SpecOf:  func(et *openchoreodevv1alpha1.EndpointType) openchoreodevv1alpha1.EndpointTypeSpec { return et.Spec },
		ValidateNew: func(et *openchoreodevv1alpha1.EndpointType) (admission.Warnings, field.ErrorList) {
			endpointtypelog.Info("Validation for EndpointType upon update", "name", et.GetName())
			var boundWarnings admission.Warnings
			var errs field.ErrorList
			paramSchema, envSchema, boundWarnings, errs = endpointvalidation.ValidateEndpointTypeSpecWithSchemas(&et.Spec, field.NewPath("spec"), v.schemaDefaults)
			return boundWarnings, errs
		},
		EstimateOld: func(oldET *openchoreodevv1alpha1.EndpointType, opts ...cost.Option) (cost.TemplateEstimate, error) {
			oldParamSchema, oldEnvSchema, err := schemautil.ExtractSchemasStrict(
				oldET.Spec.Parameters, oldET.Spec.EnvironmentConfigs, v.schemaDefaults,
			)
			if err != nil {
				return cost.TemplateEstimate{}, err
			}
			return endpointvalidation.Estimate(oldET.Spec, oldParamSchema, oldEnvSchema, opts...)
		},
		EstimateNew: func(et *openchoreodevv1alpha1.EndpointType, opts ...cost.Option) (cost.TemplateEstimate, error) {
			return endpointvalidation.Estimate(et.Spec, paramSchema, envSchema, opts...)
		},
	})
}

// ValidateDelete is a no-op. Existing Endpoints keep rendering from the
// snapshot pinned in their EndpointRelease.
func (v *Validator) ValidateDelete(_ context.Context, obj runtime.Object) (admission.Warnings, error) {
	if _, ok := obj.(*openchoreodevv1alpha1.EndpointType); !ok {
		return nil, fmt.Errorf("expected an EndpointType object but got %T", obj)
	}
	return nil, nil
}

func (v *Validator) validate(et *openchoreodevv1alpha1.EndpointType) (*apiextschema.Structural, *apiextschema.Structural, admission.Warnings, error) {
	paramSchema, envSchema, boundWarnings, errs := endpointvalidation.ValidateEndpointTypeSpecWithSchemas(&et.Spec, field.NewPath("spec"), v.schemaDefaults)
	if len(errs) > 0 {
		return nil, nil, nil, apierrors.NewInvalid(et.GroupVersionKind().GroupKind(), et.GetName(), errs)
	}
	return paramSchema, envSchema, boundWarnings, nil
}
