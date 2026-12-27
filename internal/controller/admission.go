// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"errors"
	"regexp"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

// admissionWebhookDeniedPrefixRegex matches kube-apiserver validating webhook denial messages.
var admissionWebhookDeniedPrefixRegex = regexp.MustCompile(`^admission webhook "[^"]+" denied the request:\s*`)

// IsPermanentAdmissionRejection reports whether err is a permanent API validation or
// validating-admission-webhook denial (422 Invalid, 400 BadRequest, or a 403 Forbidden
// emitted by a validating webhook) that should not be retried with exponential backoff.
// Plain RBAC 403 Forbidden errors return false so controllers keep retrying while RBAC converges.
func IsPermanentAdmissionRejection(err error) bool {
	if err == nil {
		return false
	}
	if apierrors.IsInvalid(err) || apierrors.IsBadRequest(err) {
		return true
	}
	if apierrors.IsForbidden(err) {
		var statusErr *apierrors.StatusError
		if errors.As(err, &statusErr) {
			return admissionWebhookDeniedPrefixRegex.MatchString(strings.TrimSpace(statusErr.ErrStatus.Message))
		}
	}
	return false
}
