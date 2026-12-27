// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

// Package workflow provides CEL environment and cost validation for Workflow resources.
package workflow

import (
	"fmt"
	"reflect"

	"github.com/google/cel-go/cel"
	apiextschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	apiservercel "k8s.io/apiserver/pkg/cel"

	"github.com/openriti-platform/openriti/api/v1alpha1"
	workflowpipeline "github.com/openriti-platform/openriti/internal/pipeline/workflow"
	"github.com/openriti-platform/openriti/internal/validation/cost"
	"github.com/openriti-platform/openriti/internal/validation/decltype"
	"github.com/openriti-platform/openriti/internal/validation/schemautil"
)

var workflowSchemaBasedFields = map[string]bool{
	"parameters": true,
}

var workflowContextFields = decltype.ExtractFields(
	reflect.TypeFor[workflowpipeline.WorkflowCELContext](),
	workflowSchemaBasedFields,
)

var workflowPreliminaryContextFields = decltype.ExtractFields(
	reflect.TypeFor[workflowpipeline.WorkflowCELContext](),
	map[string]bool{
		"parameters":   true,
		"externalRefs": true,
	},
)

// SchemaOptions provides schema configuration for workflow CEL environment building.
type SchemaOptions struct {
	ParametersSchema *apiextschema.Structural
	ListsRangeLimit  int64
}

// BuildWorkflowCELEnv creates a schema-aware CEL environment for Workflow and ClusterWorkflow validation.
func BuildWorkflowCELEnv(opts SchemaOptions) (*cel.Env, *apiservercel.DeclTypeProvider, map[string]*apiservercel.DeclType, error) {
	return buildWorkflowEnv(workflowContextFields, opts)
}

// BuildWorkflowPreliminaryCELEnv creates a schema-aware CEL environment for evaluating
// spec.externalRefs[].name before externalRefs have been resolved (excluding externalRefs).
func BuildWorkflowPreliminaryCELEnv(opts SchemaOptions) (*cel.Env, *apiservercel.DeclTypeProvider, map[string]*apiservercel.DeclType, error) {
	return buildWorkflowEnv(workflowPreliminaryContextFields, opts)
}

func buildWorkflowEnv(contextFields []decltype.FieldInfo, opts SchemaOptions) (*cel.Env, *apiservercel.DeclTypeProvider, map[string]*apiservercel.DeclType, error) {
	baseEnv, err := schemautil.BaseCELEnv(opts.ListsRangeLimit)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("create base workflow CEL env: %w", err)
	}

	return schemautil.BuildCELEnv(schemautil.EnvSpec{
		BaseEnv: baseEnv,
		Schemas: []schemautil.NamedSchema{
			{Name: "parameters", Schema: opts.ParametersSchema, TypeName: "Parameters"},
		},
		ContextFields: contextFields,
	})
}

// Estimate estimates the total CEL cost across runTemplate and resources in WorkflowSpec.
func Estimate(
	spec v1alpha1.WorkflowSpec,
	paramSchema *apiextschema.Structural,
	opts ...cost.Option,
) (cost.TemplateEstimate, error) {
	schemaOpts := SchemaOptions{
		ParametersSchema: paramSchema,
		ListsRangeLimit:  cost.ResolveLimits(opts).ListsRangeLimit,
	}
	env, _, roots, err := BuildWorkflowCELEnv(schemaOpts)
	if err != nil {
		return cost.TemplateEstimate{}, fmt.Errorf("build workflow CEL env: %w", err)
	}
	if extRefDT, ok := roots["externalRefs"]; ok && extRefDT != nil && extRefDT.IsMap() {
		roots["externalRefs"] = apiservercel.NewMapType(extRefDT.KeyType, extRefDT.ElemType, max(int64(len(spec.ExternalRefs)), 1))
	}

	est := cost.NewSpecEstimator(roots, opts...)
	r := est.SyntheticResource("workflow")

	r.AddTemplate(env, "spec.runTemplate", spec.RunTemplate)

	if len(spec.ExternalRefs) > 0 {
		prelimEnv, _, _, err := BuildWorkflowPreliminaryCELEnv(schemaOpts)
		if err != nil {
			return cost.TemplateEstimate{}, fmt.Errorf("build preliminary workflow CEL env: %w", err)
		}
		for i, ref := range spec.ExternalRefs {
			r.AddTemplatedString(prelimEnv, cost.ItemPath("spec.externalRefs", i, ref.ID)+".name", ref.Name)
		}
	}

	for i, res := range spec.Resources {
		resPath := cost.ItemPath("spec.resources", i, res.ID)
		r.AddExpr(env, resPath+".includeWhen", res.IncludeWhen)
		r.AddTemplate(env, resPath+".template", res.Template)
	}

	return est.Result(), nil
}
