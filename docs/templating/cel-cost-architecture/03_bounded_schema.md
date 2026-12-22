# BoundedSchema, copy semantics, and bound propagation

This page explains how `schema.BoundedSchema` unifies schema projections in Layer 2, how `InjectDefaultBounds` applies opt-in defaults, and how bounds flow into `DeclType` without unnecessary deep copies. For exact default numbers and Helm flags, see [[01_reference]].

## How bounds reach `DeclType`

```mermaid
flowchart TD
    subgraph Sources["1. Bound sources"]
        Author["Author openAPIV3Schema<br/>(spec.parameters and environmentConfigs)"]
        Helm["Helm values.yaml (null defaults) to CLI flags or env<br/>--schema-defaults-enabled, max-items, max-properties, max-length"]
        CRD["Embedded Workload CRD YAML<br/>config/crd/bases/openchoreo.dev_workloads.yaml"]
        Const["Platform constants<br/>internal/limits/limits.go"]
    end

    Helm -->|cmd/main.go and cmd/openchoreo-api/main.go| SD["limits.SchemaDefaults<br/>(passed explicitly, zero globals)"]
    Author -->|unmarshal raw bytes| Bound["schema.NewBoundedSection(section, cfg)<br/>ResolveRefs and InjectDefaultBounds"]
    SD -->|explicit cfg arg| Bound
    Bound -->|b.Structural()| Struct["*apiextschema.Structural<br/>ValueValidation.{MaxItems,MaxProperties,MaxLength}"]
    Struct -->|NormalizeForCEL and<br/>PropagateStructuralBounds| DT1["*apiservercel.DeclType<br/>(parameters and environmentConfigs)"]

    CRD -->|init() mustExtractWorkloadCRDBounds| WCB["decltype.workloadBounds"]
    Const --> Reflect["decltype.FromGoType and ExtractFields<br/>applyFieldBounds()"]
    WCB --> Reflect
    Reflect --> DT2["*apiservercel.DeclType<br/>(metadata, workload, endpoints, workflow)"]

    DT1 --> Roots["roots map[string]*DeclType<br/>to cost.NewSpecEstimator(roots)"]
    DT2 --> Roots
```

## What `schema.BoundedSchema` is

`BoundedSchema` (`internal/schema/bounded.go`) is a short-lived, per-request in-memory representation for one `SchemaSection` (with no mutex). It resolves `$ref` and `$defs` once, runs `InjectDefaultBounds` once when `cfg.Enabled` is `true`, and derives three projections lazily from that single map:

- `Raw()` returns a deep copy of the resolved map, preserving `x-*` vendor extensions.
- `JSONSchema()` returns `*extv1.JSONSchemaProps` with sorted required fields.
- `Structural()` strips non-`x-kubernetes-*` vendor extensions and converts the map into `*apiextschema.Structural`.
- `ValidateStrictFields()` strips vendor extensions from the already-resolved map, marshals it once, and strict-decodes into `extv1.JSONSchemaProps` to reject unknown fields without re-unmarshaling or re-running `ResolveRefs`.
- `Applied()` returns `[]AppliedDefaultBound` listing every injected field path.

Because all three projections read the same resolved map, release-webhook instance validation, `openchoreo-api` schema responses, and static CEL cost estimation see identical bounds for a given `limits.SchemaDefaults`. Thin helpers in `internal/schema/openapiv3.go` and `internal/schema/definition.go` (`SectionToRawJSONSchema`, `SectionToJSONSchema`, `ResolveSectionToStructural`, `ResolveSectionToBundle`) accept `cfg limits.SchemaDefaults` explicitly and delegate to `NewBoundedSchema` or `NewBoundedSection`.

## Copy and mutation semantics

Cost estimation does not deep-copy the CRD or call `DeepCopyMap` per expression.

| Step | Code location | Copy or in-place | Reason |
|---|---|---|---|
| 1. Read CRD schema | `internal/schema/definition.go` (`unmarshalSectionSchema`) | Fresh `map[string]any` from `json.Unmarshal` | Stored CRD `RawExtension.Raw` bytes are never mutated. |
| 2. Resolve `$ref` and `$defs` | `internal/schema/bounded.go` (`ResolveRefs`) | Fresh resolved map | Input `rawSchema` is never mutated. |
| 3. Inject default bounds | `internal/schema/bounded.go` (`InjectDefaultBounds`) | In-place on `resolved` | Safe because `ResolveRefs` returned a freshly allocated map. |
| 4. `BoundedSchema.Raw()` | `internal/schema/bounded.go` | `clone.DeepCopyMap(e.raw)` | Prevents API callers from mutating cached `e.raw`. Webhooks and costing do not call `Raw()`. |
| 5. `BoundedSchema.Structural()` | `internal/schema/bounded.go` | JSON marshal to `NewStructural` (cached) | Converts `e.raw` once per `BoundedSchema`. |
| 6. `NormalizeForCEL(s)` | `internal/validation/schemautil/decltype_builder.go` | Shallow clone of `Structural`, `ValueValidation`, and modified `Properties` maps | Protects the caller's `*Structural` without a full deep copy. |
| 7. `forEach` and Pass-1 recorder | `internal/validation/cost/decltype_estimator.go` | `withRootType` shallow-copies top-level `rootTypes`. `withRecorder` shares `rootTypes` read-only. | Avoids tree cloning per CEL expression. |

## `InjectDefaultBounds` rules (`internal/schema/bounds.go`)

- Runs only when `cfg.Enabled` is `true` and skips any bound `<= 0`. Never invents its own fallback numbers.
- Never overwrites author-declared bounds (`s["max*"] == nil` and `!hasAllOfBound(s, "max*")`).
- Skips `additionalProperties: false`, struct objects with declared `properties` and no `additionalProperties`, typed `enum` strings, fixed-length string formats (`date`, `date-time`, `duration`), and canonical `x-kubernetes-int-or-string` `anyOf` branches.
- Handles tuple `items` (`[]any`), hybrid objects (`cfg.MaxProperties + len(properties)`), and `min*` clamping (`max >= min`).
- Composition: `oneOf` and `anyOf` branches (including nested unions via `injectCompositionBoundsWithInherited`) inherit enclosing bounds and do not treat predicate-only branches under typed parents as untyped `{}`.
- `schemautil.aggregateBoundWarnings` (`internal/validation/schemautil/extract.go`) collapses `eff.Applied()` into at most one admission warning (`<= 240 B`, UTF-8-safe) per template.

For open and deferred issues, see [[07_issue_tracker]].
