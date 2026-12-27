// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package workflow

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/cel-go/cel"
	apiextschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"

	"github.com/openriti-platform/openriti/api/v1alpha1"
	"github.com/openriti-platform/openriti/internal/template"
)

// ValidateWorkflowCEL parses and type-checks all CEL expressions in a Workflow or ClusterWorkflow:
//   - spec.runTemplate (against the full workflow CEL environment, including externalRefs)
//   - spec.externalRefs[].name (against the preliminary environment, excluding externalRefs)
//   - spec.resources[].includeWhen (boolean expression wrapped in ${...}) and spec.resources[].template
func ValidateWorkflowCEL(
	runTemplate *runtime.RawExtension,
	resources []v1alpha1.WorkflowResource,
	externalRefs []v1alpha1.ExternalRef,
	paramSchema *apiextschema.Structural,
	basePath *field.Path,
) field.ErrorList {
	allErrs := field.ErrorList{}

	schemaOpts := SchemaOptions{ParametersSchema: paramSchema}
	fullEnv, _, _, err := BuildWorkflowCELEnv(schemaOpts)
	if err != nil {
		allErrs = append(allErrs, field.InternalError(basePath, fmt.Errorf("failed to build workflow CEL env: %w", err)))
		return allErrs
	}

	if runTemplate != nil && len(runTemplate.Raw) > 0 {
		allErrs = append(allErrs, validateWorkflowTemplateBody(*runTemplate, fullEnv, basePath.Child("runTemplate"))...)
	}

	if len(externalRefs) > 0 {
		prelimEnv, _, _, err := BuildWorkflowPreliminaryCELEnv(schemaOpts)
		if err != nil {
			allErrs = append(allErrs, field.InternalError(basePath.Child("externalRefs"), fmt.Errorf("failed to build preliminary workflow CEL env: %w", err)))
			return allErrs
		}
		for i, ref := range externalRefs {
			if ref.Name != "" {
				allErrs = append(allErrs, validateWorkflowStringTemplated(ref.Name, prelimEnv, basePath.Child("externalRefs").Index(i).Child("name"), "externalRef name")...)
			}
		}
	}

	for i, res := range resources {
		resPath := basePath.Child("resources").Index(i)
		if res.IncludeWhen != "" {
			allErrs = append(allErrs, validateWorkflowBooleanExpr(res.IncludeWhen, fullEnv, resPath.Child("includeWhen"))...)
		}
		if res.Template != nil && len(res.Template.Raw) > 0 {
			allErrs = append(allErrs, validateWorkflowTemplateBody(*res.Template, fullEnv, resPath.Child("template"))...)
		}
	}

	return allErrs
}

func validateWorkflowTemplateBody(body runtime.RawExtension, env *cel.Env, basePath *field.Path) field.ErrorList {
	var data any
	if err := json.Unmarshal(body.Raw, &data); err != nil {
		// Structure validation already reports malformed JSON; avoid crashing here.
		return nil
	}
	return walkAndValidateWorkflowCEL(data, basePath, env)
}

func walkAndValidateWorkflowCEL(data any, path *field.Path, env *cel.Env) field.ErrorList {
	var errs field.ErrorList
	switch v := data.(type) {
	case string:
		expressions, err := template.FindCELExpressions(v)
		if err != nil {
			return append(errs, field.Invalid(path, v, fmt.Sprintf("failed to parse CEL expressions: %v", err)))
		}
		for _, expr := range expressions {
			if err := checkWorkflowExpr(expr.InnerExpr, env); err != nil {
				errs = append(errs, field.Invalid(path, v, fmt.Sprintf("invalid CEL expression '%s': %v", expr.InnerExpr, err)))
			}
		}
	case map[string]any:
		for key, val := range v {
			if strings.Contains(key, "${") {
				errs = append(errs, validateWorkflowStringTemplated(key, env, path.Key(key), "dynamic map key")...)
			}
			errs = append(errs, walkAndValidateWorkflowCEL(val, path.Key(key), env)...)
		}
	case []any:
		for i, item := range v {
			errs = append(errs, walkAndValidateWorkflowCEL(item, path.Index(i), env)...)
		}
	}
	return errs
}

func validateWorkflowStringTemplated(raw string, env *cel.Env, path *field.Path, label string) field.ErrorList {
	expressions, err := template.FindCELExpressions(raw)
	if err != nil {
		return field.ErrorList{field.Invalid(path, raw, fmt.Sprintf("invalid CEL in %s: %v", label, err))}
	}
	trimmed := strings.TrimSpace(raw)
	isStandalone := len(expressions) == 1 && expressions[0].FullExpr == trimmed
	var errs field.ErrorList
	for _, expr := range expressions {
		checked, err := checkWorkflowExprChecked(expr.InnerExpr, env)
		if err != nil {
			errs = append(errs, field.Invalid(path, raw, fmt.Sprintf("invalid CEL in %s '%s': %v", label, expr.InnerExpr, err)))
			continue
		}
		if isStandalone {
			outType := checked.OutputType()
			if !outType.IsExactType(cel.StringType) && outType != cel.DynType {
				errs = append(errs, field.Invalid(path, raw, fmt.Sprintf("%s must evaluate to string, got %s", label, outType)))
			}
		}
	}
	return errs
}

func checkWorkflowExpr(expr string, env *cel.Env) error {
	_, err := checkWorkflowExprChecked(expr, env)
	return err
}

func checkWorkflowExprChecked(expr string, env *cel.Env) (*cel.Ast, error) {
	parsed, issues := env.Parse(expr)
	if issues != nil && issues.Err() != nil {
		return nil, fmt.Errorf("parse error: %w", issues.Err())
	}
	checked, issues := env.Check(parsed)
	if issues != nil && issues.Err() != nil {
		return nil, fmt.Errorf("type check error: %w", issues.Err())
	}
	return checked, nil
}

func validateWorkflowBooleanExpr(raw string, env *cel.Env, path *field.Path) field.ErrorList {
	trimmed := strings.TrimSpace(raw)
	matches, err := template.FindCELExpressions(trimmed)
	if err != nil || len(matches) != 1 || matches[0].FullExpr != trimmed {
		return field.ErrorList{field.Invalid(path, raw, "includeWhen must be wrapped in ${...}")}
	}

	parsed, issues := env.Parse(matches[0].InnerExpr)
	if issues != nil && issues.Err() != nil {
		return field.ErrorList{field.Invalid(path, raw, fmt.Sprintf("includeWhen parse error: %v", issues.Err()))}
	}
	checked, issues := env.Check(parsed)
	if issues != nil && issues.Err() != nil {
		return field.ErrorList{field.Invalid(path, raw, fmt.Sprintf("includeWhen type check error: %v", issues.Err()))}
	}
	outputType := checked.OutputType()
	if !outputType.IsExactType(cel.BoolType) && outputType != cel.DynType {
		return field.ErrorList{field.Invalid(path, raw, fmt.Sprintf("includeWhen must return boolean, got %s", outputType))}
	}
	return nil
}
