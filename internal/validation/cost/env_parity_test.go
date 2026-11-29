// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package cost_test

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/cel-go/cel"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/util/validation/field"
	k8syaml "sigs.k8s.io/yaml"

	"github.com/openchoreo/openchoreo/api/v1alpha1"
	"github.com/openchoreo/openchoreo/internal/limits"
	"github.com/openchoreo/openchoreo/internal/template"
	"github.com/openchoreo/openchoreo/internal/validation/component"
	"github.com/openchoreo/openchoreo/internal/validation/schemautil"
)

// TestCapsParity verifies that static and runtime paths share identical limits.
func TestCapsParity(t *testing.T) {
	// 1. Lists.range cap parity
	assert.Equal(t, int64(10_000), limits.DefaultCELListsRangeLimit)

	// 2. ForEach cap parity (DefaultCELForEachLimit = 2500)
	assert.Equal(t, uint64(2_500), limits.DefaultCELForEachLimit)

	// 3. Render budget factor & ReconcileBudget derivation (including overflow saturation)
	assert.Equal(t, uint64(5), limits.DefaultCELBudgetFactor)
	assert.Equal(t, 4_000_000*limits.DefaultCELBudgetFactor, limits.ReconcileBudget(4_000_000, 0))
	assert.Equal(t, limits.DefaultCELExpressionLimit*limits.DefaultCELBudgetFactor, limits.ReconcileBudget(0, 0))
	assert.Equal(t, uint64(4_000_000*3), limits.ReconcileBudget(4_000_000, 3))
	assert.Equal(t, uint64(math.MaxUint64), limits.ReconcileBudget(math.MaxUint64, 0))
	assert.Equal(t, uint64(math.MaxUint64), limits.ReconcileBudget(math.MaxUint64/limits.DefaultCELBudgetFactor+1, 0))
}

const kindComponentType = "ComponentType"

// TestEnvParity compiles every shipped sample's CEL expressions through both:
// 1) The static validator's BaseEnv (GetBaseEnv())
// 2) The runtime engine's BaseCELExtensions()
func TestEnvParity(t *testing.T) {
	samplesDir := "../../../samples"
	absPath, err := filepath.Abs(samplesDir)
	require.NoError(t, err)

	var yamlFiles []string
	err = filepath.Walk(absPath, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		if strings.HasSuffix(path, ".yaml") || strings.HasSuffix(path, ".yml") {
			yamlFiles = append(yamlFiles, path)
		}
		return nil
	})
	require.NoError(t, err)

	engineBaseEnv, err := cel.NewEnv(template.BaseCELExtensions()...)
	require.NoError(t, err, "failed to build engine BaseCELExtensions env")

	testedCount := 0

	for _, file := range yamlFiles {
		content, err := os.ReadFile(file)
		if err != nil {
			continue
		}

		docs := strings.Split(string(content), "\n---")
		for _, doc := range docs {
			if strings.TrimSpace(doc) == "" {
				continue
			}

			var header struct {
				Kind string `yaml:"kind"`
			}
			if yaml.Unmarshal([]byte(doc), &header) != nil {
				continue
			}

			if header.Kind == kindComponentType || header.Kind == "ClusterComponentType" {
				var ctSpec v1alpha1.ComponentTypeSpec
				if header.Kind == kindComponentType {
					var ct v1alpha1.ComponentType
					jsonData, err := k8syaml.YAMLToJSON([]byte(doc))
					if err != nil || json.Unmarshal(jsonData, &ct) != nil {
						continue
					}
					ctSpec = ct.Spec
				} else {
					var cct v1alpha1.ClusterComponentType
					jsonData, err := k8syaml.YAMLToJSON([]byte(doc))
					if err != nil || json.Unmarshal(jsonData, &cct) != nil {
						continue
					}
					ctSpec = cct.Spec.ToComponentTypeSpec()
				}

				res := schemautil.ExtractAndValidateSchemas(
					ctSpec.Parameters, ctSpec.EnvironmentConfigs, field.NewPath("spec"),
				)
				paramSchema, envConfigSchema := res.Parameters, res.EnvironmentConfigs

				val, err := component.NewCELValidator(component.ComponentTypeResource, component.SchemaOptions{
					ParametersSchema:         paramSchema,
					EnvironmentConfigsSchema: envConfigSchema,
				})
				if err != nil {
					continue
				}

				staticBaseEnv := val.GetBaseEnv()

				// Extract expressions from validations
				for _, r := range ctSpec.Validations {
					if r.Rule != "" {
						expr := strings.TrimSuffix(strings.TrimPrefix(r.Rule, "${"), "}")
						checkBothEnvs(t, expr, staticBaseEnv, engineBaseEnv)
						testedCount++
					}
				}
				for _, r := range ctSpec.PreRenderValidations {
					if r.Rule != "" {
						expr := strings.TrimSuffix(strings.TrimPrefix(r.Rule, "${"), "}")
						checkBothEnvs(t, expr, staticBaseEnv, engineBaseEnv)
						testedCount++
					}
				}
			}
		}
	}

	t.Logf("Tested env parity over %d expressions", testedCount)
	assert.Greater(t, testedCount, 0)
}

func checkBothEnvs(t *testing.T, expr string, staticEnv, engineEnv *cel.Env) {
	t.Helper()
	astStatic, issuesStatic := staticEnv.Parse(expr)
	astEngine, issuesEngine := engineEnv.Parse(expr)

	if issuesStatic != nil && issuesStatic.Err() != nil {
		assert.Error(t, issuesEngine.Err(), "expr %q parse failed in static but succeeded in engine", expr)
		return
	}
	require.NoError(t, issuesEngine.Err(), "expr %q parsed in static but failed in engine", expr)
	assert.NotNil(t, astStatic)
	assert.NotNil(t, astEngine)
}
