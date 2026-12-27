// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

func TestIsPermanentAdmissionRejection(t *testing.T) {
	gk := schema.GroupKind{Group: "openriti.dev", Kind: "ComponentRelease"}
	gr := schema.GroupResource{Group: "openriti.dev", Resource: "componentreleases"}

	webhook403 := &apierrors.StatusError{
		ErrStatus: metav1.Status{
			Status:  metav1.StatusFailure,
			Reason:  metav1.StatusReasonForbidden,
			Message: `admission webhook "vcomponentrelease-v1alpha1.kb.io" denied the request: ComponentRelease.openriti.dev "cr-1" is invalid: spec.componentProfile.parameters: Invalid value: tags: must have at most 2 items`,
		},
	}

	assert.False(t, IsPermanentAdmissionRejection(nil))
	assert.True(t, IsPermanentAdmissionRejection(apierrors.NewInvalid(gk, "cr-1", field.ErrorList{field.Invalid(field.NewPath("spec"), "x", "bad")})))
	assert.True(t, IsPermanentAdmissionRejection(apierrors.NewBadRequest("malformed JSON")))
	assert.True(t, IsPermanentAdmissionRejection(webhook403))
	assert.True(t, IsPermanentAdmissionRejection(fmt.Errorf("create release failed: %w", webhook403)))

	// Plain RBAC 403 and transient errors must NOT be classified as permanent admission rejections.
	assert.False(t, IsPermanentAdmissionRejection(apierrors.NewForbidden(gr, "cr-1", errors.New("User cannot create resource"))))
	assert.False(t, IsPermanentAdmissionRejection(apierrors.NewInternalError(errors.New("apiserver unavailable"))))
	assert.False(t, IsPermanentAdmissionRejection(apierrors.NewConflict(gr, "cr-1", errors.New("conflict"))))
	assert.False(t, IsPermanentAdmissionRejection(apierrors.NewTooManyRequests("throttled", 1)))
}
