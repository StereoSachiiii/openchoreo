# User-facing behavior and rollout guide

This page describes what template authors and operators see in each enforcement mode and failure scenario, followed by the cluster rollout procedure. For the full repository guides, see `docs/templating/static-cost-enforcement.md` (admission, ratchet, and `schemaDefaults`) and `docs/templating/cost-enforcement.md` (runtime guards).

## Enforcement modes

Configure admission mode with `--cel-cost-mode` or `CEL_COST_MODE`.

| Mode | Budget, render-cap, or patch-cap breach | Watchdog timeout, full semaphore, or internal error |
|---|---|---|
| `warn` (default) | Admitted with Kubernetes Warning headers and a structured log entry. | Admitted with a `"CEL cost analysis skipped: ..."` warning. |
| `enforce` | Rejected with an actionable remediation message. | Rejected (`429 TooManyRequests` when the semaphore is full, or an error on timeout or panic). |
| `off` | Cost estimation is skipped. Schema `boundWarnings` are still emitted when `schemaDefaults.enabled=true`. | Not applicable. |

## User scenarios

### 1. Author omits `maxItems`, `maxProperties`, or `maxLength` (`schemaDefaults.enabled=false`)

- Inside `declTypeCostEstimator`, `MaxElements == 0` falls back to the `1.5 MiB` object ceiling (`MaxObjectSizeBytes = 1,572,864`) and records a `MissingBound` in Pass 1. Untyped schema strings (`DynType` accessed as `string`) also use `DefaultMaxLength` (`1,572,862`) and record a `maxLength` `MissingBound`.
- If the expression stays cheap (such as passing `parameters.tags` through without iterating), admission succeeds silently. Missing bounds are reported only when an expression breaches a limit.
- If the expression exceeds `2,000,000` cost or `10,000` expansions, the diagnostic reports the violating resource, field path, expression, actual cost versus limit, and a `Missing OpenAPI Schema Constraints Detected:` block with the exact YAML path and copy-paste remediation (`maxItems: 50`, `maxProperties: 20`, or `maxLength: 100`).
- `suppressRedundantChildBounds` in `internal/validation/cost/diagnostics.go` suppresses child `[]` `maxLength` hints when the parent array already lacks `maxItems`.

### 2. CEL expression exceeds budget with explicit bounds

- **Single expression over `2,000,000` (`ViolationKindExprOverBudget`).** Reports the resource ID, field path, exact expression, cost versus limit, and advice to simplify nested comprehensions or reduce collection bounds.
- **Cumulative total over `2,000,000` (`ViolationKindTotalBudget`).** When no single expression exceeds `2,000,000`, `formatCumulativeContributors` lists the top 5 expressions ranked by `rawCost * loopBound`.

### 3. `forEach` expansions exceed `10,000` (`ViolationKindRenderCap`)

- Reports that worst-case `forEach` expansions exceeded `10,000` and advises reducing `maxItems` or `maxProperties` across template resources.
- `buildRenderCapViolation` reports the highest-bound looped resource and collects `MissingBounds` from all looped resources.

### 4. `schemaDefaults.enabled=true` (Layer 2) causes a template to exceed a cap

Each unbounded array or map in `spec.parameters` defaults to `500` items or properties (`32,768` characters for strings). A nested comprehension (`500 * 500`) exceeds `2,000,000`, and more than 20 defaulted `forEach` loops exceed `10,000`.

- Template admission emits at most 1 aggregated warning from `schemautil.aggregateBoundWarnings` (for example, `6 schema fields using platform defaults: ... (+3 more)`), plus the over-budget rejection in `enforce` mode or split Warning headers in `warn` mode.
- Release webhooks (`ComponentRelease`, `ResourceRelease`, and `EndpointRelease`) return `422 Invalid` with `schema.DefaultBoundsRejectionSuffix` for payloads exceeding `500` or `32,768`, **even when `celCostMode=warn`**.
- To fix the template, declare explicit tighter bounds (such as `maxItems: 50`) in `openAPIV3Schema`. Author-declared bounds always override platform defaults.

### 5. Author iterates an unbounded platform field

- `WorkflowMetadataContext.Labels` has `MaxElements = 0` and produces `VerdictOverBudget` with `math.MaxUint64` (displayed as `"unbounded"`).
- `*MetadataContext.Annotations` and `DataPlaneData.Annotations` use Kubernetes's `256 KiB` ceiling (`88,704` entries and `256 KiB` per value). Single-pass `riti_merge` and 1D `.map()` pass, while `forEach` and O(N^2) expressions fail. Non-workflow `metadata.labels` is bounded to `16`.
- `formatOverBudgetHint` points to `openAPIV3Schema` only when `MissingBounds` are present or the expression references `parameters` or `environmentConfigs`. Unbounded platform roots emit `"platform field has no static size bound; avoid iterating it in forEach or comprehensions"`.

### 6. Updating an existing over-budget template

- Terminating metadata-only updates bypass structural validation so finalizer removal on legacy CRs never stalls in `Terminating`.
- Non-terminating updates with an unchanged `.spec` skip cost checks after structural validation.
- Updates that become `WITHIN BUDGET` are admitted immediately.
- Updates that remain `OVER BUDGET` are admitted with an `"allowed by ratchet"` warning only if `newEst.Regressions(oldEst)` finds no newly introduced or worsened violation. Moving from `"unbounded"` to any finite cost counts as progress.

## Non-breaking rollout steps

1. **Upgrade with defaults.** Keep `celCostMode: null` (`warn`) and `schemaDefaults.enabled: null` (`false`). Admission rejects nothing, and runtime guards take effect immediately.
2. **Audit and bound templates.** Review admission warnings and add explicit `maxItems`, `maxProperties`, and `maxLength` bounds to offending templates.
   > [!WARNING]
   > Do not set `--set schemaDefaults.enabled=true` until you verify that no existing `ComponentRelease`, `ResourceRelease`, or `EndpointRelease` payload exceeds `500` items or `32,768` characters. Enabling `schemaDefaults` makes those 3 release webhooks return `422 Invalid` immediately, even while `celCostMode=warn`.
3. **Enable enforcement.** Set `celCostMode=enforce` via Helm or `CEL_COST_MODE`. Existing over-budget templates continue to work, and the UPDATE ratchet blocks only regressions.
