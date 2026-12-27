// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

// Package component provides CEL validation and cost estimation for ComponentType, Trait, and related templates.
package component

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"

	"github.com/google/cel-go/cel"
	apiextschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apimachinery/pkg/runtime"
	apiservercel "k8s.io/apiserver/pkg/cel"

	"github.com/openriti-platform/openriti/api/v1alpha1"
	"github.com/openriti-platform/openriti/internal/validation/cost"
)

type resExpansion struct {
	kind  string // empty if dynamic or unknown
	bound uint64
}

func computeTargetMatchBound(expansions []resExpansion, targetKind string) uint64 {
	var matchBound uint64
	for _, re := range expansions {
		if targetKind == "" || re.kind == "" || re.kind == targetKind {
			if matchBound > math.MaxUint64-re.bound {
				matchBound = math.MaxUint64
			} else {
				matchBound += re.bound
			}
		}
	}
	if matchBound == 0 {
		return 1
	}
	return matchBound
}

func satMulUint64(a, b uint64) uint64 {
	if a == 0 || b == 0 {
		return 0
	}
	if a > math.MaxUint64/b {
		return math.MaxUint64
	}
	return a * b
}

// EstimateComponentType evaluates worst-case CEL cost for a ComponentTypeSpec.
func EstimateComponentType(
	spec v1alpha1.ComponentTypeSpec,
	paramSchema, envConfigSchema *apiextschema.Structural,
	opts ...cost.Option,
) (cost.TemplateEstimate, error) {
	baseEnv, typeProvider, roots, err := BuildComponentCELEnvWithRoots(SchemaOptions{
		ParametersSchema:         paramSchema,
		EnvironmentConfigsSchema: envConfigSchema,
		ListsRangeLimit:          cost.ResolveLimits(opts).ListsRangeLimit,
	})
	if err != nil {
		return cost.TemplateEstimate{}, fmt.Errorf("build component CEL env: %w", err)
	}

	est := cost.NewSpecEstimator(roots, opts...)

	// Validations and PreRenderValidations
	//nolint:staticcheck // SA1019: spec.Validations retained for backward compatibility
	for i, v := range spec.Validations {
		est.AddValidation(baseEnv, cost.ItemPath("validations", i, "")+".rule", v.Rule)
	}
	for i, v := range spec.PreRenderValidations {
		est.AddValidation(baseEnv, cost.ItemPath("preRenderValidations", i, "")+".rule", v.Rule)
	}

	// Resources — track worst-case expansion count per kind so PostRenderValidations
	// scale by the number of rendered resources they can match.
	resExpansions := make([]resExpansion, 0, len(spec.Resources))
	for _, res := range spec.Resources {
		bound, err := addResourceTemplateWithBound(est, baseEnv, typeProvider, res)
		if err != nil {
			return est.Result(), err
		}
		resExpansions = append(resExpansions, resExpansion{
			kind:  extractStaticKind(res.Template),
			bound: bound,
		})
	}

	// PostRenderValidations
	for i, prv := range spec.PostRenderValidations {
		matchBound := computeTargetMatchBound(resExpansions, prv.Target.Kind)
		if err := addPostRenderValidation(est, baseEnv, typeProvider, prv, i, matchBound); err != nil {
			return est.Result(), err
		}
	}

	// Embedded Traits
	for i, tr := range spec.Traits {
		addEmbeddedTrait(est, baseEnv, tr, i)
	}

	return est.Result(), nil
}

// EstimateTrait evaluates worst-case CEL cost for a TraitSpec.
func EstimateTrait(
	spec v1alpha1.TraitSpec,
	paramSchema, envConfigSchema *apiextschema.Structural,
	opts ...cost.Option,
) (cost.TemplateEstimate, error) {
	baseEnv, typeProvider, roots, err := BuildTraitCELEnvWithRoots(SchemaOptions{
		ParametersSchema:         paramSchema,
		EnvironmentConfigsSchema: envConfigSchema,
		ListsRangeLimit:          cost.ResolveLimits(opts).ListsRangeLimit,
	})
	if err != nil {
		return cost.TemplateEstimate{}, fmt.Errorf("build trait CEL env: %w", err)
	}

	est := cost.NewSpecEstimator(roots, opts...)

	// Validations and PreRenderValidations
	//nolint:staticcheck // SA1019: spec.Validations retained for backward compatibility
	for i, v := range spec.Validations {
		est.AddValidation(baseEnv, cost.ItemPath("validations", i, "")+".rule", v.Rule)
	}
	for i, v := range spec.PreRenderValidations {
		est.AddValidation(baseEnv, cost.ItemPath("preRenderValidations", i, "")+".rule", v.Rule)
	}

	// Creates — track worst-case created resource counts per kind so Patches, Removes,
	// and PostRenderValidations scale by the created resources they can match.
	createExpansions := make([]resExpansion, 0, len(spec.Creates))
	for i, create := range spec.Creates {
		createPath := cost.ItemPath("creates", i, "")
		res := v1alpha1.ResourceTemplate{
			ID:          createPath,
			IncludeWhen: create.IncludeWhen,
			ForEach:     create.ForEach,
			Var:         create.Var,
			Template:    create.Template,
		}
		bound, err := addResourceTemplateScopeWithBound(est, baseEnv, typeProvider, res, createPath, true)
		if err != nil {
			return est.Result(), err
		}
		createExpansions = append(createExpansions, resExpansion{
			kind:  extractStaticKind(create.Template),
			bound: bound,
		})
	}

	// Patches
	for i, patch := range spec.Patches {
		matchBound := computeTargetMatchBound(createExpansions, patch.Target.Kind)
		if err := addTraitPatch(est, baseEnv, typeProvider, patch, cost.ItemPath("patches", i, ""), matchBound); err != nil {
			return est.Result(), err
		}
	}

	// Removes
	for i, remove := range spec.Removes {
		matchBound := computeTargetMatchBound(createExpansions, remove.Target.Kind)
		if err := addTraitRemove(est, baseEnv, typeProvider, remove, cost.ItemPath("removes", i, ""), matchBound); err != nil {
			return est.Result(), err
		}
	}

	// PostRenderValidations
	for i, prv := range spec.PostRenderValidations {
		matchBound := computeTargetMatchBound(createExpansions, prv.Target.Kind)
		if err := addPostRenderValidation(est, baseEnv, typeProvider, prv, i, matchBound); err != nil {
			return est.Result(), err
		}
	}

	return est.Result(), nil
}

// AddResourceTemplate estimates a ResourceTemplate (includeWhen, forEach loop, and template body) on est.
func AddResourceTemplate(
	est *cost.SpecEstimator,
	baseEnv *cel.Env,
	typeProvider *apiservercel.DeclTypeProvider,
	res v1alpha1.ResourceTemplate,
) error {
	_, err := addResourceTemplateWithBound(est, baseEnv, typeProvider, res)
	return err
}

func addResourceTemplateWithBound(
	est *cost.SpecEstimator,
	baseEnv *cel.Env,
	typeProvider *apiservercel.DeclTypeProvider,
	res v1alpha1.ResourceTemplate,
) (uint64, error) {
	return addResourceTemplateScopeWithBound(est, baseEnv, typeProvider, res, "resources["+res.ID+"]", false)
}

func addResourceTemplateScopeWithBound(
	est *cost.SpecEstimator,
	baseEnv *cel.Env,
	typeProvider *apiservercel.DeclTypeProvider,
	res v1alpha1.ResourceTemplate,
	resPath string,
	synthetic bool,
) (uint64, error) {
	var r *cost.ResourceScope
	if synthetic {
		r = est.SyntheticResource(res.ID)
	} else {
		r = est.Resource(res.ID)
	}
	r.AddWhen(baseEnv, resPath+".includeWhen", res.IncludeWhen)

	bodyEnv, bound, err := applyForEachLoop(r, baseEnv, typeProvider, res.ID, res.ForEach, res.Var, resPath+".forEach")
	if err != nil {
		return 1, err
	}
	r.AddTemplate(bodyEnv, resPath+".template", res.Template)
	return bound, nil
}

// extractStaticKind reads the exact case-sensitive top-level "kind" key from raw JSON
// (matching Kubernetes and the runtime map[string]any renderer). Returns "" when missing,
// non-string, or containing CEL interpolation so target matching fails closed across kinds.
func extractStaticKind(raw *runtime.RawExtension) string {
	if raw == nil || len(raw.Raw) == 0 {
		return ""
	}
	var obj map[string]any
	if err := json.Unmarshal(raw.Raw, &obj); err != nil {
		return ""
	}
	kind, ok := obj["kind"].(string)
	if !ok || strings.Contains(kind, "${") {
		return ""
	}
	return kind
}

func addTraitPatch(
	est *cost.SpecEstimator,
	baseEnv *cel.Env,
	typeProvider *apiservercel.DeclTypeProvider,
	patch v1alpha1.TraitPatch,
	id string,
	targetMultiplier uint64,
) error {
	r := est.SyntheticResource(id)
	bodyEnv, forEachBound, err := applyForEachLoop(r, baseEnv, typeProvider, id, patch.ForEach, patch.Var, id+".forEach")
	if err != nil {
		return err
	}
	if targetMultiplier > 1 {
		r.ScaleBodyMultiplier(targetMultiplier)
	}
	est.RecordPatchOps(id, uint64(len(patch.Operations)), satMulUint64(forEachBound, targetMultiplier))

	if patch.Target.Where != "" {
		whereEnv, err := bodyEnv.Extend(cel.Variable("resource", cel.DynType))
		if err != nil {
			return err
		}
		r.AddExpr(whereEnv, id+".target.where", patch.Target.Where)
	}

	for opIdx, op := range patch.Operations {
		opBase := cost.ItemPath(id+".operations", opIdx, "")
		r.AddTemplatedString(bodyEnv, opBase+".path", op.Path)
		r.AddTemplate(bodyEnv, opBase+".value", op.Value)
	}
	return nil
}

func addTraitRemove(
	est *cost.SpecEstimator,
	baseEnv *cel.Env,
	typeProvider *apiservercel.DeclTypeProvider,
	remove v1alpha1.TraitRemove,
	id string,
	targetMultiplier uint64,
) error {
	r := est.SyntheticResource(id)
	bodyEnv, _, err := applyForEachLoop(r, baseEnv, typeProvider, id, remove.ForEach, remove.Var, id+".forEach")
	if err != nil {
		return err
	}
	if targetMultiplier > 1 {
		r.ScaleBodyMultiplier(targetMultiplier)
	}

	if remove.Target.Where != "" {
		whereEnv, err := bodyEnv.Extend(cel.Variable("resource", cel.DynType))
		if err != nil {
			return err
		}
		r.AddExpr(whereEnv, id+".target.where", remove.Target.Where)
	}
	return nil
}

func addPostRenderValidation(
	est *cost.SpecEstimator,
	baseEnv *cel.Env,
	typeProvider *apiservercel.DeclTypeProvider,
	prv v1alpha1.PostRenderValidation,
	idx int,
	targetMultiplier uint64,
) error {
	id := cost.ItemPath("postRenderValidations", idx, "")
	r := est.SyntheticResource(id)
	r.AddWhen(baseEnv, id+".when", prv.When)

	bodyEnv, _, err := applyForEachLoop(r, baseEnv, typeProvider, id, prv.ForEach, prv.Var, id+".forEach")
	if err != nil {
		return err
	}
	if targetMultiplier > 1 {
		r.ScaleBodyMultiplier(targetMultiplier)
	}

	ruleEnv, err := bodyEnv.Extend(cel.Variable("resource", cel.DynType))
	if err != nil {
		return fmt.Errorf("failed to extend environment with resource for %s: %w", id, err)
	}

	if prv.Target.Where != "" {
		r.AddExpr(ruleEnv, id+".target.where", prv.Target.Where)
	}
	if prv.Rule != "" {
		r.AddExpr(ruleEnv, id+".rule", prv.Rule)
	}
	return nil
}

func addEmbeddedTrait(
	est *cost.SpecEstimator,
	baseEnv *cel.Env,
	trait v1alpha1.ComponentTypeTrait,
	idx int,
) {
	traitPath := cost.ItemPath("traits", idx, "")
	r := est.SyntheticResource(traitPath)
	r.AddTemplate(baseEnv, traitPath+".parameters", trait.Parameters)
	r.AddTemplate(baseEnv, traitPath+".environmentConfigs", trait.EnvironmentConfigs)
}

// applyForEachLoop extends the CEL environment with the loop variable and registers the
// forEach collection bound and cost on r.
func applyForEachLoop(
	r *cost.ResourceScope,
	baseEnv *cel.Env,
	typeProvider *apiservercel.DeclTypeProvider,
	resourceID, rawForEach, loopVar, fieldPath string,
) (*cel.Env, uint64, error) {
	if rawForEach == "" {
		return baseEnv, 1, nil
	}
	inner := cost.UnwrapCEL(rawForEach)
	bodyEnv, loopVarDeclType, err := extendForEachEnv(baseEnv, typeProvider, inner, loopVar)
	if err != nil {
		// Record an unbounded forEach estimate instead of aborting estimation so CheckUpdate
		// can still evaluate legacy CRs with malformed forEach and permit fixing them.
		bound := r.SetForEach(baseEnv, fieldPath, rawForEach, loopVar, nil)
		return baseEnv, bound, nil
	}
	bound := r.SetForEach(baseEnv, fieldPath, rawForEach, loopVar, loopVarDeclType)
	return bodyEnv, bound, nil
}

func extendForEachEnv(
	baseEnv *cel.Env,
	typeProvider *apiservercel.DeclTypeProvider,
	forEachExpr string,
	varName string,
) (*cel.Env, *apiservercel.DeclType, error) {
	if forEachExpr == "" {
		return baseEnv, nil, nil
	}

	inner := cost.UnwrapCEL(forEachExpr)
	info, err := analyzeForEachExpression(inner, varName, baseEnv)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to analyze forEach expression: %w", err)
	}
	if info == nil {
		return baseEnv, nil, nil
	}

	extEnv, err := extendEnvWithForEach(baseEnv, info, typeProvider)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to extend CEL environment with forEach: %w", err)
	}
	return extEnv, info.VarDeclType, nil
}
