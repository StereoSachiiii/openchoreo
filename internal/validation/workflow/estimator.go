// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

// Package workflow provides CEL environment and cost validation for Workflow resources.
package workflow

import (
	"fmt"

	apiextschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"

	"github.com/openchoreo/openchoreo/api/v1alpha1"
	"github.com/openchoreo/openchoreo/internal/validation/cost"
)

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

	for i, res := range spec.Resources {
		resPath := cost.ItemPath("spec.resources", i, res.ID)
		r.AddExpr(env, resPath+".includeWhen", res.IncludeWhen)
		r.AddTemplate(env, resPath+".template", res.Template)
	}

	return est.Result(), nil
}
