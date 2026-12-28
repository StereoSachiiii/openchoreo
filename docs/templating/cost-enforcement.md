# CEL Cost Enforcement

Templates are tenant-authored and rendered in the controller. Without bounds, a single
expression such as

```cel
${size(lists.range(2000).map(x, lists.range(2000).map(y, x + y)))}
```

(4M inner iterations, ~1s CPU) runs per evaluation, per expression, per reconcile. The
runtime guards below bound that work across `internal/limits`, `internal/template`,
`internal/schema`, the five rendering pipelines under `internal/pipeline`, and
`internal/controller`.

| Guard | Scope | Default | Error |
|---|---|---|---|
| `cel.CostLimit` | One expression | 2,000,000 units | `ErrCostLimitExceeded` |
| `CostBudget` | Reconcile (fallback: single `Render`) | cost limit × 1 | `ErrCostBudgetExceeded` |
| Custom-function estimator | `riti_*` data traversal | feeds limit & budget | (feeds the two above) |
| `forEach` item / render caps | Single loop / cumulative per render | 100 / 10,000 | `ErrExpansionLimitExceeded` |
| Patch operations | Cumulative per component render | 10,000 | `ErrExpansionLimitExceeded` |
| `lists.range` size | Elements per call | 10,000 | plain evaluation error |
| Schema `$ref` expansion | Depth / total expanded nodes | 64 / 20,000 | plain schema error |
| Render timeout | Wall clock per rendering step | disabled (`0`) | `context.DeadlineExceeded` |

Defaults live in `internal/limits/limits.go`.

## Per-expression cost limit

Every CEL program compiles with `cel.CostLimit`. cel-go meters evaluation and aborts once
accumulated cost crosses the limit, regardless of input shape.

The 2,000,000 default leaves ~55× headroom over the heaviest shipped template expression
(~36,000 units) while keeping per-evaluation memory bounded. Treat `--cel-cost-limit` as
an escape hatch for a legitimate template, not a tuning knob.

## Cumulative cost budget

A per-expression limit alone is bypassed by volume (many cheap expressions in one CR).
Each rendering reconciler attaches a per-reconcile `CostBudget` via
`template.WithReconcileBudget`, shared across manifests, outputs, `readyWhen`, and
WorkflowRun `externalRef` name evaluations. Outside a reconcile, `Engine.Render` falls
back to a single-call budget so rendering is never unbounded.

Once exhausted, further evaluations fail immediately before running. Concrete evaluation
errors still report ahead of a budget breach while still charging the budget for work done.

## Custom-function cost accounting

cel-go meters unknown overloads as O(1). `customFunctionCostEstimator` in
`internal/template/custom_functions.go` meters `riti_hash`, `riti_generate_name`,
`riti_dns_label`, `riti_generate_name_limit`, and `riti_merge` by traversed bytes/entries
on the same cost tracker as built-ins.

Dispatch is by function name because `DynType` inputs can bypass overload resolution.
**Any new `riti_*` function that walks input data must be added to
`customFunctionCostEstimator.CallCost`.**

String interpolation runs in a single pass with a byte builder so non-CEL string work
stays linear in input and output size.

## Expansion and schema guards

Fan-out happens between CEL evaluations where the cost meter cannot see it:

- **`forEach` item cap (default 100 per loop) & render cap (default 10,000 per render).**
  Enforced by `template.CheckForEachLimit` via `template.Engine.EvalForEach` and
  `template.ToIterableItems` before any copying or sub-rendering runs. Applies uniformly
  to ComponentType resources, trait creates/patches/removes, post-render validations,
  EndpointTypes, and ProjectTypes. Iteration is lazy and checks `ctx.Err()` per item.
- **Patch operation cap (default 10,000 per component render).** Enforced in
  `trait.Processor` across all traits in one render, counting `targets × operations`
  before evaluating patch operation CEL expressions.
- **`lists.range()` size cap (default 10,000 elements).** Checked by `ext.ListsMaxRangeSize`
  before slice allocation, because cel-go meters `lists.range` only after allocating.
- **Schema `$ref` expansion cap (depth 64, 20,000 nodes).** Enforced in
  `internal/schema/ref_resolver.go` during deep-copying and resolution (including `enum`,
  `default`, and sibling payloads) to prevent exponential DAG or payload-amplification DoS.

## Render timeout

An opt-in wall-clock backstop (`0` = disabled) for work the cost model measures imperfectly
(such as `split()` on very large strings). Derived inside each rendering entry point so
cluster API reads interleaved with rendering never consume the render deadline.

## Failure surface

Breaches surface on object conditions (`Synced=False` / `ReleaseSynced=False`,
`OutputsResolved=False`, `ResourcesReady=False`, or `WorkflowCompleted=False` with reason
`WorkflowRenderingFailed`) and retry with controller-runtime's normal exponential backoff.

- **Deterministic messages:** map keys render in sorted order and stop at the first error,
  and breach messages omit live spend, avoiding status-rewrite watch loops.
- **Bounded messages:** quoted fragments truncate at 256 bytes on a UTF-8 rune boundary
  (`template.TruncateFragment`), post-render failures cap at 20 entries, and
  `controller.NewCondition` caps condition messages at 8192 bytes.

## Configuration

All settings are cluster-wide and applied to every control-plane rendering reconciler.

| Flag | Environment variable | Helm value (`controllerManager.manager.*`) | Built-in default |
|---|---|---|---|
| `--cel-cost-limit` | `CEL_COST_LIMIT` | `celCostLimit` | `2000000` |
| `--cel-budget-factor` | `CEL_BUDGET_FACTOR` | `celBudgetFactor` | `1` |
| `--cel-foreach-item-limit` | `CEL_FOREACH_ITEM_LIMIT` | `celForEachItemLimit` | `100` |
| `--cel-foreach-limit` | `CEL_FOREACH_LIMIT` | `celForEachLimit` | `10000` |
| `--cel-patch-limit` | `CEL_PATCH_LIMIT` | `celPatchLimit` | `10000` |
| `--cel-lists-range-limit` | `CEL_LISTS_RANGE_LIMIT` | `celListsRangeLimit` | `10000` |
| `--render-timeout` | `RENDER_TIMEOUT` | `renderTimeout` | `"0"` (disabled) |

For all CEL limit knobs, Helm values default to `null` (flag omitted so env vars or
built-in defaults apply); setting `0` explicitly passes `--flag=0` to select the built-in
default and override any env var. Malformed environment values or invalid combinations
(e.g. `cel-foreach-item-limit > cel-foreach-limit`) fail startup rather than falling back.

## Known gaps

- Admission does not statically gate CEL cost yet; hostile templates are rejected at
  render time.
- The authorization CEL runtime (`internal/authz`) is not covered by these guards.
- Whole-collection identifier references (`${parameters.foo}`) charge roughly constant
  regardless of collection size.
