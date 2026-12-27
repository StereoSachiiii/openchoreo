// Copyright 2025 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package component

import (
	"fmt"

	"github.com/google/cel-go/cel"
	celast "github.com/google/cel-go/common/ast"
	"github.com/google/cel-go/common/operators"
	"github.com/google/cel-go/common/types"
	apiservercel "k8s.io/apiserver/pkg/cel"

	"github.com/openriti-platform/openriti/internal/limits"
)

// forEachType represents the type of iteration in a forEach expression
type forEachType int

const (
	// forEachUnknown indicates the forEach expression type cannot be determined
	forEachUnknown forEachType = iota
	// forEachList indicates forEach iterates over a list
	forEachList
	// forEachMap indicates forEach iterates over a map
	forEachMap
)

// String returns the string representation of forEachType
func (t forEachType) String() string {
	switch t {
	case forEachList:
		return "list"
	case forEachMap:
		return "map"
	default:
		return "unknown"
	}
}

// forEachInfo contains information about a forEach expression and its loop variable
type forEachInfo struct {
	// Type indicates whether forEach iterates over a list or map
	Type forEachType

	// VarName is the name of the loop variable (default: "item")
	VarName string

	// VarType is the CEL type of the loop variable
	// For maps: ObjectType with "key" and "value" fields
	// For lists: The element type
	VarType *cel.Type

	// VarDeclType is the DeclType for the loop variable (populated for both map and list forEach).
	VarDeclType *apiservercel.DeclType

	// KeyType is the type of map keys (only for forEachMap)
	KeyType *cel.Type

	// ValueType is the type of map values (only for forEachMap)
	ValueType *cel.Type

	// ElementType is the type of list elements (only for forEachList)
	ElementType *cel.Type

	// checked holds the type-checked AST of the forEach expression so extendEnvWithForEach
	// can derive exact collection/element DeclTypes and structural bounds.
	checked *cel.Ast
}

// analyzeForEachExpression analyzes a forEach expression to determine iteration type and variable types.
// This allows proper type checking of the loop variable usage within the forEach body.
//
// For map iteration, the loop variable will have .key and .value fields.
// For list iteration, the loop variable type matches the list element type.
func analyzeForEachExpression(forEachExpr string, varName string, env *cel.Env) (*forEachInfo, error) {
	if varName == "" {
		varName = "item" // Default loop variable name
	}

	// Parse the forEach expression
	ast, issues := env.Parse(forEachExpr)
	if issues != nil && issues.Err() != nil {
		return nil, fmt.Errorf("invalid forEach expression: %w", issues.Err())
	}

	// Type-check to determine output type
	checked, issues := env.Check(ast)
	if issues != nil && issues.Err() != nil {
		// The expression might reference dynamic variables, which is OK
		// We'll return unknown type in that case
		return &forEachInfo{
			Type:    forEachUnknown,
			VarName: varName,
			VarType: cel.DynType,
		}, nil
	}

	outputType := checked.OutputType()
	info := &forEachInfo{
		VarName: varName,
		checked: checked,
	}

	// Determine iteration type based on output type
	switch outputType.Kind() {
	case types.MapKind:
		// Map iteration: loop variable has .key and .value fields
		info.Type = forEachMap

		// Extract key and value types from map type parameters
		params := outputType.Parameters()
		if len(params) >= 2 {
			info.KeyType = params[0]
			info.ValueType = params[1]
		} else {
			// Fallback for dynamic maps
			info.KeyType = cel.DynType
			info.ValueType = cel.DynType
		}

		// MapEntry DeclType is created in extendEnvWithForEach where we have
		// access to the DeclTypeProvider for resolving exact key/value DeclTypes.
		info.VarType = cel.DynType // placeholder; replaced in extendEnvWithForEach

	case types.ListKind:
		// List iteration: loop variable type is the element type
		info.Type = forEachList

		params := outputType.Parameters()
		if len(params) > 0 {
			info.ElementType = params[0]
			info.VarType = params[0]
		} else {
			// Dynamic list - element type unknown
			info.ElementType = cel.DynType
			info.VarType = cel.DynType
		}

	default:
		// Unknown or dynamic type - be permissive
		info.Type = forEachUnknown
		info.VarType = cel.DynType
	}

	return info, nil
}

// extendEnvWithForEach extends a CEL environment with the forEach loop variable.
// For map iterations, registers a thin MapEntry overlay type whose key and value fields
// preserve the exact CEL types and DeclType bounds of the source map without shadowing
// or re-registering existing types in the base environment.
// For list iterations, derives VarDeclType from the checked AST (preserving scalar bounds
// and nested list/map DeclTypes).
func extendEnvWithForEach(env *cel.Env, info *forEachInfo, typeProvider *apiservercel.DeclTypeProvider) (*cel.Env, error) {
	if info == nil {
		return env, nil
	}

	if info.Type == forEachMap {
		return extendEnvWithMapForEach(env, info, typeProvider)
	}

	if info.Type == forEachList {
		if info.checked != nil && typeProvider != nil {
			if colDT := resolveExprDeclType(info.checked.NativeRep(), info.checked.NativeRep().Expr(), typeProvider, nil); colDT != nil && colDT.IsList() && colDT.ElemType != nil {
				info.VarDeclType = colDT.ElemType
			}
		}
		if info.VarDeclType == nil && info.ElementType != nil {
			info.VarDeclType = celTypeToDeclType(info.ElementType, typeProvider)
		}
	}

	return env.Extend(
		cel.Variable(info.VarName, info.VarType),
	)
}

// mapEntryTypeProvider overlays only the synthetic MapEntry object type on top of the
// base CEL TypeProvider. Field lookups on MapEntry return the map's exact key and value
// CEL types directly, so all nested struct/list/map types continue to resolve through
// the base provider without name collisions or nominal type shadowing.
type mapEntryTypeProvider struct {
	types.Provider
	typeName  string
	keyType   *cel.Type
	valueType *cel.Type
}

func (p *mapEntryTypeProvider) FindStructType(structType string) (*types.Type, bool) {
	if structType == p.typeName {
		return types.NewTypeTypeWithParam(cel.ObjectType(p.typeName)), true
	}
	return p.Provider.FindStructType(structType)
}

func (p *mapEntryTypeProvider) FindStructFieldType(structType, fieldName string) (*types.FieldType, bool) {
	if structType == p.typeName {
		switch fieldName {
		case "key":
			return &types.FieldType{Type: p.keyType}, true
		case "value":
			return &types.FieldType{Type: p.valueType}, true
		default:
			return nil, false
		}
	}
	return p.Provider.FindStructFieldType(structType, fieldName)
}

// extendEnvWithMapForEach creates a MapEntry DeclType preserving the exact key/value
// CEL types and structural bounds of the iterated map, overlays it on env, and declares
// the loop variable.
func extendEnvWithMapForEach(env *cel.Env, info *forEachInfo, typeProvider *apiservercel.DeclTypeProvider) (*cel.Env, error) {
	var keyDeclType, valueDeclType *apiservercel.DeclType
	if info.checked != nil && typeProvider != nil {
		if colDT := resolveExprDeclType(info.checked.NativeRep(), info.checked.NativeRep().Expr(), typeProvider, nil); colDT != nil && colDT.IsMap() {
			keyDeclType = colDT.KeyType
			valueDeclType = colDT.ElemType
		}
	}
	if keyDeclType == nil {
		keyDeclType = celTypeToDeclType(info.KeyType, typeProvider)
	}
	if valueDeclType == nil {
		valueDeclType = resolveValueDeclType(info.ValueType, typeProvider)
	}

	keyCELType := info.KeyType
	if keyCELType == nil {
		keyCELType = keyDeclType.CelType()
	}
	valueCELType := info.ValueType
	if valueCELType == nil {
		valueCELType = valueDeclType.CelType()
	}

	mapEntryType := apiservercel.NewObjectType("MapEntry", map[string]*apiservercel.DeclField{
		"key":   apiservercel.NewDeclField("key", keyDeclType, true, nil, nil),
		"value": apiservercel.NewDeclField("value", valueDeclType, true, nil, nil),
	})

	info.VarDeclType = mapEntryType
	info.VarType = mapEntryType.CelType()

	overlay := &mapEntryTypeProvider{
		Provider:  env.CELTypeProvider(),
		typeName:  "MapEntry",
		keyType:   keyCELType,
		valueType: valueCELType,
	}

	return env.Extend(
		cel.Variable(info.VarName, info.VarType),
		cel.CustomTypeProvider(overlay),
	)
}

// resolveValueDeclType resolves a map value CEL type to its matching DeclType without
// degrading non-struct types to DynType.
func resolveValueDeclType(valueType *cel.Type, typeProvider *apiservercel.DeclTypeProvider) *apiservercel.DeclType {
	return celTypeToDeclType(valueType, typeProvider)
}

func celTypeToDeclType(ct *types.Type, typeProvider *apiservercel.DeclTypeProvider) *apiservercel.DeclType {
	if ct == nil {
		return apiservercel.DynType
	}
	switch ct.Kind() {
	case types.StringKind:
		return apiservercel.StringType
	case types.BytesKind:
		return apiservercel.BytesType
	case types.IntKind:
		return apiservercel.IntType
	case types.UintKind:
		return apiservercel.UintType
	case types.DoubleKind:
		return apiservercel.DoubleType
	case types.BoolKind:
		return apiservercel.BoolType
	case types.TimestampKind:
		return apiservercel.TimestampType
	case types.DurationKind:
		return apiservercel.DurationType
	case types.NullTypeKind:
		return apiservercel.NullType
	case types.StructKind:
		if typeProvider != nil {
			if dt, found := typeProvider.FindDeclType(ct.TypeName()); found {
				return dt
			}
		}
		return apiservercel.DynType
	case types.ListKind:
		var elem *apiservercel.DeclType = apiservercel.DynType
		if params := ct.Parameters(); len(params) > 0 {
			elem = celTypeToDeclType(params[0], typeProvider)
		}
		return apiservercel.NewListType(elem, 0)
	case types.MapKind:
		var key, val *apiservercel.DeclType = apiservercel.DynType, apiservercel.DynType
		if params := ct.Parameters(); len(params) >= 2 {
			key = celTypeToDeclType(params[0], typeProvider)
			val = celTypeToDeclType(params[1], typeProvider)
		}
		return apiservercel.NewMapType(key, val, 0)
	default:
		return apiservercel.DynType
	}
}

// resolveExprDeclType walks a type-checked CEL AST to recover the bounded DeclType
// of a collection expression (supporting field selects, indexing, literals, element-preserving
// methods, flatten(depth), orValue/or widening, cel.bind, and 1-/2-var comprehensions).
func resolveExprDeclType(
	checked *celast.AST,
	expr celast.Expr,
	tp *apiservercel.DeclTypeProvider,
	iterBindings map[string]*apiservercel.DeclType,
) *apiservercel.DeclType {
	if checked == nil || expr == nil {
		return nil
	}

	switch expr.Kind() {
	case celast.IdentKind:
		name := expr.AsIdent()
		if dt, ok := iterBindings[name]; ok {
			if dt != nil {
				return dt
			}
			return celTypeToDeclType(checked.GetType(expr.ID()), tp)
		}
		return celTypeToDeclType(checked.GetType(expr.ID()), tp)

	case celast.LiteralKind:
		if s, ok := expr.AsLiteral().Value().(string); ok {
			return stringDeclTypeWithLimit(max(int64(len(s)), 1))
		}
		if b, ok := expr.AsLiteral().Value().([]byte); ok {
			return bytesDeclTypeWithLimit(max(int64(len(b)), 1))
		}
		return celTypeToDeclType(checked.GetType(expr.ID()), tp)

	case celast.ListKind:
		elems := expr.AsList().Elements()
		if len(elems) == 0 {
			return celTypeToDeclType(checked.GetType(expr.ID()), tp)
		}
		var elemDT *apiservercel.DeclType
		for i, el := range elems {
			cur := resolveExprDeclType(checked, el, tp, iterBindings)
			if i == 0 {
				elemDT = cur
			} else {
				elemDT = widenDeclType(elemDT, cur)
			}
		}
		if elemDT == nil {
			elemDT = apiservercel.DynType
		}
		return apiservercel.NewListType(elemDT, int64(len(elems)))

	case celast.SelectKind:
		sel := expr.AsSelect()
		if operandDT := resolveExprDeclType(checked, sel.Operand(), tp, iterBindings); operandDT != nil {
			if dt := lookupFieldDeclType(operandDT, sel.FieldName()); dt != nil {
				return dt
			}
		}
		return celTypeToDeclType(checked.GetType(expr.ID()), tp)

	case celast.CallKind:
		call := expr.AsCall()
		fn := call.FunctionName()
		args := call.Args()
		switch fn {
		case operators.Index, "_[?_]":
			if len(args) >= 1 {
				if baseDT := resolveExprDeclType(checked, args[0], tp, iterBindings); baseDT != nil && (baseDT.IsList() || baseDT.IsMap()) && baseDT.ElemType != nil {
					return baseDT.ElemType
				}
			}
		case "_?._":
			if len(args) == 2 && args[1].Kind() == celast.LiteralKind {
				if fieldName, ok := args[1].AsLiteral().Value().(string); ok {
					if baseDT := resolveExprDeclType(checked, args[0], tp, iterBindings); baseDT != nil {
						if dt := lookupFieldDeclType(baseDT, fieldName); dt != nil {
							return dt
						}
					}
				}
			}
		case "distinct", "sort", "reverse", "slice":
			if call.IsMemberFunction() {
				if targetDT := resolveExprDeclType(checked, call.Target(), tp, iterBindings); targetDT != nil {
					return targetDT
				}
			}
		case "orValue", "or":
			if call.IsMemberFunction() && len(args) == 1 {
				targetDT := resolveExprDeclType(checked, call.Target(), tp, iterBindings)
				if isEmptyCollectionLiteral(args[0]) {
					if targetDT != nil {
						return targetDT
					}
				} else {
					fbDT := resolveExprDeclType(checked, args[0], tp, iterBindings)
					if merged := widenDeclType(targetDT, fbDT); merged != nil {
						return merged
					}
				}
			}
		case operators.Conditional:
			if len(args) == 3 {
				if isEmptyCollectionLiteral(args[1]) {
					if b := resolveExprDeclType(checked, args[2], tp, iterBindings); b != nil {
						return b
					}
				} else if isEmptyCollectionLiteral(args[2]) {
					if a := resolveExprDeclType(checked, args[1], tp, iterBindings); a != nil {
						return a
					}
				} else {
					a := resolveExprDeclType(checked, args[1], tp, iterBindings)
					b := resolveExprDeclType(checked, args[2], tp, iterBindings)
					if merged := widenDeclType(a, b); merged != nil {
						return merged
					}
				}
			}
		case operators.Add:
			if len(args) == 2 {
				if outT := checked.GetType(expr.ID()); outT != nil {
					switch outT.Kind() {
					case types.ListKind:
						a := resolveExprDeclType(checked, args[0], tp, iterBindings)
						b := resolveExprDeclType(checked, args[1], tp, iterBindings)
						if merged := widenDeclType(a, b); merged != nil {
							if merged.IsList() {
								return apiservercel.NewListType(merged.ElemType, 0)
							}
							return merged
						}
					case types.StringKind:
						a := resolveExprDeclType(checked, args[0], tp, iterBindings)
						b := resolveExprDeclType(checked, args[1], tp, iterBindings)
						if a != nil && b != nil {
							if va, okA := decodeBoundedLimit(a.MaxElements); okA {
								if vb, okB := decodeBoundedLimit(b.MaxElements); okB {
									sum := min(va+vb, int64(limits.MaxKubernetesObjectSize))
									if sum == 0 {
										return stringDeclTypeWithLimit(limits.ExplicitZeroBound)
									}
									return stringDeclTypeWithLimit(sum)
								}
							}
						}
						return apiservercel.StringType
					}
				}
			}
		case "flatten":
			if call.IsMemberFunction() {
				depth := int64(1)
				if len(args) == 1 {
					if args[0].Kind() != celast.LiteralKind {
						return celTypeToDeclType(checked.GetType(expr.ID()), tp)
					}
					v, ok := args[0].AsLiteral().Value().(int64)
					if !ok || v < 0 || v > 64 {
						return celTypeToDeclType(checked.GetType(expr.ID()), tp)
					}
					depth = v
				}
				targetDT := resolveExprDeclType(checked, call.Target(), tp, iterBindings)
				if targetDT == nil || !targetDT.IsList() {
					return celTypeToDeclType(checked.GetType(expr.ID()), tp)
				}
				if depth == 0 {
					return targetDT
				}
				cur := targetDT
				for range depth {
					if cur == nil || !cur.IsList() || cur.ElemType == nil {
						return celTypeToDeclType(checked.GetType(expr.ID()), tp)
					}
					cur = cur.ElemType
				}
				if cur.IsList() && cur.ElemType != nil {
					return apiservercel.NewListType(cur.ElemType, 0)
				}
				return celTypeToDeclType(checked.GetType(expr.ID()), tp)
			}
		}
		return celTypeToDeclType(checked.GetType(expr.ID()), tp)

	case celast.ComprehensionKind:
		comp := expr.AsComprehension()

		// cel.bind / .sortBy: empty literal IterRange with literal false LoopCondition.
		if comp.IterRange().Kind() == celast.ListKind && len(comp.IterRange().AsList().Elements()) == 0 &&
			comp.LoopCondition().Kind() == celast.LiteralKind {
			if b, ok := comp.LoopCondition().AsLiteral().Value().(bool); ok && !b {
				initDT := resolveExprDeclType(checked, comp.AccuInit(), tp, iterBindings)
				if comp.Result().Kind() == celast.CallKind && comp.Result().AsCall().FunctionName() == "@sortByAssociatedKeys" {
					if initDT != nil {
						return initDT
					}
				}
				resBindings := make(map[string]*apiservercel.DeclType, len(iterBindings)+1)
				for k, v := range iterBindings {
					resBindings[k] = v
				}
				resBindings[comp.AccuVar()] = initDT
				return resolveExprDeclType(checked, comp.Result(), tp, resBindings)
			}
		}

		// .sortBy fallback (in case Result calls @sortByAssociatedKeys without false LoopCondition).
		if comp.Result().Kind() == celast.CallKind && comp.Result().AsCall().FunctionName() == "@sortByAssociatedKeys" {
			if initDT := resolveExprDeclType(checked, comp.AccuInit(), tp, iterBindings); initDT != nil {
				return initDT
			}
		}

		rangeDT := resolveExprDeclType(checked, comp.IterRange(), tp, iterBindings)

		// Map comprehension (e.g. .transformMap(k, v, pred, valExpr)): AccuInit is {} and
		// LoopStep inserts (keyExpr, valExpr) via cel.@mapInsert(accu, key, val).
		if comp.AccuInit().Kind() == celast.MapKind && len(comp.AccuInit().AsMap().Entries()) == 0 {
			var maxElems int64
			if rangeDT != nil {
				maxElems = rangeDT.MaxElements
			}
			if keyExpr, valExpr, ok := extractComprehensionMapInsert(comp.LoopStep(), comp.AccuVar()); ok {
				childBindings := buildComprehensionChildBindings(comp, rangeDT, iterBindings)
				keyDT := resolveExprDeclType(checked, keyExpr, tp, childBindings)
				valDT := resolveExprDeclType(checked, valExpr, tp, childBindings)
				if keyDT == nil {
					keyDT = apiservercel.DynType
				}
				if valDT == nil {
					valDT = apiservercel.DynType
				}
				return apiservercel.NewMapType(keyDT, valDT, maxElems)
			}
		}

		// List comprehension (.filter / .map / .transformList): AccuInit is [] and LoopStep appends element(s).
		if comp.AccuInit().Kind() == celast.ListKind && len(comp.AccuInit().AsList().Elements()) == 0 {
			var maxElems int64
			if rangeDT != nil {
				maxElems = rangeDT.MaxElements
			}
			if elemExpr := extractComprehensionAppendedElem(comp.LoopStep(), comp.AccuVar()); elemExpr != nil {
				childBindings := buildComprehensionChildBindings(comp, rangeDT, iterBindings)
				if elemDT := resolveExprDeclType(checked, elemExpr, tp, childBindings); elemDT != nil {
					return apiservercel.NewListType(elemDT, maxElems)
				}
			}
		}

		return celTypeToDeclType(checked.GetType(expr.ID()), tp)

	default:
		return celTypeToDeclType(checked.GetType(expr.ID()), tp)
	}
}

func isEmptyCollectionLiteral(expr celast.Expr) bool {
	if expr == nil {
		return false
	}
	switch expr.Kind() {
	case celast.ListKind:
		return len(expr.AsList().Elements()) == 0
	case celast.MapKind:
		return len(expr.AsMap().Entries()) == 0
	default:
		return false
	}
}

func decodeBoundedLimit(maxElements int64) (int64, bool) {
	if maxElements == limits.ExplicitZeroBound {
		return 0, true
	}
	if maxElements > 0 {
		return maxElements, true
	}
	return 0, false
}

func stringDeclTypeWithLimit(limit int64) *apiservercel.DeclType {
	if limit == 0 || (limit < 0 && limit != limits.ExplicitZeroBound) {
		return apiservercel.StringType
	}
	cp := *apiservercel.StringType
	cp.MaxElements = limit
	return &cp
}

func bytesDeclTypeWithLimit(limit int64) *apiservercel.DeclType {
	if limit == 0 || (limit < 0 && limit != limits.ExplicitZeroBound) {
		return apiservercel.BytesType
	}
	cp := *apiservercel.BytesType
	cp.MaxElements = limit
	return &cp
}

func maxBoundOrUnbounded(a, b int64) int64 {
	va, okA := decodeBoundedLimit(a)
	vb, okB := decodeBoundedLimit(b)
	if !okA || !okB {
		return 0
	}
	m := max(va, vb)
	if m == 0 {
		return limits.ExplicitZeroBound
	}
	return m
}

// widenDeclType computes a sound upper-bound DeclType covering values from either a or b.
// Unbounded (MaxElements == 0) in either branch widens to unbounded (0); mismatched or
// distinct structural types widen to DynType so tighter bounds on one branch never mask
// an unbounded value on the other.
func widenDeclType(a, b *apiservercel.DeclType) *apiservercel.DeclType {
	if a == nil || b == nil {
		return apiservercel.DynType
	}
	if a == b {
		return a
	}
	ac, bc := a.CelType(), b.CelType()
	if ac == nil || bc == nil || ac.Kind() == types.DynKind || bc.Kind() == types.DynKind {
		return apiservercel.DynType
	}
	if ac.Kind() != bc.Kind() {
		return apiservercel.DynType
	}
	switch ac.Kind() {
	case types.StringKind:
		return stringDeclTypeWithLimit(maxBoundOrUnbounded(a.MaxElements, b.MaxElements))
	case types.BytesKind:
		return bytesDeclTypeWithLimit(maxBoundOrUnbounded(a.MaxElements, b.MaxElements))
	case types.ListKind:
		return apiservercel.NewListType(widenDeclType(a.ElemType, b.ElemType), maxBoundOrUnbounded(a.MaxElements, b.MaxElements))
	case types.MapKind:
		return apiservercel.NewMapType(
			widenDeclType(a.KeyType, b.KeyType),
			widenDeclType(a.ElemType, b.ElemType),
			maxBoundOrUnbounded(a.MaxElements, b.MaxElements),
		)
	case types.StructKind:
		if a.TypeName() != "" && a.TypeName() == b.TypeName() && a == b {
			return a
		}
		return apiservercel.DynType
	default:
		return a
	}
}

func lookupFieldDeclType(dt *apiservercel.DeclType, fieldName string) *apiservercel.DeclType {
	if dt == nil {
		return nil
	}
	if f, ok := dt.Fields[fieldName]; ok && f != nil && f.Type != nil {
		return f.Type
	}
	if escaped, ok := apiservercel.Escape(fieldName); ok {
		if f, ok := dt.Fields[escaped]; ok && f != nil && f.Type != nil {
			return f.Type
		}
	}
	if dt.IsMap() {
		return dt.ElemType
	}
	return nil
}

// extractComprehensionMapInsert extracts (key, val) from `cel.@mapInsert(accu, key, val)`
// or `cond ? cel.@mapInsert(accu, key, val) : accu` produced by CEL's .transformMap() macro.
func extractComprehensionMapInsert(step celast.Expr, accuVar string) (celast.Expr, celast.Expr, bool) {
	if step == nil || step.Kind() != celast.CallKind {
		return nil, nil, false
	}
	call := step.AsCall()
	if call.FunctionName() == operators.Conditional && len(call.Args()) == 3 {
		if call.Args()[2].Kind() == celast.IdentKind && call.Args()[2].AsIdent() == accuVar {
			return extractComprehensionMapInsert(call.Args()[1], accuVar)
		}
		return nil, nil, false
	}
	if call.FunctionName() == "cel.@mapInsert" && len(call.Args()) == 3 {
		if call.Args()[0].Kind() == celast.IdentKind && call.Args()[0].AsIdent() == accuVar {
			return call.Args()[1], call.Args()[2], true
		}
	}
	return nil, nil, false
}

func buildComprehensionChildBindings(
	comp celast.ComprehensionExpr,
	rangeDT *apiservercel.DeclType,
	iterBindings map[string]*apiservercel.DeclType,
) map[string]*apiservercel.DeclType {
	childBindings := make(map[string]*apiservercel.DeclType, len(iterBindings)+3)
	for k, v := range iterBindings {
		childBindings[k] = v
	}
	// Always shadow AccuVar, IterVar, and IterVar2 (setting nil when unknown so outer
	// variables with the same name never leak into the inner comprehension).
	childBindings[comp.AccuVar()] = nil
	if comp.IterVar2() != "" {
		childBindings[comp.IterVar()] = nil
		childBindings[comp.IterVar2()] = nil
		if rangeDT != nil {
			switch {
			case rangeDT.IsMap():
				childBindings[comp.IterVar()] = rangeDT.KeyType
				childBindings[comp.IterVar2()] = rangeDT.ElemType
			case rangeDT.IsList():
				childBindings[comp.IterVar()] = apiservercel.IntType
				childBindings[comp.IterVar2()] = rangeDT.ElemType
			}
		}
	} else {
		var iterDT *apiservercel.DeclType
		if rangeDT != nil {
			switch {
			case rangeDT.IsList():
				iterDT = rangeDT.ElemType
			case rangeDT.IsMap():
				iterDT = rangeDT.KeyType
			}
		}
		childBindings[comp.IterVar()] = iterDT
	}
	return childBindings
}

// extractComprehensionAppendedElem extracts `elem` from `accu + [elem]` or
// `cond ? (accu + [elem]) : accu` produced by CEL's .map() and .filter() macros.
func extractComprehensionAppendedElem(step celast.Expr, accuVar string) celast.Expr {
	if step == nil || step.Kind() != celast.CallKind {
		return nil
	}
	call := step.AsCall()
	if call.FunctionName() == operators.Conditional && len(call.Args()) == 3 {
		if call.Args()[2].Kind() == celast.IdentKind && call.Args()[2].AsIdent() == accuVar {
			return extractComprehensionAppendedElem(call.Args()[1], accuVar)
		}
		return nil
	}
	if call.FunctionName() == operators.Add && len(call.Args()) == 2 {
		if call.Args()[0].Kind() == celast.IdentKind && call.Args()[0].AsIdent() == accuVar &&
			call.Args()[1].Kind() == celast.ListKind && len(call.Args()[1].AsList().Elements()) == 1 {
			return call.Args()[1].AsList().Elements()[0]
		}
	}
	return nil
}
