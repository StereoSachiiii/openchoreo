# CEL Cost Enforcement

Templates are tenant-authored, and rendering runs in the controller. Without a bound, a
single expression such as

```cel
${size(lists.range(2000).map(x, lists.range(2000).map(y, x + y)))}
```

(4M inner iterations, roughly a second of CPU) runs per evaluation, per expression, per
reconcile. The guards below bound that work at both **admission time** (static worst-case
estimation) and **render time** (runtime instruction metering and expansion limits). They
live in `internal/limits`, `internal/validation/cost`, `internal/template`, the rendering
pipelines under `internal/pipeline`, `internal/webhook`, and `internal/controller`.

Four layers cover what the others cannot see, plus a wall-clock backstop:

| Guard | Scope | Default | Error / Action |
|---|---|---|---|
| **Static admission check** | One expression / full template at write time | `2,000,000` / `2,000,000` units | Webhook rejects (`403 Forbidden`) or warns |
| `cel.CostLimit` | One expression at runtime | `2,000,000` units | `ErrCostLimitExceeded` |
| `CostBudget` | Attached: one reconcile; fallback: one `Render` | cost limit × 1 (`2,000,000` units) | `ErrCostBudgetExceeded` |
| Custom-function estimator | `oc_*` data traversal (static & runtime) | same tracker as the limit | (feeds the bounds above) |
| `forEach` render cap | Cumulative per render | `10,000` | `ErrExpansionLimitExceeded` / admission rejection |
| Patch operations | Per component render (and static on traits) | `10,000` | `ErrExpansionLimitExceeded` / admission rejection |
| `lists.range` size | Elements per call | `10,000` | plain evaluation error |
| Render timeout | Wall clock per rendering step | disabled (`0`) | `context.DeadlineExceeded` |

---

## Admission-time static cost estimation

Runtime guards stop an expensive render from wedging the controller, but they fire late
(during reconciliation, after the template has already been accepted and stored). Admission
webhooks close that feedback loop by computing a static worst-case cost estimate (`cel-go`
`checker.Cost`) whenever a `ComponentType`, `Trait`, `EndpointType`, `ResourceType`, or
`Workflow` (or their cluster-scoped equivalents) is created or updated.

```mermaid
flowchart LR
    A["1. Admission Webhook<br/>(Static Worst-Case Cost)"] --> B["2. Universal Non-Increasing Ratchet<br/>(Safe Updates & Migrations)"] --> C["3. Runtime Metering<br/>(2M Per-Expr & Fan-Out Caps)"]
```

### Why static cost estimation instead of schema-only caps

Requiring a fixed `maxItems` / `maxProperties` bound on every collection in `openAPIV3Schema` (or
rejecting every unbounded list at the webhook without estimating CEL cost) is insufficient on its
own:

- **Bounded lists still allow $O(N^2)$ / $O(N^3)$ DoS:** Even with `maxItems: 500`, a nested
  comprehension or a `forEach` wrapping a nested `.map()` reaches tens of millions of iterations.
  Schema checks cannot distinguish `O(1)` indexing from nested comprehensions.
- **Schema-less expressions bypass it:** `lists.range(2000).map(...)`, chained string
  concatenation, `split()`, regex `matches()`, and `oc_hash` inside loops burn CPU/memory without
  referencing any array in `openAPIV3Schema`.
- **Platform context has no author schema:** Templates can iterate `configurations.configs.envs`
  (`1,024`), `workload.endpoints` (`128`), or unbounded `metadata.annotations`; checking only
  `spec.parameters` misses expensive loops over platform variables.
- **Per-field caps miss template-wide fan-out:** Twenty-five resources each looping over a
  `maxItems: 500` list pass per-field checks but materialize `12,500` Kubernetes objects in one
  render (exceeding the `10,000` render cap).
- **No false positives on `O(1)` pass-through:** Copying `${parameters.args}` into a container spec
  does not iterate the list. Cost estimation admits pass-through fields silently and only asks for
  `maxItems` when an expression actually iterates the field and breaches budget.

### Schema-aware sizing (KEP-2876 model)

Static cost depends on the maximum size of every collection and string an expression
traverses:

1. **Author-declared OpenAPI v3 bounds (`parameters` / `environmentConfigs`).**
   Structural schemas are converted into CEL `DeclType` definitions via `internal/validation/schemautil`.
   Any array iterated in a CEL comprehension (`.map()`, `.filter()`, `.all()`, `.exists()`)
   or `forEach` loop **must declare `maxItems`** in its `openAPIV3Schema` (and maps must
   declare `maxProperties`).
2. **Pessimistic fallback for unbounded fields.**
   Following Kubernetes KEP-2876, if a schema field omits `maxItems`, `maxProperties`, or
   `maxLength`, the static estimator falls back to the physical object payload ceiling
   (`MaxObjectSizeBytes = 1.5 MiB`, i.e., `524,287` list elements, `314,572` map entries,
   or `1,572,862` characters). Constant-time `O(1)` copy-through expressions
   (such as `${parameters.items}`) remain cheap and pass admission, whereas iterating over
   an unbounded collection immediately exceeds the `2,000,000` per-expression limit and
   produces a remediation message naming the exact schema field that needs `maxItems`.
3. **Platform context reflection (`workload`, `configurations`, `dependencies`, `metadata`, `derived`).**
   Platform-supplied variables have no author-declared schema. Their CEL `DeclType.MaxElements`
   bounds are populated directly during Go struct reflection from the Kubebuilder validation
   markers in `api/v1alpha1` and the embedded Workload CRD in `config/crd`
   (`internal/validation/decltype/reflect.go`):
   - `configurations.configs.envs` / `configurations.secrets.envs`: `1,024` items (per container)
   - `configurations.configs.files` / `configurations.secrets.files`: `256` items (per container)
   - `configurations.toConfigEnvsByContainer()` / `toSecretEnvsByContainer()`: `1` entry (`derived.configEnvs` / `derived.secretEnvs`)
   - `configurations.toContainerVolumeMounts()` / `toVolumes()`: `512` items (`derived.configVolumeMounts` / `derived.configVolumes`)
   - `workload.endpoints` / `workload.toServicePorts()`: `128` entries (`derived.servicePorts`)
   - `workload.container.command` / `workload.container.args`: `32` / `128` items (`image`: `1,024` chars)
   - `dependencies.items` / `dependencies.resources`: `50` items (`envVars`: `1,024` items, `volumeMounts` / `volumes`: `256` items)
   - `gateway.ingress.backends` / `backendRefs`: `16` items
   - `metadata.podSelectors`: `8` entries
   - `metadata.labels` (Component/Trait/Endpoint/Resource): `16` entries (populated exclusively from fixed controller-built `standardLabels`, not user `ObjectMeta.Labels`, so iterating `metadata.labels` is permitted; if a controller ever copies arbitrary user `ObjectMeta.Labels` here, set this back to `0` in `internal/validation/decltype/reflect.go`)
   - `metadata.annotations` and `dataplane.annotations`: bounded to Kubernetes's 256 KiB total annotation limit (`MaxAnnotationEntries = 52,428` entries, `MaxAnnotationValueLength = 256 KiB` per value), so `O(1)` copy-through, key lookup, `oc_merge`, and 1D `.map()` pass while `forEach` and nested $O(N^2)$ comprehensions exceed limits.
   - Workflow `metadata.labels`: unbounded (`MaxElements = 0`, because the workflow controller copies `ObjectMeta.Labels` directly; `O(1)` copy-through and key lookup pass, while `oc_merge`, comprehensions, and `forEach` fail closed as `OVER BUDGET` with `"unbounded"` cost).
   - Non-schema fallback bounds (`internal/validation/cost/decltype_estimator.go`):
     - Post-render `resource.*` collections: `2,500` (`DefaultDeclTypeMaxItems`, so 1D checks pass while nested $O(N^2)$ comprehensions exceed `1,000,000`)
     - `externalRefs` and `applied` dynamic fields: `100` (`MaxAppliedResources`)
     - Unpathed intermediate lists/maps: `.filter()` and `.map()` use `cel-go`'s propagated `ComputedSize()`; unpathed collections without a computed size (including unknown-size `.distinct()`) return `nil` and fail closed to `math.MaxUint64`
     - Platform strings without an explicit `maxLength`: `253` characters (`MaxKubernetesNameLength`)
4. **Multiplicative `forEach` scaling.**
   When a resource template or trait rule declares `forEach: ${...}`, the static cost of
   every inner expression is multiplied by the upper bound of the `forEach` collection
   (governed by the cumulative `10,000` render cap across all template resources).

### Universal non-increasing ratchet (compatibility for existing templates)

To ensure existing or legacy templates can be updated safely without downtime, admission
updates are governed by a 4-rule non-increasing ratchet (`Regressions(prev)` in
`internal/validation/cost/types.go`). When a template update is `WITHIN BUDGET`, it is
admitted immediately without evaluating the old baseline. Otherwise, `CheckUpdate` evaluates
the old baseline lazily and admits the update if and only if no violation is newly introduced
or worsened ($\text{Actual}_{\text{new}} \le \text{Actual}_{\text{old}}$ across all four
violation kinds; moving from unbounded `math.MaxUint64` to any finite cost counts as progress):

- **No new or regressing `EXPR_OVER_BUDGET` paths:** Every expression exceeding the `2,000,000`
  per-expression limit is matched in 3 passes — exact `(Key, Expression)`, shifted identical
  expression within the same resource/section (1-to-1), then exact `Key` — and admitted only if
  $\text{Cost}_{\text{new}} \le \text{Cost}_{\text{old}}$.
- **No cumulative budget regression (`TOTAL_BUDGET`):** If cumulative template cost exceeds
  the `2,000,000` render budget, the update is admitted only if
  $\text{TotalCost}_{\text{new}} \le \text{TotalCost}_{\text{old}}$. When both old and new
  totals are saturated (`math.MaxUint64`), `(UnboundedCount, BoundedTotalCost)` is compared
  lexicographically so fixing one of several unbounded expressions or loops is always allowed
  even as `BoundedTotalCost` increases. Because `TOTAL_BUDGET` is strict (no per-edit
  tolerance), audit and bound legacy over-budget templates during `warn` mode before enabling
  `enforce`.
- **No `forEach` expansion cap regression (`RENDER_CAP`):** If worst-case `forEach` expansions
  exceed the `10,000` render cap, the update is admitted only if
  $\text{Expansions}_{\text{new}} \le \text{Expansions}_{\text{old}}$.
- **No patch operation cap regression (`PATCH_CAP`):** If worst-case trait patch operations
  exceed the `10,000` patch cap, the update is admitted only if
  $\text{PatchOps}_{\text{new}} \le \text{PatchOps}_{\text{old}}$.

### Admission watchdog timeout and concurrency limits

Static cost estimation runs inside a `1s` watchdog (`DefaultCostTimeout` in
`internal/validation/cost/webhook_checker.go`) with panic recovery so an adversarial or
pathological schema cannot stall the webhook server. On `UPDATE`, `estimateNew` and lazy
`estimateOld` share one `1s` watchdog and one semaphore slot.

Concurrency is bounded by a two-tier semaphore: a pod-wide pool of `4` slots shared across all
10 template webhooks (`DefaultMaxConcurrentEstimations`, wired via `cost.WithSemaphore` in
`cmd/main.go`), with a per-webhook cap of `2` slots (`DefaultMaxConcurrentPerWebhook`) in front
of it so a burst of slow requests on one template kind cannot starve the other kinds. Slot
acquisition waits up to `200ms` before failing with `429 TooManyRequests` (`outcome="throttled"`).
On timeout, throttling, or internal error, `warn` mode fails open with a
`"CEL cost analysis skipped: ..."` warning, while `enforce` mode fails closed and rejects the
request.

### Admission observability metrics

`WebhookCostChecker` registers two Prometheus metrics on the controller-runtime registry:

| Metric | Type | Labels / Buckets |
|---|---|---|
| `openchoreo_cel_cost_validation_total` | Counter | `kind`, `mode` (`warn`, `enforce`), `outcome` (`within_budget`, `over_budget`, `ratcheted`, `throttled`, `timeout`, `error`) |
| `openchoreo_cel_cost_validation_duration_seconds` | Histogram | `kind`; buckets `0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1.0, 2.0` s |

Alert on `outcome=~"over_budget|throttled|timeout|error"` while running in `warn` mode before switching to `enforce`.

### Fixing common admission rejections

#### 1. Missing `maxItems` on an iterated parameter
```text
ComponentType "router" CEL cost verdict: OVER BUDGET (estimated cost 14,680,065 / budget 2,000,000)
Missing OpenAPI Schema Constraints Detected:
• Field "parameters.routes": missing maxItems (assumed 524,287 items)...
```
**Fix:** Declare an explicit `maxItems` bound in `openAPIV3Schema`:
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

#### 2. Nested comprehensions ($O(N^2)$ / $O(N^3)$)
```text
ComponentType "heavy-app" CEL limit exceeded
Violations & Remediation Guidance:
  * Resource "deployment" (resources[deployment].template...): expression "..." cost 2,001,001 / limit 2,000,000: exceeds single-expression limit; reduce collection bounds (maxItems/maxProperties) in openAPIV3Schema or simplify the expression

Total render budget: 2,001,001 / 2,000,000
```
**Fix:** Avoid nesting `.map()` / `.filter()` over the same collection, or tighten `maxItems`
on the outer and inner arrays so the product stays well below `2,000,000` units.

---

## Per-expression cost limit

Every CEL program is compiled and run with `cel.CostLimit`. cel-go meters each evaluation
and aborts once the accumulated cost passes the limit, so no single expression can run
away regardless of how the inputs are shaped.

The `2,000,000` default (`limits.DefaultCELExpressionLimit`, preserved from upstream main)
provides over 28× headroom above the heaviest expression in the shipped `ComponentType`,
`Trait`, `ResourceType`, `EndpointType`, and `Workflow` corpus (~82,000 static units;
~69,437 runtime reconcile max) while keeping worst-case evaluation below Go's ~2.68M cost-unit
memory cliff. If a legitimate template trips the limit, raise it with `--cel-cost-limit` (below)
and file the template as a data point.

## Cumulative cost budget

A per-expression limit alone is bypassed by volume: a large CR of individually cheap
expressions costs the same as one expensive one. `CostBudget` is a per-reconcile pool that
every evaluation charges against, seeded on the reconcile context by each rendering
reconciler and shared by everything that renders during that reconcile — manifests, outputs
and each `readyWhen`.

The cumulative budget is `cost limit × 1` (`limits.DefaultCELBudgetFactor = 1`, or `2,000,000`
units by default). When rendering happens outside a reconcile (tests, tools), the pipeline
falls back to a budget of its own so the bound is never simply absent.

Once the budget is exhausted, further evaluations are refused before they run rather than
after. A concrete failure is still named ahead of the breach: if an expression fails on its
own terms, the operator sees that error, and the breach surfaces on the next evaluation.

## Custom-function cost accounting

cel-go charges an unknown overload roughly O(1). The `oc_*` functions
(`oc_hash`, `oc_generate_name`, `oc_dns_label`, `oc_generate_name_limit`, `oc_merge`) walk
tenant data, so both the static `checker.CostEstimator` (at admission) and the runtime
`interpreter.ActualCostEstimator` (at render time) charge them by bytes or elements walked,
feeding the same tracker as the limit and the budget.

Dispatch is by function name, because `DynType` arguments block overload resolution.
**A new `oc_*` function ships unmetered unless it is added to
`customFunctionCostEstimator.CallCost` in `internal/template/custom_functions.go` and the
static estimator in `internal/validation/cost/decltype_estimator.go`.**

Interpolation — the non-CEL string work that stitches `${...}` results back into a template
string — is done in a single pass with a byte builder. That work is invisible to cel-go's
meter, so it must stay linear in input and output size.

## Expansion guards

Fan-out happens *between* evaluations, where neither the single-expression limit nor the
CEL meter tracks resource multiplication: one cheap `forEach` expression can drive
thousands of sub-renders.

- **Cumulative `forEach` render cap (`10,000` per render, `limits.DefaultCELForEachLimit`).**
  Bounded both statically at admission and before sub-render fan-out at runtime, so an oversized
  collection costs only the length check. Preserved from upstream main's `maxForEachItemsPerRender = 10,000`
  so existing clusters see no tightening on upgrade. There is intentionally no separate per-loop
  cap: unlike a single CEL expression (which holds intermediate state in memory until it finishes
  and needs the `2,000,000` per-expression limit), `forEach` renders items sequentially, while any
  expensive CEL inside the body is already bounded by the per-expression limit and
  `loopBound × bodyCost <= 2,000,000`.
- **Patch operation cap (`10,000` per component render, `limits.DefaultCELPatchLimit`).**
  Counts targets × operations, so a trait patching many targets is bounded even when each
  patch is small. The error names the running total the batch would have reached, which is
  what tells an operator whether they are marginally or wildly over.
- **`lists.range()` size cap (`10,000` elements, `limits.DefaultCELListsRangeLimit`).** cel-go's
  own metering charges `lists.range` only *after* it allocates the whole slice, so the cost
  limit cannot interrupt the allocation. The cap is checked before it, and is therefore
  load-bearing. cel-go raises it as an ordinary evaluation error, not a sentinel.

## Render timeout

A wall-clock backstop for work the cost model measures imperfectly (`split()` on very large
strings is nonlinear, and whole-collection references charge roughly constant). It is
**disabled by default**; the cost guards are the primary bound.

It applies to each rendering *step*, not to the reconcile: a reconcile that renders more
than once (manifests, outputs, each `readyWhen`) may spend it at each. The deadline is
derived inside each render entry point and released when it returns, so nothing accumulates
across a loop. Cluster reads are deliberately left outside it — a slow API server should not
surface as a template failure.

## Failure surface

A runtime breach is reported on the object's conditions, not only in the logs:
`Synced=False` / `ReleaseSynced=False` for manifest rendering, `OutputsResolved=False` for
outputs, `ResourcesReady=False` for `readyWhen`, and `WorkflowCompleted=False` with reason
`WorkflowRenderingFailed` for a WorkflowRun. When `ComponentRelease` creation or rendering
fails during auto-deploy, `FormatAutoDeployError` (`internal/controller/component/rejection_formatter.go`)
classifies the failure into developer parameter errors, template schema drift, platform
budget breaches, or transient cluster errors onto `Component.status.conditions`.

Retries then follow each reconciler's pre-existing behavior — controller-runtime's per-key
exponential backoff. Every retry is itself bounded by the same guards, so a repeating
breach costs one cost-limited render.

Two properties make that safe:

**Messages are deterministic.** The recursive render walks map keys in sorted order and
stops at the first failing expression, so the expression named in the error does not follow
Go's randomized map iteration, and the breach message carries no live spend. An unchanged
object therefore produces a byte-identical condition on every reconcile, the status write
no-ops, and no watch event is generated — a failing object does not self-trigger a loop.

**Messages are bounded.** A tenant-authored expression may be hundreds of KB, and an
oversized or invalid-UTF-8 condition is rejected by the API server, which would mean the
breach is never recorded at all. Fragments are truncated at 256 bytes on a rune boundary,
with the marker counted inside the bound. Every layer that re-quotes tenant input routes
through the same helper (`template.TruncateFragment`), aggregated post-render failures are
capped at 20 entries, and `controller.NewCondition` bounds whatever it is handed at 8192
bytes as a backstop.

```go
// internal/controller/conditions.go
const maxConditionMessageLen = 8192
Message: template.TruncateTo(message, maxConditionMessageLen),
```

## Configuration

Settings are cluster-wide, applied to the admission webhooks and rendering reconcilers.

| Flag | Environment variable | Helm value | Flag default | Chart default |
|---|---|---|---|---|
| `--cel-cost-limit` | `CEL_COST_LIMIT` | `controllerManager.manager.celCostLimit` | `0` (built-in `2000000`) | `2000000` |
| `--cel-budget-factor` | `CEL_BUDGET_FACTOR` | `controllerManager.manager.celBudgetFactor` | `0` (built-in `1`) | `null` |
| `--cel-foreach-limit` | `CEL_FOREACH_LIMIT` | `controllerManager.manager.celForEachLimit` | `0` (built-in `10000`) | `null` |
| `--cel-patch-limit` | `CEL_PATCH_LIMIT` | `controllerManager.manager.celPatchLimit` | `0` (built-in `10000`) | `null` |
| `--cel-lists-range-limit` | `CEL_LISTS_RANGE_LIMIT` | `controllerManager.manager.celListsRangeLimit` | `0` (built-in `10000`) | `null` |
| `--render-timeout` | `RENDER_TIMEOUT` | `controllerManager.manager.renderTimeout` | `0` (disabled) | `"0"` |
| `--cel-cost-mode` | `CEL_COST_MODE` | `controllerManager.manager.celCostMode` | `warn` (`warn`, `enforce`, `off`) | `null` |
| `--schema-defaults-enabled` | `SCHEMA_DEFAULTS_ENABLED` / `OC_API__SCHEMA_DEFAULTS__ENABLED` | `schemaDefaults.enabled` | `false` | `null` |
| `--schema-defaults-max-items` | `SCHEMA_DEFAULTS_MAX_ITEMS` / `OC_API__SCHEMA_DEFAULTS__MAX_ITEMS` | `schemaDefaults.maxItems` | `500` | `null` |
| `--schema-defaults-max-properties` | `SCHEMA_DEFAULTS_MAX_PROPERTIES` / `OC_API__SCHEMA_DEFAULTS__MAX_PROPERTIES` | `schemaDefaults.maxProperties` | `500` | `null` |
| `--schema-defaults-max-length` | `SCHEMA_DEFAULTS_MAX_LENGTH` / `OC_API__SCHEMA_DEFAULTS__MAX_LENGTH` | `schemaDefaults.maxLength` | `32768` | `null` |

`0` means "use the built-in limit" (`limits.DefaultCELExpressionLimit` in `internal/limits/limits.go`).
When the chart value is `null` (the default), the flag is omitted so the controller uses its
built-in default or the corresponding environment variable. Setting `celCostLimit: 0` in the chart
passes `--cel-cost-limit=0` explicitly so the controller uses its built-in default even
when `CEL_COST_LIMIT` is present in the pod environment.

To switch admission enforcement between warning and blocking modes during rollout via Helm (CLI flags take precedence over environment variables):

```bash
# Log admission warnings without blocking template writes:
helm upgrade --reuse-values --set controllerManager.manager.celCostMode=warn ...

# Enforce strict admission rejection (403 Forbidden on budget breach):
helm upgrade --reuse-values --set controllerManager.manager.celCostMode=enforce ...
```

A malformed environment value fails startup rather than being silently replaced by the
default, and the Helm schema rejects an invalid duration at install time. Raising the cost
limit weakens the bound proportionally — the budget is derived from it — so treat it as an
escape hatch for a legitimate template, not a tuning knob.

### How platform schema defaults are enforced

When `schemaDefaults.enabled=true`, the injected bounds (`maxItems`, `maxProperties`, `maxLength`)
are applied through the same in-memory effective schema projection (`internal/schema/bounded.go`)
across all three surfaces so static cost assumptions always match runtime validation:

- **Template admission webhooks (8 CRDs, `spec.parameters` only):** Static CEL cost estimation for
  `ComponentType`, `ClusterComponentType`, `Trait`, `ClusterTrait`, `ResourceType`,
  `ClusterResourceType`, `EndpointType`, and `ClusterEndpointType` uses the injected bounds
  instead of assuming the 1.5 MiB Kubernetes object size (`524,287` items) and emits one aggregated
  warning listing the defaulted fields. Author-declared bounds are never overwritten.
- **Release admission webhooks (`ComponentRelease`, `ResourceRelease`, and `EndpointRelease`):** Developer parameter
  payloads (`spec.componentProfile.parameters`, trait `parameters`, `ResourceRelease.spec.parameters`, and `EndpointRelease.spec.parameters`)
  are validated against the same effective JSON Schema. Any developer input exceeding the injected
  platform defaults is rejected at admission.
- **`openchoreo-api` schema endpoints (8 matching services):** Only the 8 release-enforced template
  services (`ComponentType`, `ClusterComponentType`, `Trait`, `ClusterTrait`, `ResourceType`,
  `ClusterResourceType`, `EndpointType`, `ClusterEndpointType`) serve schemas with injected defaults
  so UI and CLI clients display the exact bounds enforced at admission.
- **Excluded from `schemaDefaults` (never injected, even when `schemaDefaults.enabled=true`):**
  - **`Workflow` and `ClusterWorkflow` (webhooks and API):** No `WorkflowRun` admission webhook
    enforces platform default bounds on `WorkflowRun` parameters, so `Workflow` and
    `ClusterWorkflow` webhooks and API schema services keep `schemaDefaults` disabled. Authors must
    declare explicit bounds in `spec.parameters.openAPIV3Schema`.
  - **`ProjectType` and `ClusterProjectType` (API):** No `ProjectType` or `ProjectRelease`
    admission webhook enforces `schemaDefaults`, so their API schema services keep defaults
    disabled.
  - **`environmentConfigs` (all template webhooks and `Component` API service):** Release webhooks
    do not validate `environmentConfigs` against `schemaDefaults`, so `environmentConfigs` schemas
    stay unbounded unless the template author declares explicit bounds.
- **Render pipelines (reconciliation):** Intentionally do not apply `schemaDefaults` during
  background reconciliation so enabling `schemaDefaults.enabled=true` never retroactively breaks
  already-admitted resources; runtime CEL `CostBudget` and `forEach`/`patch` caps remain active.

**Operational trade-offs:**
- **Applies to all unbounded collections/strings, including `O(1)` copy-through:** Because
  `schema.BoundedSchema` operates on the schema without inspecting CEL expressions, enabling
  `schemaDefaults.enabled=true` caps every unbounded string, array, and iterable map
  (`additionalProperties`, freeform `{type: object}` with no `properties`, or
  `x-kubernetes-preserve-unknown-fields: true`; struct objects with declared `properties` and no
  `additionalProperties` do not receive `maxProperties`) — including large pass-through blobs (for
  example, an inline Nginx config copied straight into a `ConfigMap`). By contrast, leaving
  `schemaDefaults.enabled=false` lets copy-through fields pass without bounds and only requires
  bounds on fields whose CEL expressions breach budget. Declare explicit bounds in
  `openAPIV3Schema` on fields that legitimately need larger payloads (author bounds always win).
- **Cluster portability and downgrade risk:** Because injected defaults live in cluster
  configuration rather than in the template YAML, a template that relies on
  `schemaDefaults.enabled=true` will fail admission on a cluster where `schemaDefaults.enabled=false`
  (under `celCostMode=enforce`). Likewise, lowering `schemaDefaults.maxItems`, `maxProperties`, or
  `maxLength` on a live cluster can reject new `ComponentRelease`, `ResourceRelease`, or
  `EndpointRelease` submissions for existing templates that omitted explicit bounds. Prefer
  declaring explicit bounds in `openAPIV3Schema` for portable templates.

## Non-breaking rollout guide

To adopt admission cost enforcement and optional `schemaDefaults` on an existing cluster without disrupting template authors:

1. **Upgrade with defaults (`celCostMode: null` -> built-in `warn`, `schemaDefaults.enabled: null` -> built-in `false`):**
   - No `CREATE` or `UPDATE` is rejected. Runtime guards (`2,000,000` per expression, `2,000,000` per render, `10,000` `forEach` / `patches`) protect controllers immediately.
   - Admission emits Kubernetes warnings and Prometheus metrics (`openchoreo_cel_cost_validation_total`) for any template that is `OVER BUDGET`.
2. **Audit and choose a bounding strategy (still in `warn` mode):**
   - Inspect admission warnings and webhook logs for flagged templates.
   - Either add explicit `maxItems`, `maxProperties`, or `maxLength` at the field paths reported in the warnings, **or** enable opt-in cluster-wide defaults:
     ```bash
     helm upgrade --reuse-values --set schemaDefaults.enabled=true ...
     ```
     This injects `500` / `500` / `32,768` wherever authors omitted bounds and emits one aggregated warning per CR. **Note:** Enabling `schemaDefaults.enabled=true` immediately enforces those bounds (`422 Invalid`) on new `ComponentRelease`, `ResourceRelease`, and `EndpointRelease` writes even while `celCostMode=warn` (already-admitted releases continue reconciling). Verify no existing workloads exceed those limits (or tune `schemaDefaults.maxItems` / `maxProperties` / `maxLength` first).
3. **Enable enforcement (`enforce`):**
   - Flip via Helm (`helm upgrade --reuse-values --set controllerManager.manager.celCostMode=enforce ...`). Avoid mixing `kubectl set env` with Helm-managed deployments, because an explicit `--cel-cost-mode` flag overrides `CEL_COST_MODE`.
   - **Legacy templates keep working:** On `UPDATE`, the ratchet only blocks edits that worsen cost or add new violations. Metadata edits and cost-neutral/cost-reducing edits still succeed. New `CREATE`s must fit within budget.
   - **Rollback / escape hatch:** Switch back to `celCostMode=warn` (or `off`), or raise `celCostLimit` / `celForEachLimit`, without redeploying code.

## Onboarding a new template kind

To make a new `*Type` CRD (for example, `ProjectType` / `ClusterProjectType`) compliant with static admission cost enforcement and runtime guards:

1. **Build a schema-aware CEL environment:** Extract platform context fields from the pipeline's context struct with `decltype.ExtractFields` (`internal/validation/decltype/extract.go`) and build the env via `schemautil.BuildCELEnv` (`internal/validation/schemautil/cel_env.go`) using `template.BaseCELExtensions(...)` plus `cost.EnvOptions()`.
2. **Implement a domain estimator (`Estimate(spec, paramSchema, envSchema, opts ...cost.Option)`):** Construct `cost.NewSpecEstimator(roots, opts...)`, register every validation rule (`AddValidation`), resource template (`component.AddResourceTemplate` or `Resource().AddWhen`/`SetForEach`/`AddTemplate`), and templated string (`AddTemplatedString`), and return `est.Result()`.
3. **Wire the validating admission webhook (`internal/webhook/<kind>/webhook.go`):**
   - Accept `opts ...cost.Option` in `Setup*WebhookWithManager` and `NewValidator`, storing `cost.NewWebhookCostChecker(opts...)`.
   - In `ValidateCreate`, run structural and CEL syntax validation first, then call `v.costChecker.CheckCreate(...)`.
   - In `ValidateUpdate`, return `nil, nil` early for terminating metadata-only updates (`!newObj.DeletionTimestamp.IsZero() && equality.Semantic.DeepEqual(old.Spec, new.Spec)`), validate `newObj`, bypass cost checks when `equality.Semantic.DeepEqual(old.Spec, new.Spec)`, and call `v.costChecker.CheckUpdate(...)` with lazy `schemautil.ExtractSchemasStrict` on `oldObj`.
4. **Register in `cmd/main.go`:** Wrap `Setup*WebhookWithManager` with `withCost(...)`.
5. **Wire runtime guards:** Pass `template.WithLimits(p.celLimits)` when constructing the pipeline's `template.Engine`, attach `template.WithForEachBudget` in `Render` if the kind supports `forEach`, and attach `template.WithReconcileBudget` in the reconciler.
6. **Add guardrail test coverage:** Register the new kind in `TestAllDomainCostEstimators_Contract` (`internal/validation/cost/domain_contract_test.go`) and `TestAllTemplateWebhooks_CostWiringGuardrail` (`internal/webhook/cost_wiring_test.go`).
7. **Wire `schemaDefaults` across all three surfaces (only when a release webhook enforces them):** Pass `v.costChecker.SchemaDefaults()` into `ExtractAndValidateSchemas` and `ExtractSchemasStrict` (and return `append(boundWarnings, costWarnings...)`), wrap the paired `*Release` webhook with `withSchema(...)` in `cmd/main.go`, and pass `cfg.SchemaDefaults` into the `openchoreo-api` schema service serving the new kind. Do not inject `schemaDefaults` in the template webhook or API service unless a release webhook enforces those bounds at admission.

## Known limitations

- **Project-scoped templates (`ProjectType` / `ClusterProjectType`):** Handled at runtime
  via controller execution budgets rather than statically cost-checked by admission webhooks.
- **Mutually exclusive `includeWhen` resources:** When a template defines mutually exclusive
  resources (for example, `includeWhen: ${parameters.mode == "a"}` vs
  `includeWhen: ${parameters.mode == "b"}`), the static aggregator conservatively sums the
  cost of all resources rather than partitioning mutually exclusive branches.
- **OpenAPI composition unions (`oneOf` / `anyOf`):** The CEL schema normalizer synthesizes
  the maximum upper bound (`maxItems`, `maxProperties`, `maxLength`) across union branches
  onto the enclosing type; branch-specific field discrimination falls back to worst-case
  branch bounds. (`allOf` intersections take the minimum explicitly declared bound across
  branches, recursively across overlapping properties.)
- **Authorization CEL runtime:** The authorization engine (`internal/authz`) is separate
  from template rendering and is not covered by these template guards.
- **Whole-collection copy-through:** Whole-collection identifier references
  (`${parameters.foo}`) charge `O(1)` in CEL cost metering because no comprehension loop is
  executed; payload size is bounded instead by the Kubernetes API server's 1.5 MiB request
  limit and structural OpenAPI validation at `ComponentRelease` creation.
- **Non-cancellable `cel-go` evaluations:** `cel-go`'s `Compile` and `EstimateCost` do not
  accept `context.Context`, so a timed-out evaluation keeps running and holding its semaphore
  slot until completion. The per-webhook cap (`2` slots inside the `4`-slot pod pool) prevents
  one saturated template kind from starving other kinds.
- **UPDATE ratchet simultaneous shift + edit:** `Regressions` matches violations in 4 passes
  (exact `(Key, Expression)`, shifted identical expression within the same resource/section
  matching exact `Actual` first then remaining 1-to-1, and finally exact `Key`), so inserting
  or reordering items ahead of unchanged legacy over-budget expressions does not trigger false
  regressions. Simultaneously shifting an item's list index *and* rewriting its expression text
  in the same update is still treated as a new violation.
- **Cumulative render budget equals single-expression limit (`budgetFactor = 1`):** Defaulting
  `DefaultCELBudgetFactor = 1` keeps the cumulative render budget aligned with the `2,000,000`
  runtime budget, which means a template with many moderate expressions (for example, 15 × 150k)
  can breach `TOTAL_BUDGET` even though no single expression exceeds `2,000,000`. Operators can
  raise `celBudgetFactor` / `CEL_BUDGET_FACTOR` if warn-mode telemetry shows legitimate
  multi-resource templates hitting it.
- **Metadata-only updates on legacy invalid CRs:** For non-terminating updates, template
  `ValidateUpdate` webhooks preserve existing validation order and run schema/CEL validation
  before the `DeepEqual(old.Spec, new.Spec)` cost short-circuit; metadata-only updates (labels,
  annotations) on already-stored invalid templates therefore continue returning `422 Invalid`.
  Terminating updates (`!newObj.DeletionTimestamp.IsZero()`) with unchanged `.spec` bypass
  validation so finalizer removal never stalls in `Terminating`.
