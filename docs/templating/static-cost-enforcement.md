# Static CEL Cost Enforcement

Runtime guards (see [CEL Cost Enforcement (Runtime)](./cost-enforcement.md)) stop an
expensive template render from exhausting controller CPU or memory, but they fire late —
during reconciliation, after the template CR is already stored. Static admission cost
estimation closes that feedback loop by computing a worst-case `cel-go` cost estimate
(`checker.Cost`) at `CREATE` and `UPDATE` across all 10 template CRDs:

- `ComponentType`, `ClusterComponentType`
- `Trait`, `ClusterTrait`
- `EndpointType`, `ClusterEndpointType`
- `ResourceType`, `ClusterResourceType`
- `Workflow`, `ClusterWorkflow`

```mermaid
flowchart LR
    Sub["Template CR submitted"] --> WH["Admission webhook"]
    WH --> Est["Static worst-case CEL cost estimate"]
    Est --> Check{"Over budget?"}
    Check -->|No| Admit["Admit"]
    Check -->|Yes| Mode{"celCostMode?"}
    Mode -->|warn| Warn["Admit with Warning headers"]
    Mode -->|enforce| Deny["Reject (403) with field path and fix"]
```

---

## Why static cost estimation (instead of schema-only caps)

Requiring `maxItems` / `maxProperties` on every schema field without estimating CEL cost
is not enough:

- **Bounded lists still allow $O(N^2)$ / $O(N^3)$ DoS:** Even with `maxItems: 500`, a nested
  comprehension or a `forEach` wrapping `.map()` reaches tens of millions of iterations.
- **Schema-less expressions bypass schema checks:** `lists.range(2000).map(...)`, chained
  string concatenation, `split()`, regex `matches()`, and `riti_hash` inside loops burn CPU
  without referencing `spec.parameters`.
- **Platform context has no author schema:** Templates can iterate `configurations.configs.envs`
  (`2,048`), `workload.endpoints` (`128`), or `metadata.annotations` (`88,704`).
- **Per-field caps miss template-wide fan-out:** Twenty-five resources each looping over a
  `maxItems: 500` list pass per-field checks but materialize `12,500` objects (exceeding the
  `10,000` render cap).
- **No false positives on `O(1)` pass-through:** Copying `${parameters.args}` into a
  container spec does not iterate the list. Static estimation admits pass-through fields
  silently and asks for `maxItems` only when an expression actually breaches budget.

---

## End-to-end architecture

```mermaid
flowchart LR
    Helm["Helm values.yaml<br/>(null defaults -> Go built-ins or env)"] -->|CLI flags| Bin["cmd/main.go &<br/>cmd/openriti-api/main.go"]
    Bin -->|CELExecutionLimits + SchemaDefaults| WH["10 Template Webhooks +<br/>3 Release Webhooks"]
    Bin -->|SchemaDefaults| API["openriti-api<br/>8 Schema Services"]
    CR["Template CR<br/>(CREATE / UPDATE)"] --> WH
    WH --> Extract["schemautil.ExtractAndValidateSchemas<br/>& ExtractSchemasStrict"]
    Extract --> Eff["schema.BoundedSchema<br/>ResolveRefs + InjectDefaultBounds"]
    Eff --> Decl["schemautil.SchemaToDeclType<br/>+ decltype.ExtractFields"]
    Decl --> Dom["Domain Estimators<br/>component / endpoint / resource / workflow"]
    Dom --> Cost["internal/validation/cost/<br/>SpecEstimator + declTypeCostEstimator"]
    Cost --> Check["WebhookCostChecker<br/>1s Watchdog + 4-Pass Ratchet + Mode"]
    Check -->|Admit / Warn / Reject| K8s["Kubernetes API Server"]
    K8s -->|Reconcile| RT["Runtime Guards<br/>internal/template/ (CostBudget + forEach cap)"]
```

### Package map

| Package | Responsibility |
|---|---|
| `internal/limits/` | Pure value types and defaults (`CELExecutionLimits`, `SchemaDefaults`, platform bounds); zero globals. |
| `internal/config/` | Shared `FlagSchemaDefaults*` CLI flag constants used by both binaries. |
| `internal/schema/` | `$ref` resolution, opt-in `InjectDefaultBounds`, `BoundedSchema` projection, `DefaultBoundsRejectionSuffix`. |
| `internal/validation/decltype/` | Go struct reflection and embedded Workload CRD bounds into CEL `DeclType` trees. |
| `internal/validation/schemautil/` | Structural schema extraction, aggregated bound warnings, `NormalizeForCEL`, `SchemaToDeclType`. |
| `internal/validation/cost/` | `SpecEstimator`, `declTypeCostEstimator`, `EnvOptions()`, `MissingBounds`, UPDATE ratchet, `WebhookCostChecker`. |
| `internal/validation/{component,endpoint,resource,workflow}/` | Per-kind CEL environments and domain estimators. |
| `internal/webhook/*/` | 10 template webhooks (cost + schema) and 3 release webhooks (`ComponentRelease`, `ResourceRelease`, `EndpointRelease`). |
| `internal/openriti-api/` | `koanf` config and 8 schema-serving API services wired with `cfg.SchemaDefaults`. |

---

## Hard ceilings and enforcement modes

Built-in ceilings live in `internal/limits/limits.go` and `internal/validation/cost/webhook_checker.go`:

| Limit | Constant | Default |
|---|---|---|
| Single CEL expression | `DefaultCELExpressionLimit` | `2,000,000` |
| Cumulative render budget | `ReconcileBudget` (`factor * exprLimit`) | `2,000,000` (`factor = 1`, overflow-saturated) |
| Runtime per-loop `forEach` cap | `DefaultCELForEachItemLimit` | `100` (runtime-only; preserves upstream `main` cap) |
| Render-wide `forEach` cap | `DefaultCELForEachLimit` | `10,000` (enforced statically at admission and at runtime) |
| JSON Patch operations cap | `DefaultCELPatchLimit` | `10,000` (enforced statically on traits + at runtime) |
| `lists.range` cap | `DefaultCELListsRangeLimit` | `10,000` |
| Webhook watchdog timeout | `DefaultCostTimeout` | `1s` (shared across `estimateNew` + lazy `estimateOld` on `UPDATE`) |
| Webhook concurrency | `DefaultMaxConcurrentPerWebhook` / `DefaultMaxConcurrentEstimations` | `2` per webhook inside `4` pod-wide (`200ms` acquire -> `429 TooManyRequests`) |

### Admission modes (`--cel-cost-mode` / `CEL_COST_MODE`)

| Mode | Budget, render-cap, or patch-cap breach | Watchdog timeout, full semaphore, or panic |
|---|---|---|
| `warn` *(default)* | Admitted with UTF-8-safe split Warning headers (`<= 240 B/line`, `<= 3,800 B` total) + structured log | Admitted with `"CEL cost analysis skipped: ..."` warning |
| `enforce` | Rejected (`403 Forbidden`) with field path and remediation | Rejected (`429 TooManyRequests` on semaphore timeout; error on timeout/panic) |
| `off` | Cost estimation skipped (schema `boundWarnings` still emitted if `schemaDefaults.enabled=true`) | N/A |

### Prometheus metrics

`WebhookCostChecker` registers two metrics on the controller-runtime registry:

| Metric | Type | Labels / Buckets |
|---|---|---|
| `openriti_cel_cost_validation_total` | Counter | `kind`, `mode` (`warn`, `enforce`), `outcome` (`within_budget`, `over_budget`, `ratcheted`, `throttled`, `timeout`, `error`) |
| `openriti_cel_cost_validation_duration_seconds` | Histogram | `kind`; buckets `0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1.0, 2.0` s |

Alert on `outcome=~"over_budget|throttled|timeout|error"` while running in `warn` mode before switching to `enforce`.

---

## Request flows and UPDATE ratchet

### CREATE flow

Existing OpenAPI and CEL syntax validation runs first. Static cost estimation runs only if
structural validation passes.

```mermaid
flowchart TD
    Apply["kubectl apply"] --> API["kube-apiserver"]
    API --> Val["Validator.ValidateCreate"]
    Val --> Struct{"Schema & CEL syntax valid?"}
    Struct -->|No| Err422["Return 422 Invalid"]
    Struct -->|Yes| Off{"mode == off?"}
    Off -->|Yes| AdmitOff["Admit"]
    Off -->|No| Checker["WebhookCostChecker.CheckCreate<br/>(1s watchdog, 2/kind in 4/pod sem)"]
    Checker --> Dom["Domain estimator -> SpecEstimator.Result()"]
    Dom --> Verdict{"Verdict?"}
    Verdict -->|WITHIN BUDGET| AdmitOK["Admit"]
    Verdict -->|OVER BUDGET| Mode{"Mode?"}
    Mode -->|warn| AdmitWarn["Admit with split Warning headers"]
    Mode -->|enforce| Deny["Deny (403) with diagnostics"]
```

### UPDATE flow and 4-pass non-increasing ratchet

Existing over-budget templates remain updatable as long as an edit does not introduce a new
violation or worsen an existing one. `CheckUpdate` holds one semaphore slot pair and one
shared `1s` deadline across both `estimateNew` and lazy `estimateOld`.

```mermaid
flowchart TD
    Upd["Validator.ValidateUpdate"] --> Term{"Terminating and spec unchanged?"}
    Term -->|Yes| AdmitTerm["Admit immediately (finalizer safe)"]
    Term -->|No| Struct{"Schema & CEL syntax valid?"}
    Struct -->|No| Err422["Return 422 Invalid"]
    Struct -->|Yes| Unchanged{"Spec unchanged?"}
    Unchanged -->|Yes| AdmitNoop["Admit and skip cost check"]
    Unchanged -->|No| Off{"mode == off?"}
    Off -->|Yes| AdmitOff["Admit"]
    Off -->|No| EstNew["Estimate new object"]
    EstNew --> NewOK{"WITHIN BUDGET?"}
    NewOK -->|Yes| AdmitOK["Admit (old object never parsed)"]
    NewOK -->|No| EstOld["Lazily extract (ExtractSchemasStrict) & estimate old object"]
    EstOld --> Reg{"4-pass Regressions found?"}
    Reg -->|No| Ratchet["Admit with ratchet warning (even in enforce)"]
    Reg -->|Yes| Mode{"Mode?"}
    Mode -->|warn| WarnReg["Admit with warning (regressed violations only)"]
    Mode -->|enforce| DenyReg["Deny (403, regressed violations only)"]
```

`TemplateEstimate.Regressions(prev)` (`internal/validation/cost/types.go`) covers all four
violation kinds (`EXPR_OVER_BUDGET`, `RENDER_CAP`, `PATCH_CAP`, `TOTAL_BUDGET`):

1. **Pass 1:** Exact `(Key, Expression, Actual)` (untouched violations and unchanged singletons).
2. **Pass 2:** Exact `(Expression, Actual)` for `EXPR_OVER_BUDGET` (shifted untouched expressions).
3. **Pass 3:** Exact `Key` for singleton caps (`template:budget`, `template:renderCap`, `template:patchCap`).
4. **Pass 4:** Sorted-descending cost dominance on remaining `EXPR_OVER_BUDGET` items (`len(cur) <= len(prev)` and `cur[k].Actual <= prev[k].Actual` for all `k`), so list shifts, reorders, simultaneous shift + edit, and resource renames never cause false regressions. When a regression exists, exact `Key` matching runs first before descending fallback so in-place edits keep accurate blame.

Any unmatched violation or violation with `Actual > prev.Actual` is a regression. Moving
from `math.MaxUint64` (`"unbounded"`) to any finite cost counts as progress. When both old
and new totals saturate at `math.MaxUint64`, `(UnboundedCount, BoundedTotalCost)` is
compared lexicographically so fixing one of several unbounded expressions or loops is always
allowed even as `BoundedTotalCost` increases.

---

## Size bound resolution (KEP-2876 model)

`declTypeCostEstimator` resolves collection and string bounds from four sources:

```mermaid
flowchart TD
    Field["Field in CEL expression"] --> Kind{"Schema or platform field?"}

    Kind -->|Schema: parameters / environmentConfigs| HasBound{"Author set maxItems / maxProperties / maxLength?"}
    HasBound -->|Yes| Clamp["Use author bound (clamped to 3 MiB)"]
    HasBound -->|No| L2{"schemaDefaults.enabled and parameters?"}
    L2 -->|Yes| Inject["Inject 500 items / 500 props / 32,768 chars"]
    L2 -->|No| Fallback["1.5 MiB physical fallback + record MissingBound"]

    Kind -->|Platform field| Known{"Bound in Workload CRD or limits.go?"}
    Known -->|Yes| UsePlat["Use CRD or limits.go bound"]
    Known -->|No| Unb{"Workflow metadata.labels or unpathed collection?"}
    Unb -->|Yes| FailClosed["Fail closed to math.MaxUint64 (unbounded)"]
    Unb -->|No| Generic["253 chars (strings), 2,500 (context slices/maps & resource.*), 100 (externalRefs/applied)"]
```

1. **Author OpenAPI v3 bounds (`parameters` / `environmentConfigs`).** `PropagateStructuralBounds`
   copies `maxItems`, `maxProperties`, and `maxLength` onto `DeclType.MaxElements` (resetting
   omitted bounds to `0`, except enums and fixed string formats `date`, `date-time`,
   `duration`). Explicit bounds are clamped against `maxDeclaredObjectSizeBytes` (`3 MiB`).
2. **Missing-bound fallback (`1.5 MiB`).** When `MaxElements == 0` and `schemaDefaults` is
   disabled, schema fields fall back to the physical 1.5 MiB etcd payload ceiling
   (`MaxObjectSizeBytes = 1,572,864`: `524,287` list items, `314,572` map entries, or
   `1,572,862` chars) and record a `MissingBound` with the exact YAML path. Copy-through
   (`O(1)`) expressions still pass silently; iterating an unbounded collection exceeds
   `2,000,000` and reports the missing OpenAPI keyword.
3. **Platform & embedded Workload CRD bounds (`internal/validation/decltype/reflect.go`, `internal/limits/platform_bounds.go`).**
   Workload CRD bounds are extracted from embedded `config/crd/bases/openriti.dev_workloads.yaml`
   at `init()`:
   - `workload.container.image`: `1,024` chars; `command`: `128` items; `args`: `512` items
   - `workload.container.env` / `configurations.configs.envs` / `configurations.secrets.envs`: `2,048` items (base Workload `1,024` + ReleaseBinding `workloadOverrides` `1,024`)
   - `workload.container.files` / `configurations.configs.files` / `configurations.secrets.files`: `512` items (base Workload `256` + ReleaseBinding `workloadOverrides` `256`)
   - `workload.endpoints` / `derived.servicePorts`: `128` entries
   - `configurations.toConfigEnvsByContainer()` / `toSecretEnvsByContainer()`: `1` entry
   - `configurations.toContainerVolumeMounts()` / `toVolumes()` (`derived.configVolumeMounts` / `configVolumes`): `512` items
   - `dependencies.items` / `dependencies.resources`: `50` items (`envVars`: `2,700`, `volumeMounts`/`volumes`: `2,500`)
   - `gateway.ingress.backends` / `backendRefs`: `16` items; `metadata.podSelectors`: `9` entries
   - `metadata.labels` (Component/Trait/Endpoint/Resource): `16` entries (controller-built `standardLabels`)
   - `metadata.annotations` and `dataplane.annotations`: Kubernetes's `256 KiB` ceiling (`MaxAnnotationEntries = 88,704`, `MaxAnnotationValueLength = 262,144`), so copy-through, lookup, `riti_merge`, and 1D `.map()` pass while `forEach` and $O(N^2)$ fail
   - Workflow `metadata.labels`: unbounded (`MaxElements = 0`, copies `ObjectMeta.Labels`; copy-through/lookup pass while `riti_merge`, comprehensions, and `forEach` fail closed as `"unbounded"`)
   - Post-render `resource.*` collections: `2,500`, except `resource.metadata.annotations` which uses Kubernetes's `256 KiB` ceiling (`88,704` entries and `262,144` B values); `externalRefs` and `applied` dynamic subtrees: `100`; platform strings without an explicit `maxLength`: `253` (`63` for DNS label fields)
4. **Unpathed nodes, direct custom calls, and derived lists.** `EstimateSize` recovers
   dropped/truncated paths via `extractExprPath` (`dyn()`, `optional.of*()`, `_?._`,
   `_[_]`, `_[?_]`, `.value()`, and empty-literal `.orValue()`; rejects `has()`) and resolves
   struct field selects on unpathed operands via `cel-go`'s checked `TypeMap`
   (`estimateTypeCheckedSelectExpr`, e.g. `g.value().host` in list literals). Unpathed
   nodes without a resolvable bound preserve `cel-go`'s `ComputedSize()` when present and
   otherwise **fail closed** to `DefaultMaxLength` (`1.5 MiB`) for strings/bytes and `nil`
   (`math.MaxUint64`) for collections. `riti_generate_name`, `riti_dns_label`, and
   `riti_generate_name_limit` accept `1..8` direct `string` arguments so `cel-go` computes
   argument sizes natively without AST re-parsing.
5. **Multiplicative `forEach` scaling.** `ResourceScope.SetForEach` intercepts `size(<expr>)`
   through `cel-go` and multiplies looped body expressions by `LoopBound` (`forEach`,
   `includeWhen`, and `when` expressions are marked `Unlooped` and counted once).

### Static estimator coverage and fail-closed boundaries (`decltype_estimator.go` / `call_costs.go` / `derived_bounds.go` / `env_options.go`)

`declTypeCostEstimator` is split across four focused files in `internal/validation/cost/`
(`decltype_estimator.go` for core KEP-2876 `EstimateSize`, `call_costs.go` for `riti_*` and
`optional`/`dyn` calls, `derived_bounds.go` for the quarantined `ComputedEntrySize()`
workaround, and `env_options.go` for upstream `cel-go` overrides). It delegates expression
evaluation and `ComputedSize` propagation to `cel-go` wherever possible and keeps only a
small, auditable allowlist for patterns where `cel-go@v0.31.0` drops element bounds (upstream
`checker.AstNode` does not yet expose `ComputedEntrySize()` or `ResultEntrySize`). Everything
outside that allowlist fails closed.

| Pattern / construct | Covered (bounded statically) | Not covered (fails closed) |
|---|---|---|
| **Schema & platform paths** | Pathed `parameters.*`, `environmentConfigs.*`, `forEach` vars, platform roots, and explicit `MaxElements` on `x-kubernetes-int-or-string`, `x-kubernetes-preserve-unknown-fields`, `x-kubernetes-embedded-resource`, and `oneOf`/`anyOf`/`allOf` nodes; path recovery across `dyn()`, `optional.of*()`, `_?._`, `_[_]`, `_[?_]`, `.value()`, and empty-literal `.orValue("" / [] / {})`. | `has(...)` test-only selects; non-empty `.orValue(fallback)` unwrapping; unknown children stepped under a bounded `DynType` node (reset to unbounded `DynType`, never inheriting parent `maxProperties`). |
| **Unpathed struct field selects** | `Select` on an unpathed operand whose checked `DeclType` name has consistent field bounds in `namedTypes` (e.g. `[gateway.ingress.external.?http, ...].filter(...).map(g, g.value().host)`). | Ambiguous `TypeName()` collisions with differing field bounds or mixed schema/platform roots (`DefaultMaxLength` for strings / `math.MaxUint64` for collections). |
| **Unpathed strings & collections** | Any expression with `cel-go` `ComputedSize()` (literals, `+`, `?:`, `cel.bind`, standard string/list calls with result sizes). | Unpathed strings/bytes without `ComputedSize()` fail closed to `DefaultMaxLength` (`1.5 MiB`, never `253` B); unpathed collections without `ComputedSize()` fail closed to `math.MaxUint64`. |
| **Direct `riti_*` calls (`1..8` args)** | `riti_generate_name`, `riti_dns_label`, `riti_generate_name_limit` (`1..8` direct string args), `riti_hash(s)`, `riti_merge(m1, m2)` (bounded maps), `riti_omit()`, `string(scalar/dyn)`, `strings.quote(dyn)`. Because `1..8` args are direct string overloads, **any** CEL string call (`.lowerAscii()`, `.substring()`, `.replace()`, `?:`, `cel.bind`, etc.) passed directly as an argument uses `cel-go`'s `ComputedSize()`. | `riti_merge` on unknown-size or non-map operands (`math.MaxUint64`); `> 8` args (macro-packed list) or explicit list arguments containing unrecognized inline string calls (`DefaultMaxLength` per element). |
| **Derived string lists (`.distinct()`, `.sortBy()`, `.join()`, iter vars)** | Pathed lists (`@items`), list literals `[...]`, element-preserving wrappers (`.distinct()`, `.sort()`, `.reverse()`, `.slice()`, empty `.orValue([])`, `dyn()`, list `+`), and standard 1-var/2-var list comprehensions (`.map()`, `.filter()`, `.transformList()`) whose element expression uses `observedSizes`, literals, pathed fields, type-checked `Select`, `+`, `?:`, scalar `string()`, or `riti_hash`/`riti_dns_label`/`riti_generate_name*`. | Unrecognized string-mutating calls inside derived comprehensions (`.replace()`, `.lowerAscii()`, `.substring()`, `.format()`, `.trim()`, `.join()` inside `.map(...).distinct()` / `.join()`), `cel.bind` as a derived-list source, `.split()` element-size unpacking, and 1-var map comprehension keys (all fail closed to `DefaultMaxLength` = `1.5 MiB`). |
| **`.flatten()`** | Literal lists (`[[...]]`), `flatten(0)`, pathed nested lists (including `DynType` targets), and depth-1 comprehensions emitting a literal list or ternary of literal lists (e.g. `workload.endpoints.transformList(k, v, cond ? [k] : []).flatten()`). | Nested comprehensions emitting dynamic inner lists (e.g. `rules.map(r, r.matches.map(...)).flatten()`), `.split().flatten()`, unpathed `flatten(depth > 1)`, or non-literal/negative depth (`math.MaxUint64`). |
| **`.split(sep, limit)` & `lists.range(N)`** | `.split(sep, limit)` with a non-negative literal `limit` (result count `min(len+1, limit)` + separator traversal + allocation); `lists.range(N)` with literal `N <= listsRangeLimit`. | `.split()` with dynamic/negative limit (`cel-go` fallback / unbounded); `lists.range(N)` with literal `N > listsRangeLimit` (`math.MaxUint64`). |

---

## Opt-in platform `schemaDefaults`

By default (`schemaDefaults.enabled: false`), no bounds are injected into schemas. When an
operator enables `schemaDefaults.enabled=true`, `schema.BoundedSchema`
(`internal/schema/bounded.go`) resolves `$ref`/`$defs` and injects calibrated defaults
(`maxItems: 500`, `maxProperties: 500`, `maxLength: 32,768`) in memory wherever authors
omitted them, without mutating stored CRDs or overwriting author-declared bounds.

```mermaid
flowchart TD
    Author["Author openAPIV3Schema"] --> Bound["schema.NewBoundedSection(section, cfg)<br/>ResolveRefs + InjectDefaultBounds"]
    SD["limits.SchemaDefaults<br/>(500 / 500 / 32,768)"] --> Bound
    Bound -->|Structural()| TWH["8 Template Webhooks<br/>(static cost + 1 aggregated warning)"]
    Bound -->|JSONSchema()| RWH["3 Release Webhooks<br/>(422 Invalid on oversized payload)"]
    Bound -->|Raw() / JSONSchema()| API["8 openriti-api Services<br/>(UI / CLI see identical bounds)"]
```

### Enforced vs excluded surfaces

- **Applied (`spec.parameters` only):**
  - **8 template webhooks:** `ComponentType`, `ClusterComponentType`, `Trait`, `ClusterTrait`, `ResourceType`, `ClusterResourceType`, `EndpointType`, `ClusterEndpointType` (each emits at most one aggregated bound warning `<= 240 B`, e.g. `6 schema fields using platform defaults: ... (+3 more)`).
  - **3 release webhooks:** `ComponentRelease`, `ResourceRelease`, `EndpointRelease` (validate developer parameter payloads against the same `BoundedSchema` and append `schema.DefaultBoundsRejectionSuffix` on `422 Invalid`).
  - **8 `openriti-api` schema services:** the matching 8 services serve schemas with the injected defaults so UI and CLI clients enforce the same limits.
- **Excluded (always disabled, even when `schemaDefaults.enabled=true`):**
  - `Workflow` and `ClusterWorkflow` (webhooks and API) — no `WorkflowRun` release webhook enforces default bounds.
  - `ProjectType` and `ClusterProjectType` (API) — no admission webhook enforces default bounds.
  - `environmentConfigs` (all webhooks and `Component` API) — not validated with `schemaDefaults` at release admission.
  - All 5 rendering pipelines and scaffolding — never inject `schemaDefaults` during reconciliation so enabling the flag cannot retroactively break already-admitted releases.

### Injection rules (`internal/schema/bounds.go`)

- Never overwrites explicit `maxItems`, `maxProperties`, `maxLength`, or `allOf` bounds.
- Skips `additionalProperties: false`, struct objects with declared `properties` and no `additionalProperties`, typed `enum` strings, fixed string formats (`date`, `date-time`, `duration`), and canonical `x-kubernetes-int-or-string` `anyOf` branches.
- Handles tuple `items`, hybrid objects (`cfg.MaxProperties + len(properties)`), `min*` clamping (`max >= min`), and nested `oneOf`/`anyOf` inherited bounds.

### Operational trade-offs

- **Independent of `celCostMode` (immediate `422` on new releases):** `celCostMode` controls
  static CEL cost rejections (`403 Forbidden`), whereas `schemaDefaults.enabled` is a
  cluster-wide OpenAPI schema policy (`422 Invalid`). Enabling `schemaDefaults.enabled=true`
  immediately enforces `500` / `500` / `32,768` on **new** `ComponentRelease`,
  `ResourceRelease`, and `EndpointRelease` writes even while `celCostMode=warn`. This keeps
  static cost assumptions, release validation, and `openriti-api` schemas in sync.
- **Applies to `O(1)` copy-through fields:** Because `BoundedSchema` inspects the schema
  without inspecting CEL expressions, `schemaDefaults.enabled=true` caps large pass-through
  strings/collections too (for example, an inline config blob copied into a `ConfigMap`).
  Declare an explicit higher bound in `openAPIV3Schema` on fields that need larger payloads.
- **Portability and downgrade risk:** Injected defaults live in cluster config rather than
  template YAML. A template relying on `schemaDefaults.enabled=true` can fail admission on a
  cluster where `schemaDefaults.enabled=false` (under `celCostMode=enforce`), and lowering
  `schemaDefaults.max*` on a live cluster can reject new releases for existing templates.
  Prefer explicit bounds in `openAPIV3Schema` for portable templates.

---

## Configuration

```mermaid
flowchart LR
    H1["Helm values.yaml<br/>(celCostLimit, celCostMode, ...)"] --> Tpl["_helpers.tpl container args"]
    H2["Helm values.yaml<br/>(schemaDefaults.*)"] -.-> Tpl
    Tpl --> CM["controller-manager<br/>(stdlib flag + env)"]
    Tpl -.-> API["openriti-api<br/>(pflag + koanf)"]
    CM --> L1["limits.CELExecutionLimits"]
    CM -.-> L2["limits.SchemaDefaults"]
    API -.-> L2
    L1 --> TWH["10 template webhooks + 5 controllers"]
    L2 -.-> TWH8["8 template webhooks + 3 release webhooks"]
    L2 -.-> APISVC["8 openriti-api services"]
```

Precedence: **CLI flag (when Helm value is non-`null`) > environment variable > Go built-in default** (`internal/limits/`).

| Setting | Helm value (default) | CLI flag | Env var (`controller-manager` / `openriti-api`) | Built-in default |
|---|---|---|---|---|
| Expression limit | `controllerManager.manager.celCostLimit` (`null`) | `--cel-cost-limit` | `CEL_COST_LIMIT` | `2_000_000` |
| Budget factor | `controllerManager.manager.celBudgetFactor` (`null`) | `--cel-budget-factor` | `CEL_BUDGET_FACTOR` | `1` |
| Per-loop `forEach` limit (runtime) | `controllerManager.manager.celForEachItemLimit` (`null`) | `--cel-foreach-item-limit` | `CEL_FOREACH_ITEM_LIMIT` | `100` |
| `forEach` limit | `controllerManager.manager.celForEachLimit` (`null`) | `--cel-foreach-limit` | `CEL_FOREACH_LIMIT` | `10_000` |
| Patch ops limit | `controllerManager.manager.celPatchLimit` (`null`) | `--cel-patch-limit` | `CEL_PATCH_LIMIT` | `10_000` |
| `lists.range` limit | `controllerManager.manager.celListsRangeLimit` (`null`) | `--cel-lists-range-limit` | `CEL_LISTS_RANGE_LIMIT` | `10_000` |
| Admission mode | `controllerManager.manager.celCostMode` (`null`) | `--cel-cost-mode` | `CEL_COST_MODE` | `"warn"` |
| Render timeout | `controllerManager.manager.renderTimeout` (`"0"`) | `--render-timeout` | `RENDER_TIMEOUT` | `0` (disabled) |
| Schema defaults | `schemaDefaults.enabled` (`null`) | `--schema-defaults-enabled` | `SCHEMA_DEFAULTS_ENABLED` / `OPENRITI_API__SCHEMA_DEFAULTS__ENABLED` | `false` |
| Default `maxItems` | `schemaDefaults.maxItems` (`null`) | `--schema-defaults-max-items` | `SCHEMA_DEFAULTS_MAX_ITEMS` / `OPENRITI_API__SCHEMA_DEFAULTS__MAX_ITEMS` | `500` |
| Default `maxProperties` | `schemaDefaults.maxProperties` (`null`) | `--schema-defaults-max-properties` | `SCHEMA_DEFAULTS_MAX_PROPERTIES` / `OPENRITI_API__SCHEMA_DEFAULTS__MAX_PROPERTIES` | `500` |
| Default `maxLength` | `schemaDefaults.maxLength` (`null`) | `--schema-defaults-max-length` | `SCHEMA_DEFAULTS_MAX_LENGTH` / `OPENRITI_API__SCHEMA_DEFAULTS__MAX_LENGTH` | `32_768` |

When a Helm value is `null`, the chart omits the CLI flag so environment variables and Go
built-in defaults take effect. Avoid mixing `kubectl set env` with non-`null` Helm values
because explicit CLI flags take precedence over env vars.

---

## Rollout guide

### Step 1: Upgrade with defaults (zero rejections)

Keep `controllerManager.manager.celCostMode: null` (`warn`) and `schemaDefaults.enabled: null`
(`false`):

- No `CREATE` or `UPDATE` is rejected by cost enforcement or default schema bounds.
- Runtime guards (`2,000,000` per expression and per render, `10,000` `forEach`/patches) are active immediately.
- Admission emits Kubernetes Warning headers, logs, and `openriti_cel_cost_validation_total` metrics for every `OVER BUDGET` template.

### Step 2: Choose a bounding strategy

Pick one of two paths based on your cluster's template inventory:

- **Path A — Explicit author bounds (zero-rejection path, recommended default):**
  Leave `schemaDefaults.enabled=false`. Audit `warn`-mode telemetry and add explicit
  `maxItems`, `maxProperties`, or `maxLength` only to the field paths named in the
  diagnostics. Copy-through fields stay unbounded and release webhooks do not reject
  oversized payloads.
- **Path B — Opt-in cluster-wide `schemaDefaults` (`500` / `500` / `32,768`):**
  > **Warning:** Enabling `schemaDefaults.enabled=true` is a schema-tightening opt-in, not a
  > warn-only step. `ComponentRelease`, `ResourceRelease`, and `EndpointRelease` webhooks
  > immediately return `422 Invalid` on **new** releases whose payloads exceed `500` items/keys
  > or `32,768` characters, even while `celCostMode=warn`. Already-admitted releases continue
  > reconciling normally.

  Verify existing workloads fit within your chosen limits (or tune `schemaDefaults.max*`
  first), then enable:
  ```bash
  helm upgrade --reuse-values --set schemaDefaults.enabled=true ...
  ```
  Rollback is immediate by setting `--set schemaDefaults.enabled=false`.

### Step 3: Enable cost enforcement (`enforce`)

```bash
helm upgrade --reuse-values --set controllerManager.manager.celCostMode=enforce ...
```

- New `CREATE`s must fit within budget (`403 Forbidden` on breach).
- Existing over-budget templates remain updatable via the 4-pass UPDATE ratchet (metadata-only
  and cost-neutral/cost-reducing edits succeed; only regressions are blocked).
- Roll back at any time by switching `celCostMode` back to `warn` (or `off`), or raising
  `celCostLimit` / `celBudgetFactor` / `celForEachLimit`.

---

## Fixing common admission rejections

### 1. Missing `maxItems` on an iterated parameter
```text
ComponentType "router" CEL cost verdict: OVER BUDGET (estimated cost 14,680,065 / budget 2,000,000)
Missing OpenAPI Schema Constraints Detected:
• Field "parameters.routes": missing maxItems (assumed 524,287 items)...
```
Declare an explicit `maxItems` bound in `openAPIV3Schema`:
```yaml
spec:
  parameters:
    openAPIV3Schema:
      type: object
      properties:
        routes:
          type: array
          maxItems: 50
          items:
            type: string
```

### 2. Nested comprehensions ($O(N^2)$ / $O(N^3)$)
```text
ComponentType "heavy-app" CEL cost verdict: OVER BUDGET (estimated cost 2,001,001 / budget 2,000,000)
Violations & Remediation Guidance:
  * Resource "deployment" (resources[deployment].template...): expression "..." cost 2,001,001 / limit 2,000,000: exceeds single-expression limit; reduce collection bounds (maxItems/maxProperties) in openAPIV3Schema or simplify the expression
```
Avoid nesting `.map()` / `.filter()` over the same collection, or tighten `maxItems` on the
outer and inner arrays so the product stays well below `2,000,000`.

### 3. `forEach` render cap exceeded (`10,000`)
Reduce `maxItems` / `maxProperties` across looped resources so the sum of worst-case
`forEach` bounds across the template stays `<= 10,000`.

### 4. Release rejected under `schemaDefaults.enabled=true`
When a `ComponentRelease`, `ResourceRelease`, or `EndpointRelease` returns `422 Invalid`
with `schema.DefaultBoundsRejectionSuffix`, either reduce the parameter payload size, raise
cluster-wide `schemaDefaults.max*`, or declare an explicit higher bound on that field in the
template's `openAPIV3Schema`.

---

## Onboarding a new template kind

To add static admission cost enforcement and runtime guards for a new `*Type` CRD:

1. **Build a schema-aware CEL environment:** Extract platform context fields via
   `decltype.ExtractFields` (`internal/validation/decltype/extract.go`) and build the env via
   `schemautil.BuildCELEnv` (`internal/validation/schemautil/cel_env.go`) with
   `template.BaseCELExtensions(...)` and `cost.EnvOptions()`.
2. **Implement a domain estimator (`Estimate(spec, paramSchema, envSchema, opts ...cost.Option)`):**
   Construct `cost.NewSpecEstimator(roots, opts...)`, register every validation, resource
   template (`AddWhen`, `SetForEach`, `AddTemplate`), and templated string, and return
   `est.Result()`.
3. **Wire the validating admission webhook (`internal/webhook/<kind>/webhook.go`):**
   - Accept `sd limits.SchemaDefaults` (if release-enforced) and `opts ...cost.Option`, storing `cost.NewWebhookCostChecker(opts...)`.
   - On `ValidateCreate`, run structural and CEL syntax validation first, then `CheckCreate`.
   - On `ValidateUpdate`, delegate to the shared `webhook.ValidateTemplateUpdate` helper (`internal/webhook/template_update.go`), which handles the terminating metadata-only bypass, structural validation, `DeepEqual(old.Spec, new.Spec)` bypass, lazy `ExtractSchemasStrict` on `oldObj`, `CheckUpdate`, and warning merge.
4. **Register in `cmd/main.go`:** Pass the shared `costOpts` (including `cost.WithSemaphore(costSem)`) and, for release-enforced kinds, `sdDefaults` directly.
5. **Wire runtime guards:** Pass `template.WithLimits(p.celLimits)` into `template.Engine`,
   attach `template.WithForEachBudget` in `Render` if the kind supports `forEach`, and attach
   `template.WithReconcileBudget` in the reconciler.
6. **Add guardrail tests:** Register the kind in `TestAllDomainCostEstimators_Contract`
   (`internal/validation/cost/domain_contract_test.go`) and
   `TestAllTemplateWebhooks_CostWiringGuardrail` (`internal/webhook/cost_wiring_test.go`).
7. **Wire `schemaDefaults` across all three surfaces (only when a release webhook enforces them):**
   Pass `sd limits.SchemaDefaults` explicitly into the template webhook (`ExtractAndValidateSchemas` / `ExtractSchemasStrict`), the paired `*Release` webhook, and the `openriti-api` schema service. Never inject `schemaDefaults` in a template webhook or API service without a paired release webhook.

---

## Known limitations

- **`ProjectType` / `ClusterProjectType`:** No admission cost webhook; protected by runtime guards.
- **Mutually exclusive `includeWhen` resources:** Conservatively summed rather than partitioned.
- **OpenAPI composition unions (`oneOf` / `anyOf`):** Synthesizes worst-case bounds across branches (`allOf` intersections take the minimum declared bound).
- **Authorization CEL runtime (`internal/authz`):** Separate from template rendering and not covered here.
- **Whole-collection copy-through:** `${parameters.foo}` charges `O(1)` in CEL; payload size is bounded by Kubernetes's 1.5 MiB request limit and release OpenAPI validation.
- **Non-cancellable `cel-go` evaluations:** `cel-go`'s `Compile` and `EstimateCost` do not accept `context.Context`; timed-out work holds its slot until completion, contained by the `2`-per-webhook cap inside the `4`-slot pod pool.
- **Default `budgetFactor = 1`:** Templates with many moderate expressions can breach `TOTAL_BUDGET` (`2,000,000`) even if no single expression exceeds `2,000,000`; raise `celBudgetFactor` if needed.
- **OpenAPI map key length (unbounded `1.5 MiB` static assumption):** Kubernetes `extv1.JSONSchemaProps` has no `propertyNames.maxLength` keyword, so OpenAPI v3 schemas cannot bound map key lengths (`maxProperties` caps only entry count). Static estimation therefore treats schema map keys (including `forEach` `item.key` over schema maps) as unbounded (`1.5 MiB`), while platform map keys remain bounded at `253` bytes (`limits.MaxKubernetesNameLength`).
- **Direct Release CR creation, consumer-side schema validation, and per-controller retry gaps:** See [Known gaps](./cost-enforcement.md#known-gaps) for details on direct Release CR creation without re-running static cost enforcement, consumer-side `openAPIV3Schema` validation coverage, and per-controller `IsTerminalRenderError` retry policies.
- **Non-terminating metadata edits on legacy invalid CRs:** Structural validation runs before the `DeepEqual(old.Spec, new.Spec)` cost bypass, so non-terminating metadata edits on already-invalid legacy CRs still return `422 Invalid` (terminating metadata-only updates bypass validation so finalizer removal never stalls).
