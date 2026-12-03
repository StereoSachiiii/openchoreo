// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

// Package workflow provides CEL environment and cost validation for Workflow resources.
package workflow

import (
	"fmt"
	"reflect"

	"github.com/google/cel-go/cel"
	apiextschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	apiservercel "k8s.io/apiserver/pkg/cel"

	"github.com/openchoreo/openchoreo/api/v1alpha1"
	"github.com/openchoreo/openchoreo/internal/limits"
	workflowpipeline "github.com/openchoreo/openchoreo/internal/pipeline/workflow"
	"github.com/openchoreo/openchoreo/internal/template"
	"github.com/openchoreo/openchoreo/internal/validation/cost"
	"github.com/openchoreo/openchoreo/internal/validation/decltype"
	"github.com/openchoreo/openchoreo/internal/validation/schemautil"
)

var workflowSchemaBasedFields = map[string]bool{
	"parameters": true,
}

var workflowContextFields = decltype.ExtractFields(
	reflect.TypeFor[workflowpipeline.WorkflowCELContext](),
	workflowSchemaBasedFields,
)

// SchemaOptions provides schema configuration for workflow CEL environment building.
type SchemaOptions struct {
	ParametersSchema *apiextschema.Structural
}

// BuildWorkflowCELEnv creates a schema-aware CEL environment for Workflow and ClusterWorkflow validation.
func BuildWorkflowCELEnv(opts SchemaOptions) (*cel.Env, *apiservercel.DeclTypeProvider, map[string]*apiservercel.DeclType, error) {
	baseEnv, err := cel.NewEnv(append(template.BaseCELExtensions(limits.CELExecutionLimits{}), cost.EnvOptions())...)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("create base workflow CEL env: %w", err)
	}

	return schemautil.BuildCELEnv(schemautil.EnvSpec{
		BaseEnv: baseEnv,
		Schemas: []schemautil.NamedSchema{
			{Name: "parameters", Schema: opts.ParametersSchema, TypeName: "Parameters"},
		},
		ContextFields: workflowContextFields,
	})
}

// Estimate estimates the total CEL cost across runTemplate and resources in WorkflowSpec.
func Estimate(
	spec v1alpha1.WorkflowSpec,
	paramSchema *apiextschema.Structural,
	opts ...cost.Option,
) (cost.TemplateEstimate, error) {
	env, _, roots, err := BuildWorkflowCELEnv(SchemaOptions{
		ParametersSchema: paramSchema,
	})
	if err != nil {
		return cost.TemplateEstimate{}, fmt.Errorf("build workflow CEL env: %w", err)
	}

	est := cost.NewSpecEstimator(roots, opts...)
	r := est.Resource("workflow")

	r.AddTemplate(env, "spec.runTemplate", spec.RunTemplate)

	for i, ref := range spec.ExternalRefs {
		r.AddTemplatedString(env, cost.ItemPath("spec.externalRefs", i, ref.ID)+".name", ref.Name)
	}

	for i, res := range spec.Resources {
		resPath := cost.ItemPath("spec.resources", i, res.ID)
		r.AddExpr(env, resPath+".includeWhen", res.IncludeWhen)
		r.AddTemplate(env, resPath+".template", res.Template)
	}

	return est.Result(), nil
}
