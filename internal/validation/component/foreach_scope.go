// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package component

import (
	"fmt"
	"strings"

	"github.com/google/cel-go/cel"
	apiservercel "k8s.io/apiserver/pkg/cel"

	"github.com/openchoreo/openchoreo/internal/validation/cost"
)

// extendForEachEnv returns the CEL environment and loop variable's DeclType for a forEach loop.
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

// resolveForEachLoop evaluates forEach loop size, bound, and body environment/variable typing.
func resolveForEachLoop(
	est *cost.SpecEstimator,
	baseEnv *cel.Env,
	typeProvider *apiservercel.DeclTypeProvider,
	resourceID, rawForEach, loopVar, fieldPath string,
) (bodyEnv *cel.Env, loop cost.LoopInfo, err error) {
	bodyEnv = baseEnv
	loop.Bound = 1

	if rawForEach == "" {
		return bodyEnv, loop, nil
	}

	inner := cost.UnwrapCEL(rawForEach)

	// Cost of evaluating the forEach expression itself.
	forEst := est.EstimateExpr(baseEnv, fieldPath, inner)
	if forEst.Verdict == cost.VerdictUnknown {
		loop.Unknown = true
	}

	// Number of times the body runs, computed via cel-go's static size propagation.
	bound, boundUnknown, sizeMissing := est.EstimateCollectionSize(baseEnv, inner)
	if len(sizeMissing) > 0 {
		forEst.MissingBounds = append(forEst.MissingBounds, sizeMissing...)
	}
	loop.Expr = &forEst
	loop.Bound = bound
	if boundUnknown {
		loop.Unknown = true
	}

	// Body environment with loop variable bound.
	extEnv, loopVarDeclType, err := extendForEachEnv(baseEnv, typeProvider, rawForEach, loopVar)
	if err != nil {
		return baseEnv, loop, fmt.Errorf("failed to get resource environment for %s: %w", resourceID, err)
	}
	bodyEnv = extEnv

	// Preserve schema element bounds (e.g. list<string> maxLength, list<list<T>> maxItems)
	// when extendForEachEnv fell back to an unbounded scalar/nil DeclType.
	if elemDT := est.ResolveElemDeclType(inner); elemDT != nil {
		if loopVarDeclType == nil || (loopVarDeclType == apiservercel.StringType && elemDT.MaxElements > 0) {
			loopVarDeclType = elemDT
		}
	}

	if loopVarDeclType != nil {
		if loopVar == "" {
			loopVar = "item"
		}
		loop.VarName = loopVar
		loop.VarType = loopVarDeclType
		loop.FromSchema = strings.Contains(inner, "parameters.") || strings.Contains(inner, "environmentConfigs.")
	}

	return bodyEnv, loop, nil
}
