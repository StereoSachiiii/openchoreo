# Admission flow, cost engine, and runtime guards

This page traces how a template CR moves from Kubernetes admission through static cost estimation, the UPDATE ratchet, and runtime reconciliation guards. For exact limits, flags, and metrics, see [[01_reference]].

## Admission execution flow

```mermaid
sequenceDiagram
    participant API as K8s API Server
    participant WH as Template Webhook<br/>(internal/webhook/*)
    participant SU as schemautil<br/>(extract.go and decltype_builder.go)
    participant DE as Domain Estimator<br/>(component, endpoint, project, resource, workflow)
    participant SE as SpecEstimator<br/>(spec_estimator.go)
    participant DC as declTypeCostEstimator<br/>(decltype_estimator.go)
    participant WC as WebhookCostChecker<br/>(webhook_checker.go)

    API->>WH: ValidateCreate or ValidateUpdate
    WH->>SU: ExtractAndValidateSchemas(params, envCfg, path, cfg)
    SU-->>WH: paramSchema, envSchema, boundWarnings, errs
    Note over WH: Return 422 immediately if schema or CEL syntax errors exist
    WH->>WC: CheckCreate or CheckUpdate(ctx, kind, name, estimateFn)
    WC->>WC: runWithTimeout (1s timer, 2 per kind inside 4 per pod sem, panic recover)
    WC->>DE: estimateNew(WithLimits, WithBudget)
    DE->>SU: SchemaToDeclType and decltype.ExtractFields
    DE->>SE: NewSpecEstimator(roots) and Resource().SetForEach or AddTemplate
    SE->>DC: env.EstimateCost(ast, recCoster) and cost.EnvOptions()
    DC-->>SE: CostEstimate and Pass-1 MissingBounds
    SE-->>WC: TemplateEstimate (Verdict and Violations)
    opt UPDATE and newEst is OVER BUDGET
        WC->>SU: Lazy ExtractSchemasStrict(oldObj, cfg)
        WC->>DE: estimateOld(...)
        WC->>WC: newEst.Regressions(oldEst)
    end
    WC->>WC: formatCostDiagnostics(est) and Prometheus metrics
    WC-->>WH: costWarnings, err
    WH-->>API: boundWarnings + costWarnings, err
```

## Admission entry points

Ten template webhooks under `internal/webhook/*/` run static cost estimation: `ComponentType`, `ClusterComponentType`, `Trait`, `ClusterTrait`, `EndpointType`, `ClusterEndpointType`, `ResourceType`, `ClusterResourceType`, `Workflow`, and `ClusterWorkflow`. All ten delegate `ValidateUpdate` to the shared generic helper `webhook.ValidateTemplateUpdate` (`internal/webhook/template_update.go`). `ProjectType` and `ClusterProjectType` have no admission webhook and rely on runtime guards.

### CREATE path

1. `ValidateCreate` runs structural OpenAPI and CEL type validation through `schemautil.ExtractAndValidateSchemas`. If any error exists, the webhook returns `422 Invalid` without running cost estimation.
2. `WebhookCostChecker.CheckCreate` returns immediately when `mode == off`. Otherwise it runs the domain estimator inside `runWithTimeout`.
3. The domain estimator builds schema and platform `DeclType` roots, walks the CRD spec into `SpecEstimator`, and calls `Result()`.
4. `SpecEstimator.Result()` checks the per-expression limit, the render-wide `forEach` cap, the trait patch cap, and the cumulative render budget. It returns `VerdictWithinBudget` or `VerdictOverBudget` with `[]Violation`.
5. On `VerdictOverBudget`, `enforce` mode denies admission. `warn` mode logs the diagnostic and returns UTF-8-safe split Warning headers (`<= 240 B` per line and `<= 3,800 B` total) appended to any Layer 2 `boundWarnings`.

### UPDATE path and ratchet

1. If `!newObj.DeletionTimestamp.IsZero()` and `equality.Semantic.DeepEqual(oldObj.Spec, newObj.Spec)` are both true, the webhook returns `nil, nil` before structural validation so finalizer removal on legacy CRs does not stall in `Terminating`.
2. The webhook validates `newObj`. If `oldObj.Spec` and `newObj.Spec` are equal, it skips cost estimation and returns `nil, nil`.
3. `WebhookCostChecker.CheckUpdate` estimates `newObj`. If `newEst.Verdict == VerdictWithinBudget`, it admits immediately and never extracts `oldObj`.
4. If `newEst` is `VerdictOverBudget`, `CheckUpdate` lazily extracts `oldObj` with `schemautil.ExtractSchemasStrict` under the same `SchemaDefaults` config (failing closed on schema error) and estimates `oldObj`.
5. `newEst.Regressions(oldEst)` matches violations in 4 passes (`matchViolations` in `internal/validation/cost/types.go`):
   - Pass 1 matches exact `(Key, Expression, Actual)`.
   - Pass 2 matches exact `(Expression, Actual)` for shifted untouched `EXPR_OVER_BUDGET` items.
   - Pass 3 matches exact `Key` for singleton caps (`template:budget`, `template:renderCap`, `template:patchCap`).
   - Pass 4 checks sorted-descending cost dominance on remaining `EXPR_OVER_BUDGET` items (`len(cur) <= len(prev)` and every `cur[k].Actual <= prev[k].Actual`), handling simultaneous list shift and edit or resource renames. On rejection, `sameKey` runs before descending pairing so in-place edits report the exact previous violation.
6. Any unmatched violation or any violation with `Actual > prev.Actual` is a regression. Moving from `math.MaxUint64` (unbounded) to any finite cost counts as progress. When both totals saturate at `math.MaxUint64`, `Regressions` compares `(UnboundedCount, BoundedTotalCost)` lexicographically so fixing one of several unbounded expressions is always allowed.
7. If there are zero regressions, `CheckUpdate` admits the update with a ratchet warning even in `enforce` mode. Otherwise it denies in `enforce` mode and warns in `warn` mode.

## Cost engine components

### Domain estimators

Five domain packages under `internal/validation/` reuse cached base `cel.Env` instances from `schemautil.BaseCELEnv(listsRangeLimit)` (which wires `template.BaseCELExtensions` and `cost.EnvOptions()`) and feed each CRD spec into `SpecEstimator`.

- `component/estimator.go` covers `ComponentType` and `Trait` (`EstimateComponentType`, `EstimateTrait`, `AddResourceTemplate`, `RecordPatchOps`). `foreach_types.go` binds `MapEntry.key` to `limits.MaxKubernetesNameLength` (`253`).
- `endpoint/estimator.go` covers `EndpointType` and `ClusterEndpointType`.
- `project/estimator.go` covers `ProjectType` and `ClusterProjectType` (`BuildProjectCELEnv`, `Estimate`). No admission webhook is wired yet.
- `resource/estimator.go` covers `ResourceType` and `ClusterResourceType`, including `spec.Outputs` via `AddTemplatedString`.
- `workflow/estimator.go` covers `Workflow` and `ClusterWorkflow`, including `RunTemplate`, `ExternalRefs[].Name`, and `Resources`.

### Static cost core (`internal/validation/cost/`)

- `spec_estimator.go` walks JSON templates and map keys, compiles CEL expressions, computes `forEach` sizes via `size(<expr>)`, tracks `Unlooped` expressions (`forEach`, `includeWhen`, `when`) so they are not multiplied by `LoopBound`, accumulates trait patch ops, and enforces `forEachLimit` and `patchLimit`.
- `decltype_estimator.go` implements `checker.CostEstimator` (`EstimateSize` and `EstimateCallCost` for custom `oc_*` functions and `add_string`) and exports `EnvOptions()` to override `cel-go`'s `list_distinct`, `list_join`, and `list_join_string` cost estimators.
- `types.go` defines `Option`, `ResolveLimits`, `TemplateEstimate`, `ExpressionEstimate`, `Violation`, `MissingBound`, and `Regressions(prev)`.
- `diagnostics.go` formats human-readable warnings and YAML remediation snippets, suppressing redundant child `[]` `maxLength` hints when the parent array already lacks `maxItems`.
- `webhook_checker.go` enforces admission modes, the `1s` watchdog, the 2-tier semaphore, panic recovery, UTF-8-safe warning splitting, and Prometheus metrics. `CheckUpdate` holds one semaphore slot pair and one `1s` timer across both `estimateNew` and lazy `estimateOld`.

## Runtime guards (`internal/template/`)

Runtime rendering enforces the same `CELExecutionLimits` as static admission.

- **Per-expression limit (`engine.go` and `engine_cache.go`).** `Engine` accepts `WithLimits(cfg)` and falls back to `limits.CELExecutionLimits.Resolve()` so `NewEngine()` is always bounded. Every compiled `cel.Program` runs with `cel.CostLimit(costLimit)`, `cel.InterruptCheckFrequency(100)`, and `CustomFunctionCostOptions()`.
- **Cumulative render budget (`budget.go`).** `WithReconcileBudget` attaches a mutex-guarded `CostBudget` to `context.Context`.
- **`forEach` and patch caps (`foreach.go`).** `ToIterableItems` counts the collection length and calls `CheckForEachLimit(ctx, n)` before copying or sorting maps, rejecting oversized collections in O(1) memory. `mapToSortedEntries` sorts map keys alphabetically for deterministic output. Trait patches are capped at `10,000`.
- **Custom function costs (`custom_functions.go`).** `BaseCELExtensions(cfg)` configures `ext.Lists(ext.ListsMaxRangeSize(...))` and `CustomFunctions()` without importing `cel-go/checker`. `customFunctionCostEstimator` computes runtime costs for `oc_hash`, `oc_merge`, `oc_generate_name`, `oc_dns_label`, and `oc_generate_name_limit` with `traversalCost`.
- **Controller terminal errors.** `internal/controller/component/controller.go`, `internal/controller/resource/controller.go`, and `internal/controller/endpoint/controller.go` treat `Invalid` and `BadRequest` admission rejections as terminal. Controllers never inject `SchemaDefaults` during reconciliation, so enabling `schemaDefaults.enabled=true` does not break already-released resources.
