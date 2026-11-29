// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package helm

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/openchoreo/openchoreo/internal/limits"
)

func TestSchemaDefaults_HelmDrift(t *testing.T) {
	// Require helm binary - fail if missing rather than skipping silently
	helmBin, err := exec.LookPath("helm")
	require.NoError(t, err, "helm binary must be installed and present on PATH for drift tests")

	valuesBytes, err := os.ReadFile("../../install/helm/openchoreo-control-plane/values.yaml")
	require.NoError(t, err)

	var values struct {
		ControllerManager struct {
			Manager struct {
				CELCostLimit       uint64 `yaml:"celCostLimit"`
				CELCostMode        string `yaml:"celCostMode"`
				CELBudgetFactor    uint64 `yaml:"celBudgetFactor"`
				CELForEachLimit    uint64 `yaml:"celForEachLimit"`
				CELPatchLimit      uint64 `yaml:"celPatchLimit"`
				CELListsRangeLimit int64  `yaml:"celListsRangeLimit"`
			} `yaml:"manager"`
		} `yaml:"controllerManager"`
		SchemaDefaults struct {
			Enabled       bool  `yaml:"enabled"`
			MaxItems      int64 `yaml:"maxItems"`
			MaxProperties int64 `yaml:"maxProperties"`
			MaxLength     int64 `yaml:"maxLength"`
		} `yaml:"schemaDefaults"`
	}
	require.NoError(t, yaml.Unmarshal(valuesBytes, &values))

	assert.Equal(t, limits.DefaultCELExpressionLimit, values.ControllerManager.Manager.CELCostLimit, "values.yaml celCostLimit drift")
	assert.Equal(t, "warn", values.ControllerManager.Manager.CELCostMode, "values.yaml celCostMode drift")
	assert.Equal(t, limits.DefaultCELBudgetFactor, values.ControllerManager.Manager.CELBudgetFactor, "values.yaml celBudgetFactor drift")
	assert.Equal(t, limits.DefaultCELForEachLimit, values.ControllerManager.Manager.CELForEachLimit, "values.yaml celForEachLimit drift")
	assert.Equal(t, limits.DefaultCELPatchLimit, values.ControllerManager.Manager.CELPatchLimit, "values.yaml celPatchLimit drift")
	assert.Equal(t, limits.DefaultCELListsRangeLimit, values.ControllerManager.Manager.CELListsRangeLimit, "values.yaml celListsRangeLimit drift")

	expected := limits.DefaultSchemaDefaults()
	assert.Equal(t, expected.Enabled, values.SchemaDefaults.Enabled, "values.yaml schemaDefaults.enabled drift")
	assert.Equal(t, expected.MaxItems, values.SchemaDefaults.MaxItems, "values.yaml schemaDefaults.maxItems drift")
	assert.Equal(t, expected.MaxProperties, values.SchemaDefaults.MaxProperties, "values.yaml schemaDefaults.maxProperties drift")
	assert.Equal(t, expected.MaxLength, values.SchemaDefaults.MaxLength, "values.yaml schemaDefaults.maxLength drift")

	// Render both deployments with schemaDefaults disabled and assert --schema-defaults-enabled=false rendered
	cmdDisabled := exec.Command(helmBin, "template", "test", "../../install/helm/openchoreo-control-plane",
		"-f", "../../test/e2e/k3d/values-cp.yaml",
		"--set", "schemaDefaults.enabled=false",
		"-s", "templates/controller-manager/deployment.yaml",
		"-s", "templates/openchoreo-api/deployment.yaml",
	)
	outDisabled, err := cmdDisabled.CombinedOutput()
	require.NoError(t, err, "helm template failed: %s", string(outDisabled))
	renderedDisabled := string(outDisabled)
	assert.Equal(t, 2, strings.Count(renderedDisabled, "--schema-defaults-enabled=false"),
		"expected --schema-defaults-enabled=false to be rendered on both deployments")

	// Render both deployments with schemaDefaults enabled and assert identical args
	cmd := exec.Command(helmBin, "template", "test", "../../install/helm/openchoreo-control-plane",
		"-f", "../../test/e2e/k3d/values-cp.yaml",
		"--set", "schemaDefaults.enabled=true",
		"-s", "templates/controller-manager/deployment.yaml",
		"-s", "templates/openchoreo-api/deployment.yaml",
	)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "helm template failed: %s", string(out))

	rendered := string(out)
	expectedFlags := []string{
		"--schema-defaults-enabled=true",
		fmt.Sprintf("--schema-defaults-max-items=%d", expected.MaxItems),
		fmt.Sprintf("--schema-defaults-max-properties=%d", expected.MaxProperties),
		fmt.Sprintf("--schema-defaults-max-length=%d", expected.MaxLength),
	}

	for _, flag := range expectedFlags {
		count := strings.Count(rendered, flag)
		assert.Equal(t, 2, count, "expected flag %q to be rendered exactly once per deployment (2 total), got %d", flag, count)
	}
}
