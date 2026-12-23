// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

// Package project provides CEL environment and cost validation for ProjectType resources.
package project

import (
	"fmt"
	"reflect"

	"github.com/google/cel-go/cel"
	apiextschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	apiservercel "k8s.io/apiserver/pkg/cel"

	"github.com/openchoreo/openchoreo/api/v1alpha1"
	projectpipeline "github.com/openchoreo/openchoreo/internal/pipeline/project"
	"github.com/openchoreo/openchoreo/internal/validation/component"
	"github.com/openchoreo/openchoreo/internal/validation/cost"
	"github.com/openchoreo/openchoreo/internal/validation/decltype"
	"github.com/openchoreo/openchoreo/internal/validation/schemautil"
)

var projectSchemaBasedFields = map[string]bool{
	"parameters":         true,
	"environmentConfigs": true,
}

var projectContextFields = decltype.ExtractFields(
	reflect.TypeFor[projectpipeline.BaseContext](),
	projectSchemaBasedFields,
)

// SchemaOptions provides schema configuration for ProjectType CEL environment building.
type SchemaOptions struct {
	ParametersSchema         *apiextschema.Structural
	EnvironmentConfigsSchema *apiextschema.Structural
	ListsRangeLimit          int64
}

// BuildProjectCELEnv creates a schema-aware CEL environment for ProjectType and ClusterProjectType validation.
func BuildProjectCELEnv(opts SchemaOptions) (*cel.Env, *apiservercel.DeclTypeProvider, map[string]*apiservercel.DeclType, error) {
	baseEnv, err := schemautil.BaseCELEnv(opts.ListsRangeLimit)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("create base project CEL env: %w", err)
	}

	return schemautil.BuildCELEnv(schemautil.EnvSpec{
		BaseEnv: baseEnv,
		Schemas: []schemautil.NamedSchema{
			{Name: "parameters", Schema: opts.ParametersSchema, TypeName: "Parameters"},
			{Name: "environmentConfigs", Schema: opts.EnvironmentConfigsSchema, TypeName: "EnvironmentConfigs"},
		},
		ContextFields: projectContextFields,
	})
}

// Estimate calculates the worst-case CEL cost of a ProjectTypeSpec.
func Estimate(
	spec v1alpha1.ProjectTypeSpec,
	paramSchema, envConfigSchema *apiextschema.Structural,
	opts ...cost.Option,
) (cost.TemplateEstimate, error) {
	baseEnv, typeProvider, roots, err := BuildProjectCELEnv(SchemaOptions{
		ParametersSchema:         paramSchema,
		EnvironmentConfigsSchema: envConfigSchema,
		ListsRangeLimit:          cost.ResolveLimits(opts).ListsRangeLimit,
	})
	if err != nil {
		return cost.TemplateEstimate{}, fmt.Errorf("build project CEL env: %w", err)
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

	return est.Result(), nil
}
