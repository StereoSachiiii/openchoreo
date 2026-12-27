// Copyright 2026 The OpenRiti Authors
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

	// Render both deployments with default values and assert 0 --cel- and 0 --schema-defaults- flags
	// (all CEL limit and schemaDefaults chart values default to null so Go built-ins / env vars apply).
	cmdDefault := exec.Command(helmBin, "template", "test", "../../install/helm/openriti-control-plane",
		"-f", "../../test/e2e/k3d/values-cp.yaml",
		"-s", "templates/controller-manager/deployment.yaml",
		"-s", "templates/openriti-api/deployment.yaml",
	)
	outDefault, err := cmdDefault.CombinedOutput()
	require.NoError(t, err, "helm template failed: %s", string(outDefault))
	renderedDefault := string(outDefault)
	assert.Equal(t, 0, strings.Count(renderedDefault, "--cel-"),
		"expected 0 --cel- flags by default when all cel* chart values are null")
	assert.Equal(t, 0, strings.Count(renderedDefault, "--schema-defaults-"),
		"expected 0 --schema-defaults- flags by default")

	// Render both deployments with explicit schemaDefaults and celForEachItemLimit overrides
	cmd := exec.Command(helmBin, "template", "test", "../../install/helm/openriti-control-plane",
		"-f", "../../test/e2e/k3d/values-cp.yaml",
		"--set", "schemaDefaults.enabled=true",
		"--set", "schemaDefaults.maxItems=200",
		"--set", "controllerManager.manager.celForEachItemLimit=250",
		"-s", "templates/controller-manager/deployment.yaml",
		"-s", "templates/openriti-api/deployment.yaml",
	)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "helm template failed: %s", string(out))

	rendered := string(out)
	for _, flag := range []string{"--schema-defaults-enabled=true", "--schema-defaults-max-items=200"} {
		count := strings.Count(rendered, flag)
		assert.Equal(t, 2, count, "expected flag %q to be rendered once per deployment (2 total), got %d", flag, count)
	}
	assert.Equal(t, 1, strings.Count(rendered, "--cel-foreach-item-limit=250"),
		"expected --cel-foreach-item-limit=250 on controller-manager deployment")
	assert.Equal(t, 0, strings.Count(rendered, "--schema-defaults-max-properties"),
		"expected unset maxProperties to be omitted")
	assert.Equal(t, 0, strings.Count(rendered, "--schema-defaults-max-length"),
		"expected unset maxLength to be omitted")
}
