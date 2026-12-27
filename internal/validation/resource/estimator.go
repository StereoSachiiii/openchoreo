// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package resource

import (
	"fmt"

	apiextschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"

	"github.com/openriti-platform/openriti/api/v1alpha1"
	"github.com/openriti-platform/openriti/internal/validation/cost"
)

// Estimate calculates the worst-case CEL cost of a ResourceTypeSpec.
func Estimate(
	spec v1alpha1.ResourceTypeSpec,
	paramSchema, envConfigSchema *apiextschema.Structural,
	opts ...cost.Option,
) (cost.TemplateEstimate, error) {
	baseEnv, _, roots, err := BuildResourceCELEnvWithRoots(SchemaOptions{
		ParametersSchema:         paramSchema,
		EnvironmentConfigsSchema: envConfigSchema,
		ListsRangeLimit:          cost.ResolveLimits(opts).ListsRangeLimit,
	})
	if err != nil {
		return cost.TemplateEstimate{}, fmt.Errorf("build base CEL env: %w", err)
	}

	appliedEnv, _, appliedRoots, err := ExtendEnvWithAppliedWithRoots(baseEnv, roots, max(int64(len(spec.Resources)), 1))
	if err != nil {
		return cost.TemplateEstimate{}, fmt.Errorf("extend CEL env with applied: %w", err)
	}

	est := cost.NewSpecEstimator(appliedRoots, opts...)
	r := est.SyntheticResource("resource")

	for i, res := range spec.Resources {
		resPath := cost.ItemPath("resources", i, res.ID)
		r.AddExpr(baseEnv, resPath+".includeWhen", res.IncludeWhen)
		r.AddExpr(appliedEnv, resPath+".readyWhen", res.ReadyWhen)
		r.AddTemplate(baseEnv, resPath+".template", res.Template)
	}

	for i, out := range spec.Outputs {
		outPath := cost.ItemPath("outputs", i, out.Name)
		r.AddTemplatedString(appliedEnv, outPath+".value", out.Value)
		if ref := out.SecretKeyRef; ref != nil {
			r.AddTemplatedString(appliedEnv, outPath+".secretKeyRef.name", ref.Name)
			r.AddTemplatedString(appliedEnv, outPath+".secretKeyRef.key", ref.Key)
		}
		if ref := out.ConfigMapKeyRef; ref != nil {
			r.AddTemplatedString(appliedEnv, outPath+".configMapKeyRef.name", ref.Name)
			r.AddTemplatedString(appliedEnv, outPath+".configMapKeyRef.key", ref.Key)
		}
	}

	return est.Result(), nil
}
