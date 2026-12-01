// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package decltype

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestActiveWorkloadCRDBounds(t *testing.T) {
	b := ActiveWorkloadCRDBounds()
	assert.Positive(t, b.ImageLength)
	assert.Positive(t, b.Commands)
	assert.Positive(t, b.Args)
	assert.Positive(t, b.EnvVars)
	assert.Positive(t, b.FileVars)
	assert.Positive(t, b.Endpoints)
	assert.Positive(t, b.Visibilities)
	assert.Positive(t, b.EndpointDependencies)
	assert.Positive(t, b.ResourceDependencies)
}
