// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package clusterendpointtype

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
	"github.com/openriti-platform/openriti/internal/validation/cost"
	endpointvalidation "github.com/openriti-platform/openriti/internal/validation/endpoint"
	"github.com/openriti-platform/openriti/internal/validation/schemautil"
	webhookutil "github.com/openriti-platform/openriti/internal/webhook"
)

var clusterendpointtypelog = logf.Log.WithName("clusterendpointtype-resource")

// SetupClusterEndpointTypeWebhookWithManager registers the validating webhook
// for ClusterEndpointType in the manager.
func SetupClusterEndpointTypeWebhookWithManager(mgr ctrl.Manager, sd limits.SchemaDefaults, opts ...cost.Option) error {
	return ctrl.NewWebhookManagedBy(mgr, &openritidevv1alpha1.ClusterEndpointType{}).
		WithCustomValidator(NewValidator(sd, opts...)).
		Complete()
}

// +kubebuilder:webhook:path=/validate-openriti-dev-v1alpha1-clusterendpointtype,mutating=false,failurePolicy=fail,sideEffects=None,groups=openriti.dev,resources=clusterendpointtypes,verbs=create;update,versions=v1alpha1,name=vclusterendpointtype-v1alpha1.kb.io,admissionReviewVersions=v1

// Validator validates ClusterEndpointType resources.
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

func toEndpointTypeSpec(s openritidevv1alpha1.ClusterEndpointTypeSpec) openritidevv1alpha1.EndpointTypeSpec {
	return openritidevv1alpha1.EndpointTypeSpec(s)
}

// ValidateCreate runs the endpoint-type spec validator on creation.
func (v *Validator) ValidateCreate(ctx context.Context, obj runtime.Object) (admission.Warnings, error) {
	cet, ok := obj.(*openritidevv1alpha1.ClusterEndpointType)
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
	var paramSchema, envSchema *apiextschema.Structural
	return webhookutil.ValidateTemplateUpdate(ctx, oldObj, newObj, webhookutil.TemplateUpdateHooks[*openritidevv1alpha1.ClusterEndpointType, openritidevv1alpha1.ClusterEndpointTypeSpec]{
		Kind:    "ClusterEndpointType",
		Checker: v.costChecker,
		SpecOf: func(cet *openritidevv1alpha1.ClusterEndpointType) openritidevv1alpha1.ClusterEndpointTypeSpec {
			return cet.Spec
		},
		ValidateNew: func(cet *openritidevv1alpha1.ClusterEndpointType) (admission.Warnings, field.ErrorList) {
			clusterendpointtypelog.Info("Validation for ClusterEndpointType upon update", "name", cet.GetName())
			var boundWarnings admission.Warnings
			var errs field.ErrorList
			paramSchema, envSchema, boundWarnings, errs = endpointvalidation.ValidateClusterEndpointTypeSpecWithSchemas(&cet.Spec, field.NewPath("spec"), v.schemaDefaults)
			return boundWarnings, errs
		},
		EstimateOld: func(oldCET *openritidevv1alpha1.ClusterEndpointType, opts ...cost.Option) (cost.TemplateEstimate, error) {
			oldParamSchema, oldEnvSchema, err := schemautil.ExtractSchemasStrict(
				oldCET.Spec.Parameters, oldCET.Spec.EnvironmentConfigs, v.schemaDefaults,
			)
			if err != nil {
				return cost.TemplateEstimate{}, err
			}
			return endpointvalidation.Estimate(toEndpointTypeSpec(oldCET.Spec), oldParamSchema, oldEnvSchema, opts...)
		},
		EstimateNew: func(cet *openritidevv1alpha1.ClusterEndpointType, opts ...cost.Option) (cost.TemplateEstimate, error) {
			return endpointvalidation.Estimate(toEndpointTypeSpec(cet.Spec), paramSchema, envSchema, opts...)
		},
	})
}

// ValidateDelete is a no-op. Existing Endpoints keep rendering from the
// snapshot pinned in their EndpointRelease.
func (v *Validator) ValidateDelete(_ context.Context, obj runtime.Object) (admission.Warnings, error) {
	if _, ok := obj.(*openritidevv1alpha1.ClusterEndpointType); !ok {
		return nil, fmt.Errorf("expected a ClusterEndpointType object but got %T", obj)
	}
	return nil, nil
}

func (v *Validator) validate(cet *openritidevv1alpha1.ClusterEndpointType) (*apiextschema.Structural, *apiextschema.Structural, admission.Warnings, error) {
	paramSchema, envSchema, boundWarnings, errs := endpointvalidation.ValidateClusterEndpointTypeSpecWithSchemas(&cet.Spec, field.NewPath("spec"), v.schemaDefaults)
	if len(errs) > 0 {
		return nil, nil, nil, apierrors.NewInvalid(cet.GroupVersionKind().GroupKind(), cet.GetName(), errs)
	}
	return paramSchema, envSchema, boundWarnings, nil
}
