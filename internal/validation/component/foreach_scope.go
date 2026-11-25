// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package component

import (
	"fmt"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/checker"
	celast "github.com/google/cel-go/common/ast"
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
	loop.Expr = &forEst
	if forEst.Verdict == cost.VerdictUnknown {
		loop.Unknown = true
	}

	// Number of times the body runs.
	bound, capExceeded, boundUnknown := estimateLoopIterations(est.EstimateSize, est.HasDeclaredBound, inner, baseEnv)
	loop.Bound = bound
	loop.CapExceeded = capExceeded
	if boundUnknown {
		loop.Unknown = true
	}

	// Body environment with loop variable bound.
	extEnv, loopVarDeclType, err := extendForEachEnv(baseEnv, typeProvider, rawForEach, loopVar)
	if err != nil {
		return baseEnv, loop, fmt.Errorf("failed to get resource environment for %s: %w", resourceID, err)
	}
	bodyEnv = extEnv

	if loopVarDeclType != nil && loopVar != "" {
		loop.VarName = loopVar
		loop.VarType = loopVarDeclType
	}

	return bodyEnv, loop, nil
}

// estimateLoopIterations resolves the worst-case iteration count M for a forEach loop:
//   - If the collection has an explicit schema or platform bound > MaxForEachItemsPerLoop (500),
//     it clamps M to 500 with capExceeded = true so filtered loops (e.g. items.filter(...)) are
//     not falsely rejected while WebhookCostChecker emits a non-blocking cap warning.
//   - If an author parameter/environmentConfigs collection has NO declared bound (falling back
//     to the 1.5 MiB physical ceiling), it does NOT clamp M to 500, ensuring unbounded forEach
//     loops are rejected in ModeEnforce with missing-schema-bound remediation guidance.
//   - A non-nil sizeEst with Max == 0 represents a statically known empty collection (0 iterations).
func estimateLoopIterations(
	estimateSize func(...string) *checker.SizeEstimate,
	hasDeclaredBound func(...string) bool,
	inner string,
	baseEnv *cel.Env,
) (loopBound uint64, capExceeded bool, unknown bool) {
	parsed, issues := baseEnv.Parse(inner)
	if parsed == nil || (issues != nil && issues.Err() != nil) {
		return cost.MaxForEachItemsPerLoop, false, true
	}

	path, ok := extractForEachCollectionPath(parsed.NativeRep().Expr())
	if !ok {
		return cost.MaxForEachItemsPerLoop, false, true
	}

	sizeEst := estimateSize(path...)
	if sizeEst == nil {
		return cost.MaxForEachItemsPerLoop, false, true
	}
	if sizeEst.Max > cost.MaxForEachItemsPerLoop {
		if hasDeclaredBound != nil && !hasDeclaredBound(path...) {
			return sizeEst.Max, false, false
		}
		return cost.MaxForEachItemsPerLoop, true, false
	}
	return sizeEst.Max, false, false
}

// extractForEachCollectionPath unwraps any comprehension (.filter, .map, .transformList,
// .transformMap, .transformMapEntry) or .distinct() call on a parsed forEach AST node and
// returns the underlying variable path (e.g. ["parameters", "items"] or macro-expanded
// ["derived", "configEnvs"]).
func extractForEachCollectionPath(expr celast.Expr) ([]string, bool) {
	for expr != nil {
		switch expr.Kind() {
		case celast.ComprehensionKind:
			expr = expr.AsComprehension().IterRange()
		case celast.CallKind:
			call := expr.AsCall()
			if call.IsMemberFunction() && call.FunctionName() == "distinct" {
				expr = call.Target()
				continue
			}
			return nil, false
		default:
			path := extractSelectPath(expr)
			return path, len(path) > 0
		}
	}
	return nil, false
}

func extractSelectPath(e celast.Expr) []string {
	var path []string
	for e != nil {
		switch e.Kind() {
		case celast.SelectKind:
			sel := e.AsSelect()
			path = append([]string{sel.FieldName()}, path...)
			e = sel.Operand()
		case celast.IdentKind:
			return append([]string{e.AsIdent()}, path...)
		default:
			return nil
		}
	}
	return nil
}
