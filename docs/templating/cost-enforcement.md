# CEL Cost Enforcement

Templates are tenant-authored and rendered in the controller. Without bounds, a single
expression such as

```cel
${size(lists.range(2000).map(x, lists.range(2000).map(y, x + y)))}
```

(4M inner iterations, ~1s CPU) runs per evaluation, per expression, per reconcile. The
guards below bound that work at both **admission time** (static worst-case estimation) and
**render time** (runtime instruction metering, expansion limits, and `$ref` caps). They live
in `internal/limits`, `internal/schema`, `internal/validation/cost`, `internal/template`,
the five rendering pipelines under `internal/pipeline`, `internal/webhook`, and
`internal/controller`.

| Guard | Scope | Default | Error / Action |
|---|---|---|---|
| **Static admission check** | One expression / full template at write time | `2,000,000` / `2,000,000` units | Webhook rejects (`403 Forbidden`, or `429 Too Many Requests` when throttled) or warns |
| `cel.CostLimit` | One expression at runtime | `2,000,000` units | `ErrCostLimitExceeded` |
| `CostBudget` | Attached: one reconcile; fallback: one `Render` | cost limit × 1 (`2,000,000` units) | `ErrCostBudgetExceeded` |
| Custom-function estimator | `riti_*` data traversal (static & runtime) | same tracker as the limit | (feeds the bounds above) |
| `forEach` item / render caps | Single loop (runtime) / cumulative per render (static & runtime) | `100` / `10,000` | `ErrExpansionLimitExceeded` / admission rejection |
| Patch operations | Per component render (and static on traits) | `10,000` | `ErrExpansionLimitExceeded` / admission rejection |
| `lists.range` size | Elements per call | `10,000` | plain evaluation error / admission rejection |
| Schema `$ref` expansion | Depth / total expanded nodes | `64` / `20,000` | plain schema error |
| Render timeout | Wall clock per rendering step | disabled (`0`) | `context.DeadlineExceeded` |

Defaults live in `internal/limits/limits.go`.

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
  concatenation, `split()`, regex `matches()`, and `riti_hash` inside loops burn CPU/memory without
  referencing any array in `openAPIV3Schema`.
- **Platform context has no author schema:** Templates can iterate `configurations.configs.envs`
  (`2,048`), `workload.endpoints` (`128`), or large `metadata.annotations` (`88,704` entries); checking only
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
   - `configurations.configs.envs` / `configurations.secrets.envs`: `2,048` items (base `Workload` 1,024 + `ReleaseBinding` override 1,024)
   - `configurations.configs.files` / `configurations.secrets.files`: `512` items (base `Workload` 256 + `ReleaseBinding` override 256)
   - `configurations.toConfigEnvsByContainer()` / `toSecretEnvsByContainer()`: `1` entry (`derived.configEnvs` / `derived.secretEnvs`)
   - `configurations.toContainerVolumeMounts()` / `toVolumes()`: `512` items (`derived.configVolumeMounts` / `derived.configVolumes`)
   - `workload.endpoints` / `workload.toServicePorts()`: `128` entries (`derived.servicePorts`)
   - `workload.container.command` / `workload.container.args`: `128` / `512` items (`image`: `1,024` chars)
   - `dependencies.items` / `dependencies.resources`: `50` items (`envVars`: `2,700` items, `volumeMounts` / `volumes`: `2,500` items)
   - `backends` / `rules[].backends` (`EndpointType`): `16` items
   - `metadata.podSelectors`: `9` entries
   - `metadata.labels` (Component/Trait/Endpoint/Resource): `16` entries (populated exclusively from fixed controller-built `standardLabels`, not user `ObjectMeta.Labels`, so iterating `metadata.labels` is permitted; if a controller ever copies arbitrary user `ObjectMeta.Labels` here, set this back to `0` in `internal/validation/decltype/reflect.go`)
   - `metadata.annotations` and `dataplane.annotations`: bounded by Kubernetes's 256 KiB total annotation limit (`limits.MaxAnnotationEntries = 88,704` entries, `256 KiB` per value), so `O(1)` access and 1D scans are bounded while `forEach` and $O(N^2)$ loops exceed the caps; Workflow `metadata.labels` is unbounded (`MaxElements = 0`, because controllers copy arbitrary user `ObjectMeta.Labels`)
   - Non-schema fallback bounds (`internal/validation/cost/decltype_estimator.go`):
     - Post-render `resource.*` collections: `2,500` (`DefaultDeclTypeMaxItems`, so 1D checks pass while nested $O(N^2)$ comprehensions exceed `2,000,000`)
     - `externalRefs` and `applied` top-level maps: `100` (`MaxWorkflowExternalRefs` / `MaxAppliedResources`); arbitrary dynamic CR subtrees beneath them: `2,500` (`DefaultDeclTypeMaxItems`) for collections/dyn and `1.5 MiB` (`DefaultMaxLength`) for strings/bytes
     - Unpathed intermediate nodes without `ComputedSize()` or derived-list recovery (`derived_bounds.go`): fail closed to `DefaultMaxLength` (`1.5 MiB`) for strings/bytes and `math.MaxUint64` for collections
     - Pathed platform strings without an explicit `maxLength`: `253` characters (`MaxKubernetesNameLength`)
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

- **No new or regressing `EXPR_OVER_BUDGET` violations:** Current over-budget expressions are
  paired 1-to-1 against the previous baseline across four passes (exact key + expression +
  cost, shifted index with identical expression + cost, singleton caps, and descending-cost
  multiset dominance so list shifts and non-worsening edits succeed without false rejections).
  Any unmatched violation or violation with $\text{Cost}_{\text{new}} > \text{Cost}_{\text{old}}$
  is rejected.
- **No cumulative budget regression (`TOTAL_BUDGET`):** If cumulative template cost exceeds
  the `2,000,000` render budget, the update is admitted only if
  $\text{TotalCost}_{\text{new}} \le \text{TotalCost}_{\text{old}}$.
- **No `forEach` expansion cap regression (`RENDER_CAP`):** If worst-case `forEach` expansions
  exceed the `10,000` render cap, the update is admitted only if
  $\text{Expansions}_{\text{new}} \le \text{Expansions}_{\text{old}}$.
- **No patch operation cap regression (`PATCH_CAP`):** If worst-case trait patch operations
  exceed the `10,000` patch cap, the update is admitted only if
  $\text{PatchOps}_{\text{new}} \le \text{PatchOps}_{\text{old}}$.

### Admission watchdog timeout

Static cost estimation runs inside a `1s` watchdog (`DefaultCostTimeout` in
`internal/validation/cost/webhook_checker.go`) with panic recovery so an adversarial or
pathological schema cannot stall the webhook server. On timeout or internal error, `warn`
mode fails open with a `"CEL cost analysis skipped: ..."` warning, while `enforce` mode
fails closed and rejects the request.

### Admission observability metrics

`WebhookCostChecker` registers two Prometheus metrics on the controller-runtime registry:

| Metric | Type | Labels / Buckets |
|---|---|---|
| `openriti_cel_cost_validation_total` | Counter | `kind`, `mode` (`warn`, `enforce`), `outcome` (`within_budget`, `over_budget`, `ratcheted`, `timeout`, `throttled`, `error`) |
| `openriti_cel_cost_validation_duration_seconds` | Histogram | `kind`; buckets `0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1.0, 2.0` s |

Alert on `outcome=~"over_budget|timeout|throttled|error"` while running in `warn` mode before switching to `enforce`. (In `enforce` mode, hitting the webhook's bounded estimation concurrency semaphore returns HTTP `429 Too Many Requests` and increments `outcome="throttled"`.)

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
ComponentType "heavy-app" CEL cost verdict: OVER BUDGET (estimated cost 2,001,001 / budget 2,000,000)
Violations & Remediation Guidance:
  * Resource "deployment" (resources[deployment].template...): expression "..." cost 2,001,001 / limit 2,000,000: exceeds single-expression limit; reduce collection bounds (maxItems/maxProperties) in openAPIV3Schema or simplify the expression
```
**Fix:** Avoid nesting `.map()` / `.filter()` over the same collection, or tighten `maxItems`
on the outer and inner arrays so the product stays well below `2,000,000` units.

---

## Per-expression cost limit

Every CEL program compiles with `cel.CostLimit`. cel-go meters evaluation and aborts once
accumulated cost crosses the limit, regardless of input shape.

The `2,000,000` default (`limits.DefaultCELExpressionLimit`, preserved from upstream main)
provides ~10× single-expression headroom above the heaviest expression in the shipped
`samples/getting-started` `ComponentType`, `Trait`, `ResourceType`, and `Workflow` corpus
(~195,000 static units; ~580,000 cumulative static units for the heaviest bounded sample
template, `service-with-autoscaling`, and ~69,437 runtime reconcile max) while keeping
worst-case evaluation below Go's ~2.68M cost-unit memory cliff. (Non-getting-started sample
templates that still omit explicit OpenAPI collection bounds remain flagged `OVER BUDGET`
by static estimation until bounded.) If a legitimate template trips the limit, raise it with
`--cel-cost-limit` (below) and file the template as a data point.

## Cumulative cost budget

A per-expression limit alone is bypassed by volume (many cheap expressions in one CR).
Each rendering reconciler attaches a per-reconcile `CostBudget` via
`template.WithReconcileBudget`, shared across manifests, outputs, `readyWhen`, and
WorkflowRun `externalRef` name evaluations. Outside a reconcile, `Engine.Render` falls
back to a single-call budget so rendering is never unbounded.

The cumulative budget is `cost limit × 1` (`limits.DefaultCELBudgetFactor = 1`, or `2,000,000`
units by default). When rendering happens outside a reconcile (tests, tools), the pipeline
falls back to a budget of its own so the bound is never simply absent.

Once exhausted, further evaluations fail immediately before running. Concrete evaluation
errors still report ahead of a budget breach while still charging the budget for work done.

## Custom-function cost accounting

cel-go charges an unknown overload roughly O(1). The `riti_*` functions
(`riti_hash`, `riti_generate_name`, `riti_dns_label`, `riti_generate_name_limit`, `riti_merge`) walk
tenant data, so both the static `checker.CostEstimator` (at admission) and the runtime
`interpreter.ActualCostEstimator` (at render time) charge them by bytes or elements walked,
feeding the same tracker as the limit and the budget.

Dispatch is by function name, because `DynType` arguments block overload resolution.
**A new `riti_*` function ships unmetered unless it is added to
`customFunctionCostEstimator.CallCost` in `internal/template/custom_functions.go` and the
static estimator in `internal/validation/cost/call_costs.go`.**

String interpolation runs in a single pass with a byte builder so non-CEL string work
stays linear in input and output size.

## Expansion and schema guards

Fan-out happens *between* evaluations, where neither the single-expression limit nor the
CEL meter tracks resource multiplication: one cheap `forEach` expression can drive
thousands of sub-renders.

- **`forEach` item cap (default `100` per loop, runtime-only) & cumulative render cap (default `10,000` per render, static & runtime).**
  At runtime, `template.CheckForEachLimit` via `template.Engine.EvalForEach` and
  `template.ToIterableItems` enforces both `limits.DefaultCELForEachItemLimit` (`100`,
  preserved from upstream main's `maxForEachItems`) and `limits.DefaultCELForEachLimit`
  (`10,000`) before any copying or sub-rendering runs; iteration is lazy and checks
  `ctx.Err()` per item. At admission, static estimation enforces the cumulative `10,000`
  render cap (not the `100` per-loop runtime cap) so shipped `ComponentType`s looping over
  bounded platform collections such as `workload.endpoints` (`128`) or
  `configurations.toConfigFileList()` (`512`) pass admission without false rejections.
- **Patch operation cap (`10,000` per component render, `limits.DefaultCELPatchLimit`).**
  Enforced statically on traits and at runtime in `trait.Processor`, counting
  `targets × operations` before evaluating patch CEL expressions.
- **`lists.range()` size cap (`10,000` elements, `limits.DefaultCELListsRangeLimit`).**
  Checked statically by `listsRangeCostOption` and at runtime by `ext.ListsMaxRangeSize`
  before slice allocation, because cel-go meters `lists.range` only after allocating.
- **Schema `$ref` expansion cap (depth `64`, `20,000` nodes).** Enforced in
  `internal/schema/ref_resolver.go` during deep-copying and resolution (including `enum`,
  `default`, and sibling payloads) to prevent exponential DAG or payload-amplification DoS.

## Render timeout

An opt-in wall-clock backstop (`0` = disabled) for work the cost model measures imperfectly
(such as `split()` on very large strings). Derived inside each rendering entry point so
cluster API reads interleaved with rendering never consume the render deadline.

## Failure surface

A runtime breach is reported on the object's conditions, not only in the logs:
`Synced=False` / `ReleaseSynced=False` for manifest rendering, `OutputsResolved=False` for
outputs, `ResourcesReady=False` for `readyWhen`, and `WorkflowCompleted=False` with reason
`WorkflowRenderingFailed` for a WorkflowRun. When `ComponentRelease` creation or rendering
fails during auto-deploy, `FormatAutoDeployError` (`internal/controller/component/rejection_formatter.go`)
classifies the failure into developer parameter errors, template schema drift, platform
budget breaches, or transient cluster errors onto `Component.status.conditions`.

Retries follow each reconciler's existing behavior (see *Per-controller retry behavior on
render failures and timeouts* under **Known limitations** below): permanent release admission
rejections (`Component`, `ReleaseLine`, `Resource`, `Endpoint`) and render errors on
`ProjectReleaseBinding`, `ResourceReleaseBinding`, and `EndpointReleaseBinding` record a
`False` condition and stop retrying until the next spec change or resync, while
`ReleaseBinding` retries with controller-runtime's per-key exponential backoff (with every
retry bounded by the same guards).

- **Deterministic messages:** map keys render in sorted order and stop at the first error,
  and breach messages omit live spend, avoiding status-rewrite watch loops.
- **Bounded messages:** quoted fragments truncate at 256 bytes on a UTF-8 rune boundary
  (`template.TruncateFragment`), post-render failures cap at 20 entries, and
  `controller.NewCondition` caps condition messages at 8192 bytes.

## Configuration

Settings are cluster-wide, applied to the admission webhooks and rendering reconcilers.

| Flag | Environment variable | Helm value | Flag default | Chart default |
|---|---|---|---|---|
| `--cel-cost-limit` | `CEL_COST_LIMIT` | `controllerManager.manager.celCostLimit` | `0` (built-in `2000000`) | `null` |
| `--cel-budget-factor` | `CEL_BUDGET_FACTOR` | `controllerManager.manager.celBudgetFactor` | `0` (built-in `1`) | `null` |
| `--cel-foreach-item-limit` | `CEL_FOREACH_ITEM_LIMIT` | `controllerManager.manager.celForEachItemLimit` | `0` (built-in `100`) | `null` |
| `--cel-foreach-limit` | `CEL_FOREACH_LIMIT` | `controllerManager.manager.celForEachLimit` | `0` (built-in `10000`) | `null` |
| `--cel-patch-limit` | `CEL_PATCH_LIMIT` | `controllerManager.manager.celPatchLimit` | `0` (built-in `10000`) | `null` |
| `--cel-lists-range-limit` | `CEL_LISTS_RANGE_LIMIT` | `controllerManager.manager.celListsRangeLimit` | `0` (built-in `10000`) | `null` |
| `--render-timeout` | `RENDER_TIMEOUT` | `controllerManager.manager.renderTimeout` | `0` (disabled) | `"0"` |
| `--cel-cost-mode` | `CEL_COST_MODE` | `controllerManager.manager.celCostMode` | `warn` (`warn`, `enforce`, `off`) | `null` |

For all CEL limit knobs, Helm values default to `null` (flag omitted so env vars or
built-in defaults apply); setting `0` explicitly passes `--flag=0` to select the built-in
default and override any env var. Malformed environment values or invalid combinations
(e.g. `cel-foreach-item-limit > cel-foreach-limit`) fail startup rather than falling back.

To switch admission enforcement between warning and blocking modes during rollout via Helm (CLI flags take precedence over environment variables):

```bash
# Log admission warnings without blocking template writes:
helm upgrade --reuse-values --set controllerManager.manager.celCostMode=warn ...

# Enforce strict admission rejection (403 Forbidden on budget breach; 429 Too Many Requests when throttled):
helm upgrade --reuse-values --set controllerManager.manager.celCostMode=enforce ...
```

Raising the cost limit weakens the bound proportionally — the budget is derived from it — so
treat it as an escape hatch for a legitimate template, not a tuning knob.

## Non-breaking rollout guide

To adopt admission cost enforcement on an existing cluster without disrupting template authors:

1. **Upgrade with defaults (`celCostMode: null` -> built-in `warn`):**
   - No `CREATE` or `UPDATE` is rejected. Runtime guards (`2,000,000` per expression, `2,000,000` per render, `100` per-loop / `10,000` cumulative `forEach`, `10,000` `patches`) protect controllers immediately.
   - Admission emits Kubernetes warnings and Prometheus metrics (`openriti_cel_cost_validation_total`) for any template that is `OVER BUDGET`.
2. **Audit and add missing bounds (still in `warn` mode):**
   - Inspect admission warnings and webhook logs for flagged templates.
   - Add explicit `maxItems`, `maxProperties`, or `maxLength` at the field paths reported in the warning messages.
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
   - In `ValidateUpdate`, delegate to `webhook.ValidateTemplateUpdate` (`internal/webhook/template_update.go`) with lazy `schemautil.ExtractSchemasStrict` on `oldObj` so terminating objects and spec-unchanged metadata updates bypass cost checks.
4. **Register in `cmd/main.go`:** Add the webhook to `webhookSetups` passing `costOpts...` (constructed once from the resolved `--cel-cost-mode` and `celLimits`).
5. **Wire runtime guards:** Pass `template.WithLimits(p.celLimits)` when constructing the pipeline's `template.Engine`, attach `p.templateEngine.WithForEachBudget(ctx)` in `Render` if the kind supports `forEach`, and attach `template.WithReconcileBudget(ctx, r.CELLimits)` in the reconciler.
6. **Add guardrail test coverage:** Register the new kind in `TestAllDomainCostEstimators_Contract` (`internal/validation/cost/domain_contract_test.go`) and `TestAllTemplateWebhooks_CostWiringGuardrail` (`internal/webhook/cost_wiring_test.go`).

## Known limitations

- **Project-scoped templates (`ProjectType` / `ClusterProjectType`):** Handled at runtime
  via controller execution budgets rather than statically cost-checked by admission webhooks.
- **Direct Release CR creation (`ComponentRelease`, `ResourceRelease`, `EndpointRelease`, `ProjectRelease`):**
  Release admission webhooks (`ComponentRelease`, `ResourceRelease`, `EndpointRelease`) validate
  structural and CEL syntax of embedded template snapshots (while `ProjectRelease` does not yet
  have a validating admission webhook), and intentionally do not re-run static cost enforcement
  (`WebhookCostChecker.CheckCreate`), so controllers can continue cutting releases from
  grandfathered/ratcheted templates. Actors with direct `create` RBAC on Release CRDs can
  therefore bypass Layer 1 admission cost checks; runtime execution limits (`cel.CostLimit`,
  `CostBudget`, `forEach`, and patch caps) still bound rendering during reconciliation.
- **Consumer-side `openAPIV3Schema` validation coverage:** Static cost estimation relies on
  author-declared `maxItems`, `maxProperties`, and `maxLength` bounds. While `ComponentRelease`
  validates component/trait parameter payloads against `openAPIV3Schema` at admission,
  `WorkflowRun.spec.workflow.parameters`, `ResourceReleaseBinding.spec.resourceTypeEnvironmentConfigs`,
  `Project.spec.parameters`, and `ProjectReleaseBinding.spec.environmentConfigs` currently apply
  schema defaults without validating payload bounds against `openAPIV3Schema`. Consumers on
  those CRDs that exceed declared schema bounds are caught at render time by Layer 2 runtime
  cost and expansion guards rather than rejected at admission.
- **Per-controller retry behavior on render failures and timeouts:** Rendering reconcilers do
  not yet share a single uniform `template.IsTerminalRenderError` retry policy:
  - `ProjectReleaseBinding`, `ResourceReleaseBinding`, and `EndpointReleaseBinding` mark
    `Synced=False` and return `(ctrl.Result{}, nil)` on *any* render error (so a transient
    `--render-timeout` deadline breach stalls until the next spec update or periodic resync).
  - `ReleaseBinding` marks `ReleaseSynced=False` and returns the render error, retrying with
    controller-runtime exponential backoff even on deterministic cost/expansion breaches.
  - `ResourceReleaseBinding` `readyWhen` CEL breaches currently report `ResourcesReady=False`
    with reason `ResourcesProgressing`.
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
