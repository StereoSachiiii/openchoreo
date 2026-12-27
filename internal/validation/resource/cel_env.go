// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package resource

import (
	"fmt"
	"maps"
	"reflect"

	"github.com/google/cel-go/cel"
	apiextschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	apiservercel "k8s.io/apiserver/pkg/cel"

	"github.com/openriti-platform/openriti/internal/limits"
	resourcepipeline "github.com/openriti-platform/openriti/internal/pipeline/resource"
	"github.com/openriti-platform/openriti/internal/validation/decltype"
	"github.com/openriti-platform/openriti/internal/validation/schemautil"
)

// schemaBasedFields are populated from user-provided schemas, not reflection.
// They are skipped during ExtractFields and declared separately based on the
// parameters / environmentConfigs schemas on the ResourceType being validated.
var schemaBasedFields = map[string]bool{
	"parameters":         true,
	"environmentConfigs": true,
}

// resourceContextFields are the CEL variables declared from the pipeline's
// BaseContext via reflection. Mirrors internal/validation/component.cel_env's
// componentContextFields: the single source of truth for the CEL surface lives
// on the pipeline's BaseContext type.
var resourceContextFields = decltype.ExtractFields(
	reflect.TypeFor[resourcepipeline.BaseContext](),
	schemaBasedFields,
)

// SchemaOptions provides schema configuration for resource CEL environment building.
// Mirrors internal/validation/component.SchemaOptions; defined here to keep the
// resource validation package self-contained.
type SchemaOptions struct {
	ParametersSchema         *apiextschema.Structural
	EnvironmentConfigsSchema *apiextschema.Structural
	ListsRangeLimit          int64
}

// BuildResourceCELEnv creates a schema-aware CEL environment for ResourceType
// and ClusterResourceType validation. The base env exposes metadata,
// parameters, environmentConfigs, and dataplane as top-level variables.
// applied.<id> is intentionally not in scope; ExtendEnvWithApplied layers it
// on for outputs and readyWhen validation.
func BuildResourceCELEnv(opts SchemaOptions) (*cel.Env, error) {
	env, _, _, err := BuildResourceCELEnvWithRoots(opts)
	return env, err
}

// BuildResourceCELEnvWithRoots creates a schema-aware base CEL environment and returns
// its matching DeclTypeProvider and roots map (without applied; call
// ExtendEnvWithAppliedWithRoots to layer applied in scope).
func BuildResourceCELEnvWithRoots(opts SchemaOptions) (*cel.Env, *apiservercel.DeclTypeProvider, map[string]*apiservercel.DeclType, error) {
	baseEnv, err := schemautil.BaseCELEnv(opts.ListsRangeLimit)
	if err != nil {
		return nil, nil, nil, err
	}

	return schemautil.BuildCELEnv(schemautil.EnvSpec{
		BaseEnv: baseEnv,
		Schemas: []schemautil.NamedSchema{
			{Name: "parameters", Schema: opts.ParametersSchema, TypeName: "Parameters"},
			{Name: "environmentConfigs", Schema: opts.EnvironmentConfigsSchema, TypeName: "EnvironmentConfigs"},
		},
		ContextFields: resourceContextFields,
	})
}

func newAppliedDeclTypes(maxEntries int64) (*apiservercel.DeclType, *apiservercel.DeclType) {
	if maxEntries < 0 {
		maxEntries = 0
	}
	appliedEntryType := apiservercel.NewObjectType("AppliedEntry", map[string]*apiservercel.DeclField{
		"status": apiservercel.NewDeclField("status", apiservercel.DynType, true, nil, nil),
	})
	appliedType := apiservercel.NewMapType(
		decltype.StringTypeWithLimit(limits.MaxKubernetesNameLength),
		appliedEntryType,
		maxEntries,
	)
	return appliedEntryType, appliedType
}

// ExtendEnvWithApplied returns a new env with applied in scope as
// map<string, AppliedEntry>. AppliedEntry has a single Dyn-typed status field;
// the schema beneath status is not type-checked because operators populate it
// freely. Verifying that an applied.<id> reference matches a declared
// resources[].id is a separate AST-walk concern handled by the caller.
func ExtendEnvWithApplied(env *cel.Env) (*cel.Env, error) {
	appliedEnv, _, _, err := ExtendEnvWithAppliedWithRoots(env, nil, 0)
	return appliedEnv, err
}

// ExtendEnvWithAppliedWithRoots extends env with applied (map<string, AppliedEntry>)
// and returns the extended env, the AppliedEntry provider overlay, and a cloned roots
// map containing "applied" bounded to maxEntries (e.g., len(spec.Resources)).
func ExtendEnvWithAppliedWithRoots(
	env *cel.Env,
	baseRoots map[string]*apiservercel.DeclType,
	maxEntries int64,
) (*cel.Env, *apiservercel.DeclTypeProvider, map[string]*apiservercel.DeclType, error) {
	appliedEntryType, appliedType := newAppliedDeclTypes(maxEntries)

	// Only the named Object value type goes through the DeclTypeProvider.
	// The map wrapper is constructed inline at the cel.Type level: registering
	// a fresh apiservercel.MapType against an env that already carries
	// map<string, string> (from metadata.labels / metadata.annotations) would
	// trigger "type map definition differs between CEL environment and type
	// provider" because the provider tries to redefine the unnamed map type.
	provider := apiservercel.NewDeclTypeProvider(appliedEntryType)
	providerOpts, err := provider.EnvOptions(env.CELTypeProvider())
	if err != nil {
		return nil, nil, nil, fmt.Errorf("create applied type provider: %w", err)
	}

	opts := make([]cel.EnvOption, 0, 1+len(providerOpts))
	opts = append(opts, cel.Variable("applied", cel.MapType(cel.StringType, appliedEntryType.CelType())))
	opts = append(opts, providerOpts...)

	extended, err := env.Extend(opts...)
	if err != nil {
		return nil, nil, nil, err
	}

	var roots map[string]*apiservercel.DeclType
	if baseRoots != nil {
		roots = maps.Clone(baseRoots)
		roots["applied"] = appliedType
	}

	return extended, provider, roots, nil
}
