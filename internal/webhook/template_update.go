// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

// Package webhook contains shared admission webhook helpers.
package webhook

import (
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/openriti-platform/openriti/internal/validation/cost"
)

// TemplateUpdateHooks defines the kind-specific callbacks for ValidateTemplateUpdate.
type TemplateUpdateHooks[T client.Object, S any] struct {
	Kind        string
	Checker     *cost.WebhookCostChecker
	SpecOf      func(obj T) S
	ValidateNew func(newObj T) (admission.Warnings, field.ErrorList)
	EstimateOld func(oldObj T, opts ...cost.Option) (cost.TemplateEstimate, error)
	EstimateNew func(newObj T, opts ...cost.Option) (cost.TemplateEstimate, error)
}

// ValidateTemplateUpdate runs the shared admission update lifecycle for template CRDs:
// type assertions, terminating metadata-only bypass, structural/CEL validation of newObj,
// non-terminating spec-equality bypass, lazy CheckUpdate ratchet, and warning merge.
func ValidateTemplateUpdate[T client.Object, S any](
	ctx context.Context,
	oldObj, newObj runtime.Object,
	hooks TemplateUpdateHooks[T, S],
) (admission.Warnings, error) {
	oldT, ok := oldObj.(T)
	if !ok {
		return nil, fmt.Errorf("expected a %s object for the oldObj but got %T", hooks.Kind, oldObj)
	}
	newT, ok := newObj.(T)
	if !ok {
		return nil, fmt.Errorf("expected a %s object for the newObj but got %T", hooks.Kind, newObj)
	}

	specUnchanged := equality.Semantic.DeepEqual(hooks.SpecOf(oldT), hooks.SpecOf(newT))
	if !newT.GetDeletionTimestamp().IsZero() && specUnchanged {
		return nil, nil
	}

	boundWarnings, allErrs := hooks.ValidateNew(newT)
	if len(allErrs) > 0 {
		gk := newT.GetObjectKind().GroupVersionKind().GroupKind()
		if gk.Empty() {
			gk = schema.GroupKind{Group: "openriti.dev", Kind: hooks.Kind}
		}
		return nil, apierrors.NewInvalid(gk, newT.GetName(), allErrs)
	}
	if specUnchanged {
		return boundWarnings, nil
	}

	costWarnings, err := hooks.Checker.CheckUpdate(ctx, hooks.Kind, newT.GetName(),
		func(opts ...cost.Option) (cost.TemplateEstimate, error) {
			return hooks.EstimateOld(oldT, opts...)
		},
		func(opts ...cost.Option) (cost.TemplateEstimate, error) {
			return hooks.EstimateNew(newT, opts...)
		},
	)
	return append(boundWarnings, costWarnings...), err
}
