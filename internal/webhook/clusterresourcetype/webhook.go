// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package clusterresourcetype

import (
	"context"
	"fmt"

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
	resourcevalidation "github.com/openchoreo/openchoreo/internal/validation/resource"
	"github.com/openchoreo/openchoreo/internal/validation/schemautil"
)

//nolint:unused // exported via webhook bootstrap; keeps parity with sibling webhooks
var clusterresourcetypelog = logf.Log.WithName("clusterresourcetype-resource")

// SetupClusterResourceTypeWebhookWithManager registers the validating webhook
// for ClusterResourceType in the manager.
func SetupClusterResourceTypeWebhookWithManager(mgr ctrl.Manager, opts ...cost.Option) error {
	return ctrl.NewWebhookManagedBy(mgr, &openchoreodevv1alpha1.ClusterResourceType{}).
		WithCustomValidator(NewValidator(opts...)).
		Complete()
}

// +kubebuilder:webhook:path=/validate-openchoreo-dev-v1alpha1-clusterresourcetype,mutating=false,failurePolicy=fail,sideEffects=None,groups=openchoreo.dev,resources=clusterresourcetypes,verbs=create;update,versions=v1alpha1,name=vclusterresourcetype-v1alpha1.kb.io,admissionReviewVersions=v1

// Validator validates ClusterResourceType resources.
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

func toResourceTypeSpec(s openchoreodevv1alpha1.ClusterResourceTypeSpec) openchoreodevv1alpha1.ResourceTypeSpec {
	return openchoreodevv1alpha1.ResourceTypeSpec{
		Parameters:         s.Parameters,
		EnvironmentConfigs: s.EnvironmentConfigs,
		Resources:          s.Resources,
		Outputs:            s.Outputs,
	}
}

// ValidateCreate runs the cluster-scoped resource-type spec validator.
func (v *Validator) ValidateCreate(ctx context.Context, obj runtime.Object) (admission.Warnings, error) {
	crt, ok := obj.(*openchoreodevv1alpha1.ClusterResourceType)
	if !ok {
		return nil, fmt.Errorf("expected a ClusterResourceType object but got %T", obj)
	}
	clusterresourcetypelog.Info("Validation for ClusterResourceType upon creation", "name", crt.GetName())

	paramSchema, envSchema, boundWarnings, errs := resourcevalidation.ValidateClusterResourceTypeSpecWithSchemas(&crt.Spec, field.NewPath("spec"), v.costChecker.SchemaDefaults())
	errs = append(errs, resourcevalidation.ValidateLocalDevAddressesAnnotation(
		crt.Annotations, crt.Spec.Outputs, field.NewPath("metadata", "annotations"))...)
	if len(errs) > 0 {
		return nil, apierrors.NewInvalid(crt.GroupVersionKind().GroupKind(), crt.GetName(), errs)
	}

	costWarnings, err := v.costChecker.CheckCreate(ctx, "ClusterResourceType", crt.GetName(),
		func(opts ...cost.Option) (cost.TemplateEstimate, error) {
			return resourcevalidation.Estimate(toResourceTypeSpec(crt.Spec), paramSchema, envSchema, opts...)
		})
	return append(boundWarnings, costWarnings...), err
}

// ValidateUpdate re-runs the validator on the new object.
func (v *Validator) ValidateUpdate(ctx context.Context, oldObj, newObj runtime.Object) (admission.Warnings, error) {
	oldCRT, ok := oldObj.(*openchoreodevv1alpha1.ClusterResourceType)
	if !ok {
		return nil, fmt.Errorf("expected a ClusterResourceType object for the oldObj but got %T", oldObj)
	}
	crt, ok := newObj.(*openchoreodevv1alpha1.ClusterResourceType)
	if !ok {
		return nil, fmt.Errorf("expected a ClusterResourceType object for the newObj but got %T", newObj)
	}
	clusterresourcetypelog.Info("Validation for ClusterResourceType upon update", "name", crt.GetName())

	if !crt.DeletionTimestamp.IsZero() && equality.Semantic.DeepEqual(oldCRT.Spec, crt.Spec) {
		return nil, nil
	}

	paramSchema, envSchema, boundWarnings, errs := resourcevalidation.ValidateClusterResourceTypeSpecWithSchemas(&crt.Spec, field.NewPath("spec"), v.costChecker.SchemaDefaults())
	errs = append(errs, resourcevalidation.ValidateLocalDevAddressesAnnotation(
		crt.Annotations, crt.Spec.Outputs, field.NewPath("metadata", "annotations"))...)
	if len(errs) > 0 {
		return nil, apierrors.NewInvalid(crt.GroupVersionKind().GroupKind(), crt.GetName(), errs)
	}

	if equality.Semantic.DeepEqual(oldCRT.Spec, crt.Spec) {
		return nil, nil
	}

	costWarnings, err := v.costChecker.CheckUpdate(ctx, "ClusterResourceType", crt.GetName(),
		func(opts ...cost.Option) (cost.TemplateEstimate, error) {
			oldParamSchema, oldEnvSchema, err := schemautil.ExtractSchemasStrict(
				oldCRT.Spec.Parameters, oldCRT.Spec.EnvironmentConfigs, v.costChecker.SchemaDefaults(),
			)
			if err != nil {
				return cost.TemplateEstimate{}, err
			}
			return resourcevalidation.Estimate(toResourceTypeSpec(oldCRT.Spec), oldParamSchema, oldEnvSchema, opts...)
		},
		func(opts ...cost.Option) (cost.TemplateEstimate, error) {
			return resourcevalidation.Estimate(toResourceTypeSpec(crt.Spec), paramSchema, envSchema, opts...)
		},
	)
	return append(boundWarnings, costWarnings...), err
}

// ValidateDelete is a no-op. ClusterResourceType deletion is gated by RBAC
// and the runtime impact is bounded by the existing finalizer logic on
// consumers.
func (v *Validator) ValidateDelete(_ context.Context, obj runtime.Object) (admission.Warnings, error) {
	crt, ok := obj.(*openchoreodevv1alpha1.ClusterResourceType)
	if !ok {
		return nil, fmt.Errorf("expected a ClusterResourceType object but got %T", obj)
	}
	clusterresourcetypelog.Info("Validation for ClusterResourceType upon deletion", "name", crt.GetName())
	return nil, nil
}
