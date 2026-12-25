# Core decisions and known tradeoffs

This page records why the cost framework is shaped the way it is, the tradeoffs that remain open, and the branch hygiene check for the two-branch split.

## Core architectural decisions

### 1. Two-branch PR split
The work is split into `feat/701-cel-cost-clean` (Layer 1: static cost engine, webhooks, Workload CRD sync, and render-wide caps) and `feat/701-cel-cost-layer2` (Layer 2: opt-in `schemaDefaults`, `BoundedSchema`, release webhook enforcement, `openchoreo-api` wiring, and Helm flags) so reviewers can land core DoS protection without coupling it to schema-defaulting policy.

### 2. Single render-wide `forEach` cap (`10,000`)
A separate per-loop cap (`100` or `500`) added no safety beyond `DefaultCELForEachLimit = 10,000` and `DefaultCELRenderBudget = 2,000,000`, and it conflicted with platform CRD bounds (`envs`: `1024`, `configVolumes`: `512`). Admission and runtime enforce one cumulative cap of `10,000` expansions per render. Unbounded `forEach` loops (`524,287 > 10,000`) are rejected with missing-bounds remediation.

### 3. Platform schema defaults calibrated to `500`
`DefaultSchemaDefaultsMaxItems = 500`, `DefaultSchemaDefaultsMaxProperties = 500`, and `DefaultSchemaDefaultsMaxLength = 32,768` allow 1D `.map()` expressions within `2,000,000` and up to 20 defaulted `forEach` loops within `10,000`.

### 4. `forEach` bounds via `cel-go` `size(<expr>)` interception
Hand-written AST unwrapping duplicated size logic and failed on literals, `+`, ternaries, and `split` or `flatten`. `ResourceScope.SetForEach` compiles `size(<expr>)` through `estimateCollectionSize`, rejects non-collection types (allowing `list`, `map`, and `dyn`), and captures `ComputedSize()` from `checker.Cost` using `declTypeCostEstimator`.

### 5. Flat `cost` API (`Violations` and `Regressions`)
`SpecEstimator.Result()` populates `TemplateEstimate.Violations` once. `TemplateEstimate.Regressions(prev)` is the single UPDATE ratchet API covering all 4 violation kinds (`EXPR_OVER_BUDGET`, `RENDER_CAP`, `PATCH_CAP`, `TOTAL_BUDGET`) via 4-pass matching and lexicographic `(UnboundedCount, BoundedTotalCost)` comparison on saturated baselines. `diagnostics.go` formats `TemplateEstimate` directly from `Violations` and Pass-1 `MissingBounds`.

### 6. Platform map bounds and binary verdicts
A controller audit showed that `WorkflowMetadataContext.Labels` copies Kubernetes `ObjectMeta.Labels`, `*MetadataContext.Annotations` and `DataPlaneData.Annotations` copy `ObjectMeta.Annotations` (capped by Kubernetes's `256 KiB` total annotation limit), and non-workflow `MetadataContext.Labels` is controller-built `standardLabels` (5 to 9 fixed keys).

- Non-workflow `MetadataContext.Labels` is bounded to `limits.MaxMetadataLabels = 16`.
- Annotation maps use `limits.MaxAnnotationEntries = 52,428` (a practical ceiling derived from 5-byte JSON entries; Kubernetes enforces `256 KiB` on raw `sum(len(k)+len(v))`) and `limits.MaxAnnotationValueLength = 262,144`. `oc_merge` has no heuristic fallback and fails closed to `math.MaxUint64` on unknown-size operands.
- `WorkflowMetadataContext.Labels` keeps `MaxElements = 0` (unbounded).
- Verdicts are binary (`WITHIN BUDGET` or `OVER BUDGET`). Unestimatable costs and loop bounds use `math.MaxUint64` and render as `"unbounded"`.

### 7. Embedded `Workload` CRD bounds vs `internal/limits` constants
Static CEL cost estimation runs at `ComponentType` admission time, before any `Workload` CR exists. Unlike `parameters` and `environmentConfigs` (which come from user-authored `openAPIV3Schema`), `workload` is injected into the CEL environment by reflecting `context.ComponentContext` (`WorkloadData`) in `internal/validation/decltype/reflect.go`, and Go reflection cannot see `+kubebuilder:validation:MaxItems` / `MaxLength` tags.

- **From embedded `Workload` CRD (`config/crd/bases/openchoreo.dev_workloads.yaml`):** `mustExtractWorkloadCRDBounds()` reads `ImageLength`, `Commands`, `Args`, `EnvVars`, `FileVars`, `Endpoints`, `Visibilities`, `EndpointDependencies`, and `ResourceDependencies` directly from `config/crd.FS`. Because `controller-gen` requires literal numbers in kubebuilder tags and cannot reference Go constants, the generated CRD YAML is the single source of truth and avoids maintaining duplicate numbers in Go. Missing properties or bounds panic at package init so schema renames fail loudly in `go test`.
- **From `internal/limits/limits.go`:** Bounds that do not exist on any OpenChoreo CRD — Kubernetes-wide limits (`MaxKubernetesNameLength`, `MaxDNSLabelLength`) and renderer-synthesized context fields (`MaxMetadataLabels`, `MaxMetadataPodSelectors`, `MaxConfigVolumeMounts`, `MaxContainerEnvFromEntries`, `MaxEndpointBackendRefs`, `MaxEndpointResourcesPerEp`, `MaxWorkflowExternalRefs`) — live as Go constants in `internal/limits`.

## Known design tradeoffs

1. **Un-cancellable `cel-go` worker slots.** `cel-go` does not accept `context.Context`, so a timed-out evaluation holds its semaphore slot until it finishes. The 2-tier semaphore (`2` per webhook inside `4` pod-wide) prevents one noisy CRD from starving all other webhooks.
2. **Global multiset dominance in UPDATE ratchet.** `Regressions` checks sorted-descending dominance on remaining `EXPR_OVER_BUDGET` items (`len(cur) <= len(prev)` and `cur[k].Actual <= prev[k].Actual`), so simultaneous list shift and edit or resource renames succeed without false regressions. Cross-resource cost swaps that reduce peak and total cost (for example `[deploy: 10M, svc: 5M]` to `[deploy: 4M, svc: 8M]`) are permitted.
3. **Cumulative render budget (`budgetFactor = 1`).** The default render budget (`2,000,000`) equals the single-expression ceiling to match upstream runtime budgets. Templates with many moderate expressions can breach `TOTAL_BUDGET` unless `celBudgetFactor` is raised.
4. **Metadata-only updates on already-invalid legacy CRs.** Non-terminating metadata edits still run structural validation before `DeepEqual(old.Spec, new.Spec)` to preserve upstream `ValidateUpdate` order, so already-invalid legacy CRs still return `422`. Terminating objects with unchanged `.spec` bypass validation so finalizer removal never stalls.
5. **`metadata.labels` controller coupling.** Non-workflow `metadata.labels` assumes controllers populate only fixed `standardLabels` (`<= 16`). Copying user `ObjectMeta.Labels` into that map later will undercount unless the bound is reset to `0`.
6. **`warn`-mode asymmetry with `schemaDefaults`.** Enabling `schemaDefaults.enabled=true` causes the 3 release webhooks to reject oversized parameters with `422 Invalid` even when `celCostMode=warn`.
7. **`cel-go` `EstimateCallCost` fail-closed rule.** Returning `nil` from `EstimateCallCost` for a custom function falls back to O(1) cost (`1`), not `math.MaxUint64`. Fail-closed custom call estimators must return `&checker.CallEstimate{CostEstimate: checker.CostEstimate{Min: 1, Max: math.MaxUint64}}`.
8. **OpenAPI map keys assumed `<= 253` bytes.** `extv1.JSONSchemaProps` has no `propertyNames.maxLength` keyword, so OpenAPI v3 cannot bound map key lengths and `openchoreo-api` cannot advertise a key-length cap. Keeping `limits.MaxKubernetesNameLength` (`253` bytes) in `decltype_builder.go` and `foreach_types.go` avoids unfixable rejections on legitimate `forEach` map templates (`oc_generate_name(..., item.key)` and string concatenation); runtime `cel.CostLimit` and `CostBudget` (`2,000,000`) backstop adversarial oversized keys.
9. **Embedded `Workload` CRD vs cluster CRD drift.** `internal/validation/decltype/reflect.go` embeds `openchoreo.dev_workloads.yaml` at build time via `config/crd.FS` (the same `embed.FS` already used by `pkg/mcp/tools/crdschema.go`). Two drift cases remain: (a) locally editing kubebuilder markers in `api/v1alpha1/workload_types.go` without running `make manifests` leaves the embedded YAML stale until regenerated (caught by CI manifest checks); (b) running a newer controller/webhook binary against an older `Workload` CRD installed in a cluster causes static estimation to assume bounds the API server does not yet enforce. As with compiled `api/v1alpha1` structs, CRDs must be upgraded before or alongside the controller binary.

## Open findings

Open review findings live in [[07_issue_tracker]] to keep this page focused on design decisions.

## Branch hygiene check

After syncing Layer 1 into Layer 2, verify zero drift on Layer 1 core paths:

```bash
git diff --stat feat/701-cel-cost-clean..feat/701-cel-cost-layer2 -- \
	internal/limits/limits.go internal/template/ internal/validation/decltype/ \
	internal/validation/component/cel_env.go internal/validation/component/estimator.go \
	internal/validation/resource/estimator.go internal/validation/workflow/estimator.go \
	internal/validation/schemautil/decltype_builder.go \
	internal/validation/cost/decltype_estimator.go internal/validation/cost/spec_estimator.go \
	internal/validation/cost/diagnostics.go
```
