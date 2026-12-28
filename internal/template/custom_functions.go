// Copyright 2025 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package template

import (
	"fmt"
	"hash/fnv"
	"math"
	"reflect"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common"
	"github.com/google/cel-go/common/ast"
	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/common/types/ref"
	"github.com/google/cel-go/common/types/traits"
	"github.com/google/cel-go/ext"
	"github.com/google/cel-go/interpreter"
	"github.com/google/cel-go/parser"

	"github.com/openriti-platform/openriti/internal/dataplane/kubernetes"
	"github.com/openriti-platform/openriti/internal/limits"
)

// ExtensionOption customizes BaseCELExtensions.
type ExtensionOption func(*extensionConfig)

type extensionConfig struct {
	listsRangeLimit int64
}

// WithListsRangeLimit overrides the maximum slice length allowed in CEL lists.range().
// Non-positive values fall back to limits.DefaultCELListsRangeLimit.
func WithListsRangeLimit(limit int64) ExtensionOption {
	return func(cfg *extensionConfig) {
		cfg.listsRangeLimit = limit
	}
}

// BaseCELExtensions returns the standard CEL extensions and OpenRiti custom functions.
func BaseCELExtensions(opts ...ExtensionOption) []cel.EnvOption {
	cfg := extensionConfig{listsRangeLimit: limits.DefaultCELListsRangeLimit}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if cfg.listsRangeLimit <= 0 {
		cfg.listsRangeLimit = limits.DefaultCELListsRangeLimit
	}
	envOpts := []cel.EnvOption{
		cel.OptionalTypes(),
		ext.Strings(),
		ext.Encoders(),
		ext.Math(),
		ext.Lists(ext.ListsMaxRangeSize(cfg.listsRangeLimit)),
		ext.Sets(),
		ext.TwoVarComprehensions(),
	}
	return append(envOpts, CustomFunctions()...)
}

// omitValue is a sentinel used to mark values that should be pruned after rendering.
// The template engine recognizes this sentinel and removes the containing field from output.
type omitValue struct{}

var omitSentinel = &omitValue{}

const omitErrMsg = "__OC_RENDERER_OMIT__"

// omitCELValue is a CEL value type that represents an omitted value.
//
// This internal type allows riti_omit() to return a valid CEL value (rather than an error)
// that can be safely used inside map literals and arrays. The template engine's post-processing
// phase detects the omitSentinel and removes the containing field, map key, or array element
// from the final rendered output.
//
// Implementation notes:
//   - ConvertToNative returns omitSentinel which the pruning logic recognizes
//   - Type() returns a custom "omit" type to distinguish from other CEL values
//   - Equal() only returns true when comparing two omitCELValue instances
//
// See CustomFunctions() documentation for usage examples.
type omitCELValue struct{}

var (
	omitCEL     = &omitCELValue{}
	omitTypeVal = cel.ObjectType("omit")
)

// CEL ref.Val interface implementation for omitCELValue
func (o *omitCELValue) ConvertToNative(typeDesc reflect.Type) (interface{}, error) {
	return omitSentinel, nil
}

func (o *omitCELValue) ConvertToType(typeVal ref.Type) ref.Val {
	return o
}

func (o *omitCELValue) Equal(other ref.Val) ref.Val {
	if _, ok := other.(*omitCELValue); ok {
		return types.True
	}
	return types.False
}

func (o *omitCELValue) Type() ref.Type {
	return omitTypeVal
}

func (o *omitCELValue) Value() interface{} {
	return omitSentinel
}

// CustomFunctions returns the CEL environment options for custom template functions.
//
// These functions provide additional capabilities beyond the standard CEL-go extensions,
// designed for use in CEL-based templates throughout OpenRiti. All custom functions use
// the "riti_" prefix to avoid potential conflicts with upstream CEL-go.
//
// # Available Functions
//
// riti_omit() - Remove fields, map keys, or array items from rendered output
//
// riti_merge(map1, map2, ...mapN) - Shallow merge of multiple maps
//
// riti_generate_name(...strings) - Generate valid Kubernetes resource names (≤253 chars)
//
// riti_dns_label(...strings) - Generate valid Kubernetes DNS label names (≤63 chars)
//
// riti_generate_name_limit(int, ...strings) - Generate valid Kubernetes names within a given length
//
// riti_hash(string) - Generate 8-character hash from input string
//
// # riti_omit() - Conditional Omission
//
// Returns a sentinel value that is removed during post-processing. Supports two use cases:
//
// Use Case 1: Remove entire fields from YAML/JSON structure
//
//	metadata:
//	  annotations: ${has(spec.annotations) ? spec.annotations : riti_omit()}
//	  labels:
//	    version: ${has(spec.version) ? spec.version : riti_omit()}
//
// Result when spec.annotations and spec.version are undefined:
//
//	metadata:
//	  labels: {}
//
// Use Case 2: Remove map keys or array items within CEL expressions
//
//	# Conditional map keys
//	labels: ${{"app": metadata.name, "env": has(spec.env) ? spec.env : riti_omit()}}
//
//	# Conditional array items
//	args: ${["--port=8080", spec.debug ? "--debug" : riti_omit(), "--log=info"]}
//
// # riti_merge() - Shallow Map Merge
//
// Merges multiple maps left-to-right, with later maps overriding earlier ones.
// IMPORTANT: This is a shallow merge - nested maps are replaced, not merged recursively.
//
//	# Basic merge
//	env: ${riti_merge(defaults, spec.env, environmentConfigs)}
//
//	# Inline map literals
//	resources: ${riti_merge({cpu: "100m", memory: "128Mi"}, spec.resources)}
//
//	# Variadic merge (3+ maps)
//	config: ${riti_merge(base, layer1, layer2, layer3)}
//
// Shallow merge behavior:
//
//	base = {resources: {cpu: "100m", memory: "128Mi"}, replicas: 1}
//	override = {resources: {cpu: "200m"}}
//	result = {resources: {cpu: "200m"}, replicas: 1}
//	# Note: memory is LOST because resources map was replaced entirely
//
// # riti_generate_name() - Kubernetes Name Generation
//
// Generates valid Kubernetes DNS subdomain names from arbitrary strings.
// Names are sanitized, truncated to 253 characters, and include an 8-character
// hash suffix for uniqueness.
//
//	# Variadic arguments
//	name: ${riti_generate_name(component.name, environment, "cache")}
//	# "payment-service", "prod", "cache" -> "payment-service-prod-cache-a1b2c3d4"
//
//	# Array input
//	name: ${riti_generate_name([metadata.namespace, metadata.name, "worker"])}
//
//	# Single string (sanitized)
//	name: ${riti_generate_name("My App!")}
//	# "My App!" -> "my-app-e5f6g7h8"
//
// Hash suffix ensures uniqueness even when inputs sanitize to the same string:
//
//	riti_generate_name("my-app")   -> "my-app-abc12345"
//	riti_generate_name("My App!")  -> "my-app-def67890"  # Different hash
//
// # riti_dns_label() - Kubernetes DNS Label Name Generation
//
// Same as riti_generate_name() but enforces a ≤63 character limit, suitable for
// Kubernetes DNS label names (e.g., hostname subdomain labels).
//
//	# Webapp hostname subdomain (≤63 chars)
//	hostnames:
//	  - ${riti_dns_label(endpointName, metadata.componentName, metadata.environmentName, metadata.componentNamespace)}.example.com
//
// # riti_generate_name_limit() - Kubernetes Name Generation with a Custom Length
//
// Same as riti_generate_name() but truncates to the length given as the first argument.
// The length must be at most 253 and leave one character and one hyphen per name part
// plus the 8-character hash; anything else is an evaluation error.
//
//	# CronJob names (≤52 chars)
//	name: ${riti_generate_name_limit(52, metadata.componentName, metadata.environmentName)}
//
//	# Array input
//	name: ${riti_generate_name_limit(52, [metadata.componentName, "backup"])}
//
// # riti_hash() - String Hashing
//
// Generates an 8-character hexadecimal hash from an input string using the FNV-32a
// algorithm. Useful for creating stable, deterministic identifiers or suffixes.
//
// The hash is deterministic - the same input always produces the same output:
//
//	riti_hash("test")  -> "4fdcca5d"  # Always produces this hash
//	riti_hash("test")  -> "4fdcca5d"  # Same input, same output
//
// All custom functions use the "riti_" prefix to avoid potential conflicts with upstream CEL-go.
//
// Any new riti_* function that does size-proportional work must also get a CallCost case in
// customFunctionCostEstimator below; otherwise cel-go meters it as O(1).
// maxDirectNameArgs is the maximum number of string parts passed directly to fixed-arity
// overloads of riti_generate_name, riti_dns_label, and riti_generate_name_limit without
// macro list-packing. Avoiding list-packing lets cel-go's static cost estimator pass each
// argument's ComputedSize directly to EstimateCallCost; calls with more than
// maxDirectNameArgs parts fall back to the list-packing macro.
const maxDirectNameArgs = 8

func variadicNameOverloads(prefix string, singleFn func([]string) ref.Val, listFn func(ref.Val) ref.Val) []cel.FunctionOpt {
	opts := make([]cel.FunctionOpt, 0, maxDirectNameArgs+1)
	opts = append(opts,
		cel.Overload(prefix+"_string",
			[]*cel.Type{cel.StringType},
			cel.StringType,
			cel.UnaryBinding(listFn),
		),
		cel.Overload(prefix+"_list",
			[]*cel.Type{cel.ListType(cel.StringType)},
			cel.StringType,
			cel.UnaryBinding(listFn),
		),
	)
	for n := 2; n <= maxDirectNameArgs; n++ {
		argTypes := make([]*cel.Type, n)
		for i := range argTypes {
			argTypes[i] = cel.StringType
		}
		opts = append(opts, cel.Overload(fmt.Sprintf("%s_%d", prefix, n),
			argTypes,
			cel.StringType,
			cel.FunctionBinding(func(values ...ref.Val) ref.Val {
				parts := make([]string, len(values))
				for i, v := range values {
					s, ok := v.Value().(string)
					if !ok {
						return types.MaybeNoSuchOverloadErr(v)
					}
					parts[i] = s
				}
				return singleFn(parts)
			}),
		))
	}
	return opts
}

func variadicNameLimitOverloads() []cel.FunctionOpt {
	opts := make([]cel.FunctionOpt, 0, maxDirectNameArgs+1)
	opts = append(opts,
		cel.Overload("riti_generate_name_limit_int_string",
			[]*cel.Type{cel.IntType, cel.StringType},
			cel.StringType,
			cel.BinaryBinding(generateK8sNameWithLimit),
		),
		cel.Overload("riti_generate_name_limit_int_list",
			[]*cel.Type{cel.IntType, cel.ListType(cel.StringType)},
			cel.StringType,
			cel.BinaryBinding(generateK8sNameWithLimit),
		),
	)
	for n := 2; n <= maxDirectNameArgs; n++ {
		argTypes := make([]*cel.Type, 1+n)
		argTypes[0] = cel.IntType
		for i := 1; i < len(argTypes); i++ {
			argTypes[i] = cel.StringType
		}
		opts = append(opts, cel.Overload(fmt.Sprintf("riti_generate_name_limit_int_%d", n),
			argTypes,
			cel.StringType,
			cel.FunctionBinding(func(values ...ref.Val) ref.Val {
				return generateK8sNameWithLimitVariadic(values[0], values[1:])
			}),
		))
	}
	return opts
}

func CustomFunctions() []cel.EnvOption {
	return []cel.EnvOption{
		cel.Macros(generateNameMacro, dnslabelMacro, generateNameLimitMacro, mergeMacro),
		cel.Function("riti_omit",
			cel.Overload("riti_omit", []*cel.Type{}, cel.DynType,
				cel.FunctionBinding(func(values ...ref.Val) ref.Val {
					return omitCEL
				}),
			),
		),
		cel.Function("riti_merge",
			cel.Overload("riti_merge_map_map",
				[]*cel.Type{cel.MapType(cel.StringType, cel.DynType), cel.MapType(cel.StringType, cel.DynType)},
				cel.MapType(cel.StringType, cel.DynType),
				cel.BinaryBinding(mergeMapFunction),
			),
		),
		cel.Function("riti_generate_name",
			variadicNameOverloads("riti_generate_name", generateK8sNameFromStrings, generateK8sName)...,
		),
		cel.Function("riti_dns_label",
			variadicNameOverloads("riti_dns_label", generateK8sDNSLabelFromStrings, generateK8sDNSLabel)...,
		),
		cel.Function("riti_generate_name_limit",
			variadicNameLimitOverloads()...,
		),
		cel.Function("riti_hash",
			cel.Overload("riti_hash_string", []*cel.Type{cel.StringType}, cel.StringType,
				cel.UnaryBinding(func(arg ref.Val) ref.Val {
					input, ok := arg.Value().(string)
					if !ok {
						return types.MaybeNoSuchOverloadErr(arg)
					}
					h := fnv.New32a()
					h.Write([]byte(input))
					return types.String(fmt.Sprintf("%08x", h.Sum32()))
				}),
			),
		),
	}
}

// mergeMapFunction implements the binary riti_merge() CEL function.
//
// Performs a shallow merge of two maps, with values from rhs overriding values from lhs.
// Nested maps are replaced entirely, not merged recursively.
//
// The mergeMacro expands variadic calls into nested binary calls:
//   - riti_merge(a, b, c) → riti_merge(riti_merge(a, b), c)
//
// See CustomFunctions() for detailed usage examples.
func mergeMapFunction(lhs, rhs ref.Val) ref.Val {
	result := make(map[string]any)
	if errVal := copyMapInto(result, lhs); errVal != nil {
		return errVal
	}
	if errVal := copyMapInto(result, rhs); errVal != nil {
		return errVal
	}

	// Convert back to CEL map type
	celResult := make(map[ref.Val]ref.Val, len(result))
	for k, v := range result {
		celResult[types.String(k)] = types.DefaultTypeAdapter.NativeToValue(v)
	}

	return types.NewDynamicMap(types.DefaultTypeAdapter, celResult)
}

func copyMapInto(dst map[string]any, src ref.Val) ref.Val {
	switch m := src.Value().(type) {
	case map[string]any:
		for k, v := range m {
			dst[k] = v
		}
		return nil
	case map[string]string:
		for k, v := range m {
			dst[k] = v
		}
		return nil
	case map[ref.Val]ref.Val:
		for k, v := range m {
			ks, ok := k.(types.String)
			if !ok {
				return types.NewErr("riti_merge requires string map keys, got %s", k.Type().TypeName())
			}
			dst[string(ks)] = v.Value()
		}
		return nil
	}
	mapper, ok := src.(traits.Mapper)
	if !ok {
		return types.MaybeNoSuchOverloadErr(src)
	}
	it := mapper.Iterator()
	for it.HasNext() == types.True {
		k := it.Next()
		ks, ok := k.(types.String)
		if !ok {
			return types.NewErr("riti_merge requires string map keys, got %s", k.Type().TypeName())
		}
		dst[string(ks)] = mapper.Get(k).Value()
	}
	return nil
}

// generateK8sNameFromStrings generates a valid Kubernetes resource name from arbitrary strings.
//
// Sanitizes input to follow DNS subdomain rules (lowercase alphanumeric, hyphens, dots),
// truncates to 253 characters, and appends an 8-character hash suffix for uniqueness.
//
// See CustomFunctions() for detailed usage examples.
func generateK8sNameFromStrings(parts []string) ref.Val {
	if len(parts) == 0 {
		return types.NewErr("riti_generate_name requires at least one name part")
	}
	result := kubernetes.GenerateK8sNameWithLengthLimit(kubernetes.MaxResourceNameLength, parts...)
	return types.String(result)
}

func generateK8sDNSLabelFromStrings(parts []string) ref.Val {
	if len(parts) == 0 {
		return types.NewErr("riti_dns_label requires at least one name part")
	}
	result := kubernetes.GenerateK8sNameWithLengthLimit(kubernetes.MaxLabelNameLength, parts...)
	return types.String(result)
}

func generateK8sDNSLabel(arg ref.Val) ref.Val {
	parts, ok := nameParts(arg)
	if !ok {
		return types.MaybeNoSuchOverloadErr(arg)
	}
	return generateK8sDNSLabelFromStrings(parts)
}

func generateK8sName(arg ref.Val) ref.Val {
	parts, ok := nameParts(arg)
	if !ok {
		return types.MaybeNoSuchOverloadErr(arg)
	}
	return generateK8sNameFromStrings(parts)
}

func generateK8sNameWithLimit(limitArg, partsArg ref.Val) ref.Val {
	parts, ok := nameParts(partsArg)
	if !ok {
		return types.MaybeNoSuchOverloadErr(partsArg)
	}
	return generateK8sNameWithLimitFromParts(limitArg, parts)
}

func generateK8sNameWithLimitVariadic(limitArg ref.Val, partArgs []ref.Val) ref.Val {
	parts := make([]string, len(partArgs))
	for i, v := range partArgs {
		s, ok := v.Value().(string)
		if !ok {
			return types.MaybeNoSuchOverloadErr(v)
		}
		parts[i] = s
	}
	return generateK8sNameWithLimitFromParts(limitArg, parts)
}

func generateK8sNameWithLimitFromParts(limitArg ref.Val, parts []string) ref.Val {
	limit, ok := limitArg.(types.Int)
	if !ok {
		return types.MaybeNoSuchOverloadErr(limitArg)
	}
	if len(parts) == 0 {
		return types.NewErr("riti_generate_name_limit requires at least one name part")
	}
	minLimit := kubernetes.MinK8sNameLength(len(parts))
	if int64(limit) < int64(minLimit) || int64(limit) > kubernetes.MaxResourceNameLength {
		return types.NewErr("riti_generate_name_limit: maxLength %d is outside [%d, %d] for %d name part(s)",
			int64(limit), minLimit, kubernetes.MaxResourceNameLength, len(parts))
	}
	return types.String(kubernetes.GenerateK8sNameWithLengthLimit(int(limit), parts...))
}

// nameParts extracts string parts from a string or list argument.
// Returns ok=false for unsupported non-string, non-list types (e.g. dyn int/map).
func nameParts(arg ref.Val) ([]string, bool) {
	switch v := arg.Value().(type) {
	case string:
		return []string{v}, true
	case []string:
		return v, true
	case []ref.Val:
		parts := make([]string, 0, len(v))
		for _, item := range v {
			if str, ok := item.Value().(string); ok {
				parts = append(parts, str)
			}
		}
		return parts, true
	case []any:
		parts := make([]string, 0, len(v))
		for _, item := range v {
			if str, ok := item.(string); ok {
				parts = append(parts, str)
			}
		}
		return parts, true
	default:
		if lister, ok := arg.(traits.Lister); ok {
			n := collectionLen(lister)
			parts := make([]string, 0, max(n, 0))
			for i := int64(0); i < n; i++ {
				if str, ok := lister.Get(types.Int(i)).Value().(string); ok {
					parts = append(parts, str)
				}
			}
			return parts, true
		}
		return nil, false
	}
}

// generateNameMacro packs 0 or >maxDirectNameArgs arguments into a list for riti_generate_name.
// Calls with 1..maxDirectNameArgs arguments pass directly to fixed-arity overloads.
var generateNameMacro = cel.GlobalVarArgMacro("riti_generate_name",
	func(eh parser.ExprHelper, target ast.Expr, args []ast.Expr) (ast.Expr, *common.Error) {
		switch {
		case len(args) == 0:
			return eh.NewCall("riti_generate_name", eh.NewList()), nil
		case len(args) <= maxDirectNameArgs:
			return nil, nil
		default:
			return eh.NewCall("riti_generate_name", eh.NewList(args...)), nil
		}
	})

// dnslabelMacro packs 0 or >maxDirectNameArgs arguments into a list for riti_dns_label.
// Calls with 1..maxDirectNameArgs arguments pass directly to fixed-arity overloads.
var dnslabelMacro = cel.GlobalVarArgMacro("riti_dns_label",
	func(eh parser.ExprHelper, target ast.Expr, args []ast.Expr) (ast.Expr, *common.Error) {
		switch {
		case len(args) == 0:
			return eh.NewCall("riti_dns_label", eh.NewList()), nil
		case len(args) <= maxDirectNameArgs:
			return nil, nil
		default:
			return eh.NewCall("riti_dns_label", eh.NewList(args...)), nil
		}
	})

// generateNameLimitMacro packs >maxDirectNameArgs name parts into a list after the length limit.
// Calls with 1..maxDirectNameArgs name parts pass directly to fixed-arity overloads.
var generateNameLimitMacro = cel.GlobalVarArgMacro("riti_generate_name_limit",
	func(eh parser.ExprHelper, target ast.Expr, args []ast.Expr) (ast.Expr, *common.Error) {
		switch {
		case len(args) <= 1:
			return nil, &common.Error{
				Message: "riti_generate_name_limit requires a length limit and at least one name part",
			}
		case len(args) <= 1+maxDirectNameArgs:
			return nil, nil
		default:
			return eh.NewCall("riti_generate_name_limit", args[0], eh.NewList(args[1:]...)), nil
		}
	})

// mergeMacro enables variadic syntax for riti_merge in templates.
//
// This macro transforms variadic calls into nested binary calls that chain the merges:
//   - riti_merge(a, b) → passes through unchanged (binary function handles it)
//   - riti_merge(a, b, c) → riti_merge(riti_merge(a, b), c)
//   - riti_merge(a, b, c, d) → riti_merge(riti_merge(riti_merge(a, b), c), d)
//
// This allows template authors to merge multiple maps in a single call:
//
//	${riti_merge(defaults, component.spec, env.overrides)}
//
// The merge is left-associative, meaning later arguments override earlier ones.
var mergeMacro = cel.GlobalVarArgMacro("riti_merge",
	func(eh parser.ExprHelper, target ast.Expr, args []ast.Expr) (ast.Expr, *common.Error) {
		switch len(args) {
		case 0, 1:
			// Need at least 2 arguments for merge
			return nil, &common.Error{
				Message: "riti_merge requires at least 2 arguments",
			}
		case 2:
			// Binary call: no macro expansion needed, pass through to function
			return nil, nil
		default:
			// Variadic call: chain merges left-to-right
			// riti_merge(a, b, c, d) becomes riti_merge(riti_merge(riti_merge(a, b), c), d)
			result := eh.NewCall("riti_merge", args[0], args[1])
			for i := 2; i < len(args); i++ {
				result = eh.NewCall("riti_merge", result, args[i])
			}
			return result, nil
		}
	})

// customFunctionCostEstimator meters riti_* custom functions by traversed bytes/entries.
// Dispatches by function name because DynType inputs can bypass overload resolution.
type customFunctionCostEstimator struct{}

func (customFunctionCostEstimator) CallCost(function, _ string, args []ref.Val, _ ref.Val) *uint64 {
	cost := uint64(1)

	switch function {
	case "riti_hash":
		if len(args) > 0 {
			cost = saturatingAdd(cost, traversalCost(stringBytes(args[0])))
		}

	case "riti_generate_name", "riti_dns_label":
		if len(args) == 1 {
			cost = saturatingAdd(cost, nameInputCost(args[0]))
		} else if len(args) > 1 {
			cost = saturatingAdd(cost, nameSliceCost(args))
		}

	case "riti_generate_name_limit":
		if len(args) == 2 {
			cost = saturatingAdd(cost, nameInputCost(args[1]))
		} else if len(args) > 2 {
			cost = saturatingAdd(cost, nameSliceCost(args[1:]))
		}

	case "riti_merge":
		for _, arg := range args {
			cost = saturatingAdd(cost, collectionSize(arg))
		}

	default:
		return nil
	}

	return &cost
}

// CustomFunctionCostEstimator returns the runtime ActualCostEstimator for custom riti_* functions.
func CustomFunctionCostEstimator() interpreter.ActualCostEstimator {
	return customFunctionCostEstimator{}
}

// CustomFunctionCostOptions installs runtime cost metering for custom riti_* functions.
func CustomFunctionCostOptions() []cel.ProgramOption {
	return []cel.ProgramOption{cel.CostTracking(customFunctionCostEstimator{})}
}

func traversalCost(size uint64) uint64 {
	return uint64(math.Ceil(float64(size) * common.StringTraversalCostFactor))
}

// nameSliceCost charges direct multi-arg calls identically to list calls: entry count plus bytes.
func nameSliceCost(args []ref.Val) uint64 {
	var bytes uint64
	for _, arg := range args {
		bytes = saturatingAdd(bytes, stringBytes(arg))
	}
	return saturatingAdd(uint64(len(args)), traversalCost(bytes))
}

// Lists cost by both entry count and bytes: even empty strings require iteration and allocation.
func nameInputCost(val ref.Val) uint64 {
	if lister, ok := val.(traits.Lister); ok {
		n := collectionLen(lister)
		var bytes uint64
		for i := int64(0); i < n; i++ {
			bytes = saturatingAdd(bytes, stringBytes(lister.Get(types.Int(i))))
		}
		return saturatingAdd(collectionSize(lister), traversalCost(bytes))
	}
	return traversalCost(stringBytes(val))
}

// CEL's string size is a rune count; these functions traverse bytes, so use the native string.
func stringBytes(val ref.Val) uint64 {
	s, _ := val.Value().(string)
	return uint64(len(s))
}

func collectionSize(val ref.Val) uint64 {
	n := collectionLen(val)
	if n < 0 {
		return 0
	}
	return uint64(n)
}

// collectionLen reports a collection's entry count as CEL's own int64 size, so it indexes a
// Lister without a further conversion. Anything that cannot be sized reports -1, which reads
// as an empty collection to both the loop above and collectionSize.
func collectionLen(val ref.Val) int64 {
	sz, ok := val.(traits.Sizer)
	if !ok {
		return -1
	}
	n, ok := sz.Size().(types.Int)
	if !ok {
		return -1
	}
	return int64(n)
}

// saturatingAdd adds two costs without wrapping. A wrapped total would read as a tiny cost
// and let the very evaluation the guard exists to stop run unmetered.
func saturatingAdd(a, b uint64) uint64 {
	if a > math.MaxUint64-b {
		return math.MaxUint64
	}
	return a + b
}

var _ interpreter.ActualCostEstimator = customFunctionCostEstimator{}
