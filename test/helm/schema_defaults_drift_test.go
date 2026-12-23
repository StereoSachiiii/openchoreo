// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package helm

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSchemaDefaults_HelmDrift(t *testing.T) {
	// Require helm binary - fail if missing rather than skipping silently
	helmBin, err := exec.LookPath("helm")
	require.NoError(t, err, "helm binary must be installed and present on PATH for drift tests")

	// Render both deployments with default values and assert only upstream --cel-cost-limit=2000000 and 0 --schema-defaults- flags
	cmdDefault := exec.Command(helmBin, "template", "test", "../../install/helm/openchoreo-control-plane",
		"-f", "../../test/e2e/k3d/values-cp.yaml",
		"-s", "templates/controller-manager/deployment.yaml",
		"-s", "templates/openchoreo-api/deployment.yaml",
	)
	outDefault, err := cmdDefault.CombinedOutput()
	require.NoError(t, err, "helm template failed: %s", string(outDefault))
	renderedDefault := string(outDefault)
	assert.Equal(t, 1, strings.Count(renderedDefault, "--cel-"),
		"expected only upstream default --cel-cost-limit=2000000 flag by default")
	assert.Contains(t, renderedDefault, "--cel-cost-limit=2000000")
	assert.Equal(t, 0, strings.Count(renderedDefault, "--schema-defaults-"),
		"expected 0 --schema-defaults- flags by default")

	// Render both deployments with schemaDefaults.enabled=true and maxItems=200
	cmd := exec.Command(helmBin, "template", "test", "../../install/helm/openchoreo-control-plane",
		"-f", "../../test/e2e/k3d/values-cp.yaml",
		"--set", "schemaDefaults.enabled=true",
		"--set", "schemaDefaults.maxItems=200",
		"-s", "templates/controller-manager/deployment.yaml",
		"-s", "templates/openchoreo-api/deployment.yaml",
	)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "helm template failed: %s", string(out))

	rendered := string(out)
	for _, flag := range []string{"--schema-defaults-enabled=true", "--schema-defaults-max-items=200"} {
		count := strings.Count(rendered, flag)
		assert.Equal(t, 2, count, "expected flag %q to be rendered once per deployment (2 total), got %d", flag, count)
	}
	assert.Equal(t, 0, strings.Count(rendered, "--schema-defaults-max-properties"),
		"expected unset maxProperties to be omitted")
	assert.Equal(t, 0, strings.Count(rendered, "--schema-defaults-max-length"),
		"expected unset maxLength to be omitted")
}
