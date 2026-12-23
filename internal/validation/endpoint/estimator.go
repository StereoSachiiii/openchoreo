// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

// Package endpoint provides CEL environment and cost validation for EndpointType resources.
package endpoint

import (
	"encoding/json"
	"fmt"

	"github.com/google/cel-go/cel"
	apiextschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apimachinery/pkg/runtime"
	apiservercel "k8s.io/apiserver/pkg/cel"

	"github.com/openchoreo/openchoreo/api/v1alpha1"
	"github.com/openchoreo/openchoreo/internal/validation/component"
	"github.com/openchoreo/openchoreo/internal/validation/cost"
)

// SchemaOptions provides schema configuration for endpoint CEL environment building.
type SchemaOptions struct {
	ParametersSchema         *apiextschema.Structural
	EnvironmentConfigsSchema *apiextschema.Structural
	ListsRangeLimit          int64
}

// BuildEndpointCELEnv creates a schema-aware CEL environment for endpoint validation.
func BuildEndpointCELEnv(opts SchemaOptions) (*cel.Env, *apiservercel.DeclTypeProvider, map[string]*apiservercel.DeclType, error) {
	return component.BuildEndpointCELEnvWithRoots(component.SchemaOptions{
		ParametersSchema:         opts.ParametersSchema,
		EnvironmentConfigsSchema: opts.EnvironmentConfigsSchema,
		ListsRangeLimit:          opts.ListsRangeLimit,
	})
}

// Estimate calculates the worst-case CEL cost of an EndpointTypeSpec.
func Estimate(
	spec v1alpha1.EndpointTypeSpec,
	paramSchema, envConfigSchema *apiextschema.Structural,
	opts ...cost.Option,
) (cost.TemplateEstimate, error) {
	baseEnv, typeProvider, roots, err := BuildEndpointCELEnv(SchemaOptions{
		ParametersSchema:         paramSchema,
		EnvironmentConfigsSchema: envConfigSchema,
		ListsRangeLimit:          cost.ResolveLimits(opts).ListsRangeLimit,
	})
	if err != nil {
		return cost.TemplateEstimate{}, fmt.Errorf("build endpoint CEL env: %w", err)
	}

	est := cost.NewSpecEstimator(roots, opts...)

	for i, val := range spec.Validations {
		est.AddValidation(baseEnv, cost.ItemPath("spec.validations", i, "")+".rule", val.Rule)
	}

	for _, res := range spec.Resources {
		if err := component.AddResourceTemplate(est, baseEnv, typeProvider, res); err != nil {
			return est.Result(), err
		}
	}

	// URLs are a typed struct, so marshal them to JSON to walk their string fields.
	if spec.URLs != nil {
		if raw, err := json.Marshal(spec.URLs); err == nil {
			est.Resource("urls").AddTemplate(baseEnv, "spec.urls", &runtime.RawExtension{Raw: raw})
		}
	}

	return est.Result(), nil
}
