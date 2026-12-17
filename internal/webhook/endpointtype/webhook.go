// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package endpointtype

import (
	"context"
	"fmt"

	apiextschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrl "sigs.k8s.io/controller-runtime"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	openchoreodevv1alpha1 "github.com/openchoreo/openchoreo/api/v1alpha1"
	"github.com/openchoreo/openchoreo/internal/validation/cost"
	endpointvalidation "github.com/openchoreo/openchoreo/internal/validation/endpoint"
	"github.com/openchoreo/openchoreo/internal/validation/schemautil"
)

var endpointtypelog = logf.Log.WithName("endpointtype-resource")

// SetupEndpointTypeWebhookWithManager registers the validating webhook for
// EndpointType in the manager.
func SetupEndpointTypeWebhookWithManager(mgr ctrl.Manager, opts ...cost.Option) error {
	return ctrl.NewWebhookManagedBy(mgr, &openchoreodevv1alpha1.EndpointType{}).
		WithCustomValidator(NewValidator(opts...)).
		Complete()
}

// +kubebuilder:webhook:path=/validate-openchoreo-dev-v1alpha1-endpointtype,mutating=false,failurePolicy=fail,sideEffects=None,groups=openchoreo.dev,resources=endpointtypes,verbs=create;update,versions=v1alpha1,name=vendpointtype-v1alpha1.kb.io,admissionReviewVersions=v1

// Validator validates EndpointType resources.
// +kubebuilder:object:generate=false
type Validator struct {
	costChecker *cost.WebhookCostChecker
}

// NewValidator constructs a Validator configured with the given cost options.
func NewValidator(opts ...cost.Option) *Validator {
	return &Validator{
		costChecker: cost.NewWebhookCostChecker(opts...),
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
	oldET, ok := oldObj.(*openchoreodevv1alpha1.EndpointType)
	if !ok {
		return nil, fmt.Errorf("expected an EndpointType object for the oldObj but got %T", oldObj)
	}
	et, ok := newObj.(*openchoreodevv1alpha1.EndpointType)
	if !ok {
		return nil, fmt.Errorf("expected an EndpointType object for the newObj but got %T", newObj)
	}
	endpointtypelog.Info("Validation for EndpointType upon update", "name", et.GetName())

	if !et.DeletionTimestamp.IsZero() && equality.Semantic.DeepEqual(oldET.Spec, et.Spec) {
		return nil, nil
	}

	paramSchema, envSchema, boundWarnings, err := v.validate(et)
	if err != nil {
		return nil, err
	}

	if equality.Semantic.DeepEqual(oldET.Spec, et.Spec) {
		return nil, nil
	}

	costWarnings, err := v.costChecker.CheckUpdate(ctx, "EndpointType", et.GetName(),
		func(opts ...cost.Option) (cost.TemplateEstimate, error) {
			oldParamSchema, oldEnvSchema, err := schemautil.ExtractSchemasStrict(
				oldET.Spec.Parameters, oldET.Spec.EnvironmentConfigs, v.costChecker.SchemaDefaults(),
			)
			if err != nil {
				return cost.TemplateEstimate{}, err
			}
			return endpointvalidation.Estimate(oldET.Spec, oldParamSchema, oldEnvSchema, opts...)
		},
		func(opts ...cost.Option) (cost.TemplateEstimate, error) {
			return endpointvalidation.Estimate(et.Spec, paramSchema, envSchema, opts...)
		},
	)
	return append(boundWarnings, costWarnings...), err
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
	paramSchema, envSchema, boundWarnings, errs := endpointvalidation.ValidateEndpointTypeSpecWithSchemas(&et.Spec, field.NewPath("spec"), v.costChecker.SchemaDefaults())
	if len(errs) > 0 {
		return nil, nil, nil, apierrors.NewInvalid(et.GroupVersionKind().GroupKind(), et.GetName(), errs)
	}
	return paramSchema, envSchema, boundWarnings, nil
}
