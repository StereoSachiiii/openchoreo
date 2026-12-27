// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

// Package endpoint provides CEL environment and cost validation for EndpointType resources.
package endpoint

import (
	"fmt"

	"github.com/google/cel-go/cel"
	apiextschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	apiservercel "k8s.io/apiserver/pkg/cel"

	"github.com/openriti-platform/openriti/api/v1alpha1"
	"github.com/openriti-platform/openriti/internal/validation/component"
	"github.com/openriti-platform/openriti/internal/validation/cost"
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

	if spec.URLs != nil {
		addEndpointURLs(est, baseEnv, spec.URLs)
	}

	return est.Result(), nil
}

func addEndpointURLs(est *cost.SpecEstimator, baseEnv *cel.Env, urls *v1alpha1.EndpointTypeURLs) {
	r := est.SyntheticResource("spec.urls")
	for _, entry := range []struct {
		name string
		tmpl *v1alpha1.EndpointURLTemplate
	}{
		{"project", urls.Project},
		{"namespace", urls.Namespace},
		{"internal", urls.Internal},
		{"external", urls.External},
	} {
		if entry.tmpl == nil {
			continue
		}
		base := "spec.urls." + entry.name
		r.AddWhen(baseEnv, base+".includeWhen", entry.tmpl.IncludeWhen)
		r.AddTemplatedString(baseEnv, base+".scheme", entry.tmpl.Scheme)
		r.AddTemplatedString(baseEnv, base+".host", entry.tmpl.Host)
		r.AddTemplatedString(baseEnv, base+".port", entry.tmpl.Port)
		r.AddTemplatedString(baseEnv, base+".path", entry.tmpl.Path)
		if sec := entry.tmpl.Security; sec != nil {
			r.AddTemplatedString(baseEnv, base+".security.scheme", sec.Scheme)
			if apiKey := sec.APIKey; apiKey != nil {
				r.AddTemplatedString(baseEnv, base+".security.apiKey.in", apiKey.In)
				r.AddTemplatedString(baseEnv, base+".security.apiKey.name", apiKey.Name)
			}
		}
	}
}
