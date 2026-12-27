# CEL Cost Enforcement (Runtime)

> For admission-time static CEL cost estimation, the UPDATE ratchet, Prometheus metrics,
> and opt-in `schemaDefaults`, see [Static CEL Cost Enforcement](./static-cost-enforcement.md).

Templates are tenant-authored and rendered in the controller. Without bounds, a single
expression such as

```cel
${size(lists.range(2000).map(x, lists.range(2000).map(y, x + y)))}
```

(4M inner iterations, ~1s CPU) runs per evaluation, per expression, per reconcile. The
runtime guards below bound that work during reconciliation. They live in `internal/limits`,
`internal/template`, `internal/schema`, the five rendering pipelines under
`internal/pipeline`, and `internal/controller`.

```mermaid
flowchart LR
    CR["Admitted Template CR"] --> Rec["Controller Reconcile"]
    Rec --> Budget["Seed CostBudget (2M) & ForEachBudget (100/loop, 10k/render)"]
    Budget --> Eval["cel.Program (cel.CostLimit 2M + riti_* CostTracking)"]
    Eval --> Fan["forEach / patch / lists.range caps"]
    Fan --> Out["Rendered Manifests or Deterministic Condition Error"]
```

Three layers cover what the others cannot see, plus schema `$ref` limits and a wall-clock backstop:

| Guard | Scope | Default | Error |
|---|---|---|---|
| `cel.CostLimit` | One expression | `2,000,000` units | `ErrCostLimitExceeded` |
| `CostBudget` | Attached: one reconcile; fallback: one `Render` | `cost limit × 1` (`2,000,000` units) | `ErrCostBudgetExceeded` |
| Custom-function estimator | `riti_*` data traversal | same tracker as the limit | (feeds the two above) |
| `forEach` item / render caps | Single loop (runtime-only) / cumulative per render | `100` / `10,000` | `ErrExpansionLimitExceeded` |
| Patch operations | Per component render | `10,000` | `ErrExpansionLimitExceeded` |
| `lists.range` size | Elements per call | `10,000` | plain evaluation error |
| Schema `$ref` expansion | Depth / total expanded nodes | `64` / `20,000` | plain schema error |
| Render timeout | Wall clock per rendering step | disabled (`0`) | `context.DeadlineExceeded` |

## Per-expression cost limit

Every CEL program compiles with `cel.CostLimit`. cel-go meters evaluation and aborts once
accumulated cost crosses the limit, regardless of input shape.

The `2,000,000` default (`limits.DefaultCELExpressionLimit` in `internal/limits/limits.go`)
provides ~10× single-expression headroom above the heaviest expression in the shipped
`samples/getting-started` `ComponentType`, `Trait`, `ResourceType`, and `Workflow` corpus
(~195,000 static units; ~580,000 cumulative static units for `service-with-autoscaling`,
and ~69,437 runtime reconcile max) while staying under Go's ~2.68M cost-unit memory cliff.
If a legitimate template starts tripping the limit after an upgrade, raise it with
`--cel-cost-limit` (below) and file the template as a data point.

## Cumulative cost budget

A per-expression limit alone is bypassed by volume (many cheap expressions in one CR).
Each rendering reconciler attaches a per-reconcile `CostBudget` via
`template.WithReconcileBudget`, shared across manifests, outputs, `readyWhen`, and
WorkflowRun `externalRef` name evaluations. Outside a reconcile, `Engine.Render` falls
back to a single-call budget so rendering is never unbounded.

Because the default budget is `cost limit × 1` (`limits.DefaultCELBudgetFactor = 1`), it is
the *tighter* of the two bounds: a reconcile gets, in total, what one expression is allowed.

Once exhausted, further evaluations fail immediately before running. Concrete evaluation
errors still report ahead of a budget breach while still charging the budget for work done.

## Custom-function cost accounting

cel-go charges an unknown overload roughly O(1). The `riti_*` functions (`riti_hash`,
`riti_generate_name`, `riti_dns_label`, `riti_generate_name_limit`, `riti_merge`) walk tenant data,
so an `interpreter.ActualCostEstimator` charges them by bytes or elements walked, feeding
the same tracker as the limit and the budget.

Dispatch is by function name, because `DynType` arguments block overload resolution.
**A new `riti_*` function ships unmetered unless it is added to
`customFunctionCostEstimator.CallCost` in `internal/template/custom_functions.go` (and the
static estimator in `internal/validation/cost/call_costs.go`).**

String interpolation runs in a single pass with a byte builder so non-CEL string work
stays linear in input and output size.

## Expansion and schema guards

Fan-out happens *between* evaluations, where neither the limit nor the budget is metered:
one cheap `forEach` expression can drive thousands of sub-renders.

- **`forEach` item cap (`100` per loop, runtime-only) & cumulative render cap (`10,000` per render).**
  Checked before any copying, sorting, or sub-render fan-out via `template.Engine.EvalForEach`,
  `template.ToIterableItems`, and `template.CheckForEachLimit`, so an oversized collection costs
  only the length check. Iteration is lazy and checks `ctx.Err()` per item. Applies across
  ComponentType resources, trait creates/patches/removes, post-render validations, EndpointTypes,
  and ProjectTypes on a single render-scoped budget (`Engine.WithForEachBudget`). Static admission
  enforces only the cumulative `10,000` cap so shipped templates looping over bounded platform
  collections (`workload.endpoints`: `128`, `configFileList`: `512`) pass admission without false
  rejections.
- **Patch operation cap (`10,000` per component render, `limits.DefaultCELPatchLimit`).**
  Enforced in `trait.Processor`, counting `targets × operations` before evaluating patch CEL
  expressions.
- **`lists.range()` size cap (`10,000` elements, `limits.DefaultCELListsRangeLimit`).**
  Checked by `ext.ListsMaxRangeSize` before slice allocation, because cel-go meters
  `lists.range` only after allocating.
- **Schema `$ref` expansion cap (depth `64`, `20,000` nodes).** Enforced in
  `internal/schema/ref_resolver.go` during deep-copying and resolution (including `enum`,
  `default`, and sibling payloads) to prevent exponential DAG or payload-amplification DoS.

## Render timeout

An opt-in wall-clock backstop (`0` = disabled) for work the cost model measures imperfectly
(such as `split()` on very large strings). Derived inside each rendering entry point so
cluster API reads interleaved with rendering never consume the render deadline.

## Failure surface

A breach is reported on the object's conditions, not only in the logs: `Synced=False` /
`ReleaseSynced=False` for manifest rendering, `OutputsResolved=False` for outputs,
`ResourcesReady=False` for `readyWhen`, and `WorkflowCompleted=False` with reason
`WorkflowRenderingFailed` for a WorkflowRun. When `ComponentRelease` creation or rendering
fails during auto-deploy, `FormatAutoDeployError`
(`internal/controller/component/rejection_formatter.go`) maps webhook and budget errors onto
`Component.status.conditions` and `ReleaseLine.status.conditions`.

Retries follow each reconciler's existing behavior (see *Per-controller retry behavior on
render failures and timeouts* under **Known gaps** below): permanent release admission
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

These runtime limits are shared with static admission estimation (see
[Static CEL Cost Enforcement](./static-cost-enforcement.md#configuration) for admission mode
and `schemaDefaults` flags).

| Flag | Environment variable | Helm value | Flag default | Chart default |
|---|---|---|---|---|
| `--cel-cost-limit` | `CEL_COST_LIMIT` | `controllerManager.manager.celCostLimit` | `0` (built-in `2000000`) | `null` |
| `--cel-budget-factor` | `CEL_BUDGET_FACTOR` | `controllerManager.manager.celBudgetFactor` | `0` (built-in `1`) | `null` |
| `--cel-foreach-item-limit` | `CEL_FOREACH_ITEM_LIMIT` | `controllerManager.manager.celForEachItemLimit` | `0` (built-in `100`) | `null` |
| `--cel-foreach-limit` | `CEL_FOREACH_LIMIT` | `controllerManager.manager.celForEachLimit` | `0` (built-in `10000`) | `null` |
| `--cel-patch-limit` | `CEL_PATCH_LIMIT` | `controllerManager.manager.celPatchLimit` | `0` (built-in `10000`) | `null` |
| `--cel-lists-range-limit` | `CEL_LISTS_RANGE_LIMIT` | `controllerManager.manager.celListsRangeLimit` | `0` (built-in `10000`) | `null` |
| `--render-timeout` | `RENDER_TIMEOUT` | `controllerManager.manager.renderTimeout` | `0` (disabled) | `"0"` |

`0` means "use the built-in limit" in `internal/limits/limits.go`. When a chart value is
`null`, the chart omits the CLI flag so the controller uses its built-in default or the
corresponding environment variable. Precedence is CLI flag > environment variable > built-in
default.

Malformed environment values or invalid combinations (such as
`cel-foreach-item-limit > cel-foreach-limit`) fail startup rather than falling back, and
the Helm schema rejects an invalid duration at install time. Raising the cost limit weakens
the bound proportionally — the budget is derived from it — so treat it as an escape hatch
for a legitimate template, not a tuning knob.

## Known gaps

- `ProjectType` and `ClusterProjectType` do not have admission cost webhooks; runtime guards
  are their only defense. All 10 other template CRDs are gated statically at admission (see
  [Static CEL Cost Enforcement](./static-cost-enforcement.md)).
- **Direct Release CR creation (`ComponentRelease`, `ResourceRelease`, `EndpointRelease`, `ProjectRelease`):**
  Release admission webhooks (`ComponentRelease`, `ResourceRelease`, `EndpointRelease`) validate
  structural and CEL syntax of embedded template snapshots (while `ProjectRelease` does not yet
  have a validating admission webhook) and intentionally do not re-run static cost enforcement
  (`WebhookCostChecker.CheckCreate`), so controllers can continue cutting releases from
  grandfathered/ratcheted templates. Runtime execution limits still bound rendering during
  reconciliation.
- **Consumer-side `openAPIV3Schema` validation coverage:** `WorkflowRun.spec.workflow.parameters`,
  `ResourceReleaseBinding.spec.resourceTypeEnvironmentConfigs`, `Project.spec.parameters`, and
  `ProjectReleaseBinding.spec.environmentConfigs` currently apply schema defaults without
  validating payload bounds against `openAPIV3Schema`; oversized inputs are caught at render
  time by runtime cost and expansion guards rather than at admission.
- **Per-controller retry behavior on render failures and timeouts:** Rendering reconcilers do
  not yet share a single uniform `template.IsTerminalRenderError` retry policy (`ProjectReleaseBinding`,
  `ResourceReleaseBinding`, and `EndpointReleaseBinding` halt on any render error including
  transient `--render-timeout`, `ReleaseBinding` retries deterministic cost breaches with
  backoff, and `ResourceReleaseBinding` `readyWhen` breaches report `ResourcesProgressing`).
- The authorization CEL runtime (`internal/authz`) is not covered by these guards.
- Whole-collection identifier references (`${parameters.foo}`) charge roughly constant
  regardless of the collection's size.
