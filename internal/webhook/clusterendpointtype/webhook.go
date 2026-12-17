// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package clusterendpointtype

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

var clusterendpointtypelog = logf.Log.WithName("clusterendpointtype-resource")

// SetupClusterEndpointTypeWebhookWithManager registers the validating webhook
// for ClusterEndpointType in the manager.
func SetupClusterEndpointTypeWebhookWithManager(mgr ctrl.Manager, opts ...cost.Option) error {
	return ctrl.NewWebhookManagedBy(mgr, &openchoreodevv1alpha1.ClusterEndpointType{}).
		WithCustomValidator(NewValidator(opts...)).
		Complete()
}

// +kubebuilder:webhook:path=/validate-openchoreo-dev-v1alpha1-clusterendpointtype,mutating=false,failurePolicy=fail,sideEffects=None,groups=openchoreo.dev,resources=clusterendpointtypes,verbs=create;update,versions=v1alpha1,name=vclusterendpointtype-v1alpha1.kb.io,admissionReviewVersions=v1

// Validator validates ClusterEndpointType resources.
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

func toEndpointTypeSpec(s openchoreodevv1alpha1.ClusterEndpointTypeSpec) openchoreodevv1alpha1.EndpointTypeSpec {
	return openchoreodevv1alpha1.EndpointTypeSpec(s)
}

// ValidateCreate runs the endpoint-type spec validator on creation.
func (v *Validator) ValidateCreate(ctx context.Context, obj runtime.Object) (admission.Warnings, error) {
	cet, ok := obj.(*openchoreodevv1alpha1.ClusterEndpointType)
	if !ok {
		return nil, fmt.Errorf("expected a ClusterEndpointType object but got %T", obj)
	}
	clusterendpointtypelog.Info("Validation for ClusterEndpointType upon creation", "name", cet.GetName())

	paramSchema, envSchema, boundWarnings, err := v.validate(cet)
	if err != nil {
		return nil, err
	}

	costWarnings, err := v.costChecker.CheckCreate(ctx, "ClusterEndpointType", cet.GetName(),
		func(opts ...cost.Option) (cost.TemplateEstimate, error) {
			return endpointvalidation.Estimate(toEndpointTypeSpec(cet.Spec), paramSchema, envSchema, opts...)
		})
	return append(boundWarnings, costWarnings...), err
}

// ValidateUpdate re-runs the validator on the new object. Endpoints pin a
// snapshot of the type in their EndpointRelease, so an update affects only
// releases cut after it; validating it here keeps those releases renderable.
func (v *Validator) ValidateUpdate(ctx context.Context, oldObj, newObj runtime.Object) (admission.Warnings, error) {
	oldCET, ok := oldObj.(*openchoreodevv1alpha1.ClusterEndpointType)
	if !ok {
		return nil, fmt.Errorf("expected a ClusterEndpointType object for the oldObj but got %T", oldObj)
	}
	cet, ok := newObj.(*openchoreodevv1alpha1.ClusterEndpointType)
	if !ok {
		return nil, fmt.Errorf("expected a ClusterEndpointType object for the newObj but got %T", newObj)
	}
	clusterendpointtypelog.Info("Validation for ClusterEndpointType upon update", "name", cet.GetName())

	if !cet.DeletionTimestamp.IsZero() && equality.Semantic.DeepEqual(oldCET.Spec, cet.Spec) {
		return nil, nil
	}

	paramSchema, envSchema, boundWarnings, err := v.validate(cet)
	if err != nil {
		return nil, err
	}

	if equality.Semantic.DeepEqual(oldCET.Spec, cet.Spec) {
		return nil, nil
	}

	costWarnings, err := v.costChecker.CheckUpdate(ctx, "ClusterEndpointType", cet.GetName(),
		func(opts ...cost.Option) (cost.TemplateEstimate, error) {
			oldParamSchema, oldEnvSchema, err := schemautil.ExtractSchemasStrict(
				oldCET.Spec.Parameters, oldCET.Spec.EnvironmentConfigs, v.costChecker.SchemaDefaults(),
			)
			if err != nil {
				return cost.TemplateEstimate{}, err
			}
			return endpointvalidation.Estimate(toEndpointTypeSpec(oldCET.Spec), oldParamSchema, oldEnvSchema, opts...)
		},
		func(opts ...cost.Option) (cost.TemplateEstimate, error) {
			return endpointvalidation.Estimate(toEndpointTypeSpec(cet.Spec), paramSchema, envSchema, opts...)
		},
	)
	return append(boundWarnings, costWarnings...), err
}

// ValidateDelete is a no-op. Existing Endpoints keep rendering from the
// snapshot pinned in their EndpointRelease.
func (v *Validator) ValidateDelete(_ context.Context, obj runtime.Object) (admission.Warnings, error) {
	if _, ok := obj.(*openchoreodevv1alpha1.ClusterEndpointType); !ok {
		return nil, fmt.Errorf("expected a ClusterEndpointType object but got %T", obj)
	}
	return nil, nil
}

func (v *Validator) validate(cet *openchoreodevv1alpha1.ClusterEndpointType) (*apiextschema.Structural, *apiextschema.Structural, admission.Warnings, error) {
	paramSchema, envSchema, boundWarnings, errs := endpointvalidation.ValidateClusterEndpointTypeSpecWithSchemas(&cet.Spec, field.NewPath("spec"), v.costChecker.SchemaDefaults())
	if len(errs) > 0 {
		return nil, nil, nil, apierrors.NewInvalid(cet.GroupVersionKind().GroupKind(), cet.GetName(), errs)
	}
	return paramSchema, envSchema, boundWarnings, nil
}
