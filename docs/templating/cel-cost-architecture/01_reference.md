# CEL cost enforcement reference

This page is the single reference for packages, hard ceilings, configuration precedence, size bound resolution, Layer 2 scope, and Prometheus metrics.

## Package map

| Package | Responsibility | Key files |
|---|---|---|
| `internal/limits/` | Pure value types and defaults (`CELExecutionLimits`, `SchemaDefaults`, and non-CRD platform bounds) with zero globals. | `limits.go`, `schema_defaults.go` |
| `internal/config/` | Shared `FlagSchemaDefaults*` CLI flag name constants used by both binaries. | `loader.go` |
| `internal/schema/` | `$ref` resolution, opt-in `InjectDefaultBounds`, `BoundedSchema` projection, and `DefaultBoundsRejectionSuffix`. | `bounded.go`, `bounds.go`, `definition.go`, `openapiv3.go` |
| `internal/validation/decltype/` | Go struct reflection and embedded Workload CRD bounds into CEL `DeclType` trees. | `reflect.go`, `extract.go` |
| `internal/validation/schemautil/` | Structural schema extraction, aggregated bound warnings, `SchemaToDeclType`, and `NormalizeForCEL`. | `extract.go`, `decltype_builder.go`, `cel_env.go` |
| `internal/validation/cost/` | Static cost engine, custom call costs, `EnvOptions()`, `MissingBounds`, UPDATE ratchet, and `WebhookCostChecker`. | `types.go`, `decltype_estimator.go`, `spec_estimator.go`, `diagnostics.go`, `webhook_checker.go` |
| `internal/validation/{component,endpoint,project,resource,workflow}/` | Per-kind CEL environments and domain estimators walking each CRD spec into `SpecEstimator`. | `estimator.go`, `foreach_types.go`, `cel_env.go` |
| `internal/webhook/*/` | Admission hooks for 10 template CRDs and 3 release CRDs (`componentrelease`, `resourcerelease`, `endpointrelease`). | `webhook.go` |
| `internal/template/` | Runtime `cel.CostLimit`, `CostBudget`, `WithForEachBudget`, and `BaseCELExtensions`. | `engine.go`, `engine_cache.go`, `budget.go`, `foreach.go`, `custom_functions.go` |
| `internal/openchoreo-api/` | `koanf` configuration and 8 schema-serving API services wired with `cfg.SchemaDefaults`. | `config/config.go`, `services/handlerservices/services.go`, `services/*/service.go` |
| `install/helm/openchoreo-control-plane/` | Chart values with `null` defaults, JSON schema, Deployment flag args, and drift test. | `values.yaml`, `values.schema.json`, `templates/_helpers.tpl`, `templates/*/deployment.yaml` |

## Hard ceilings

The built-in ceilings live in `internal/limits/limits.go` and `internal/validation/cost/webhook_checker.go`.

| Limit                     | Constant                                                            | Default value and behavior                                                                                                       |
| ------------------------- | ------------------------------------------------------------------- | -------------------------------------------------------------------------------------------------------------------------------- |
| Single CEL expression     | `DefaultCELExpressionLimit`                                         | `2,000,000`                                                                                                                      |
| Cumulative render budget  | `ReconcileBudget`                                                   | `2,000,000` (`factor * exprLimit`, default `DefaultCELBudgetFactor = 1`, saturates at `math.MaxUint64`)                          |
| Render-wide `forEach` cap | `DefaultCELForEachLimit`                                            | `10,000` with no separate per-loop cap                                                                                           |
| JSON Patch operations cap | `DefaultCELPatchLimit`                                              | `10,000`, enforced statically on traits and at runtime                                                                           |
| `lists.range` cap         | `DefaultCELListsRangeLimit`                                         | `10,000`                                                                                                                         |
| Webhook timeout           | `DefaultCostTimeout`                                                | `1s`                                                                                                                             |
| Webhook concurrency caps  | `DefaultMaxConcurrentPerWebhook`, `DefaultMaxConcurrentEstimations` | `2` per webhook kind inside `4` pod-wide via `cost.WithSemaphore`. Acquire timeout is `200ms` and returns `429 TooManyRequests`. |

## Configuration and precedence

Precedence is CLI flag (when the Helm value is non-null), then environment variable, then the Go built-in default in `internal/limits/`. When a Helm value is `null`, the chart omits the CLI flag so `internal/limits/` stays the single source of truth and `kubectl set env` works without editing Helm values.

`controller-manager` parses flags with stdlib `flag` (`celCostFlags` in `cmd/main.go`). `openchoreo-api` parses flags with `pflag` and `koanf`. The drift test `test/helm/schema_defaults_drift_test.go` verifies that default renders emit only the upstream `--cel-cost-limit=2000000` flag (zero other `--cel-*` and zero `--schema-defaults-*` flags), and that explicit overrides render identically into both Deployments.

| Setting | Helm value (default) | CLI flag | Env var (`controller-manager` or `openchoreo-api`) | Built-in default |
|---|---|---|---|---|
| Expression limit | `controllerManager.manager.celCostLimit` (`2000000`) | `--cel-cost-limit` | `CEL_COST_LIMIT` | `2_000_000` |
| Budget factor | `controllerManager.manager.celBudgetFactor` (`null`) | `--cel-budget-factor` | `CEL_BUDGET_FACTOR` | `1` |
| `forEach` limit | `controllerManager.manager.celForEachLimit` (`null`) | `--cel-foreach-limit` | `CEL_FOREACH_LIMIT` | `10_000` |
| Patch ops limit | `controllerManager.manager.celPatchLimit` (`null`) | `--cel-patch-limit` | `CEL_PATCH_LIMIT` | `10_000` |
| `lists.range` limit | `controllerManager.manager.celListsRangeLimit` (`null`) | `--cel-lists-range-limit` | `CEL_LISTS_RANGE_LIMIT` | `10_000` |
| Admission mode | `controllerManager.manager.celCostMode` (`null`) | `--cel-cost-mode` | `CEL_COST_MODE` | `"warn"` |
| Render timeout | `controllerManager.manager.renderTimeout` (`"0"`) | `--render-timeout` | `RENDER_TIMEOUT` | `0` (disabled) |
| Schema defaults (L2) | `schemaDefaults.enabled` (`null`) | `--schema-defaults-enabled` | `SCHEMA_DEFAULTS_ENABLED`, `OC_API__SCHEMA_DEFAULTS__ENABLED` | `false` |
| Default `maxItems` (L2) | `schemaDefaults.maxItems` (`null`) | `--schema-defaults-max-items` | `SCHEMA_DEFAULTS_MAX_ITEMS`, `OC_API__SCHEMA_DEFAULTS__MAX_ITEMS` | `500` |
| Default `maxProperties` (L2) | `schemaDefaults.maxProperties` (`null`) | `--schema-defaults-max-properties` | `SCHEMA_DEFAULTS_MAX_PROPERTIES`, `OC_API__SCHEMA_DEFAULTS__MAX_PROPERTIES` | `500` |
| Default `maxLength` (L2) | `schemaDefaults.maxLength` (`null`) | `--schema-defaults-max-length` | `SCHEMA_DEFAULTS_MAX_LENGTH`, `OC_API__SCHEMA_DEFAULTS__MAX_LENGTH` | `32_768` |

## Size bound resolution

`declTypeCostEstimator` resolves collection and string bounds from four sources.

1. **Author OpenAPI v3 schemas (`parameters` and `environmentConfigs`).** `PropagateStructuralBounds` copies `maxItems`, `maxProperties`, and `maxLength` onto `DeclType.MaxElements` and resets omitted bounds to `0` (except enums and fixed string formats). Explicit bounds are clamped against `maxDeclaredObjectSizeBytes` (`3 MiB`).
2. **Missing-bound fallback (`1.5 MiB`).** Unbounded schema fields (`MaxElements == 0`) fall back to `physicalMax(node, 1.5 MiB)` (`1,572,862` chars, `314,572` map entries, or `524,287` strings) and record a `MissingBound` in Pass 1. This applies inside list and map `forEach` bodies as well, stripping `MapEntry.value` and mapping literal map keys to `.additionalProperties`. Untyped schema strings (`DynType` accessed as `string`) also return `DefaultMaxLength` (`1,572,862`) and record a `maxLength` `MissingBound` via `limitNameForDeclType`'s `elemType` fallback.
3. **Platform and CRD bounds (`internal/validation/decltype/reflect.go` and `internal/limits/limits.go`).**
   - Embedded `config/crd/bases/openchoreo.dev_workloads.yaml` is parsed at `init()` by `mustExtractWorkloadCRDBounds()` (`image`: `1024`, `command`: `128`, `args`: `512`, `env`: `1024`, `files`: `256`, `endpoints`: `128`, `visibility`: `4`, `dependencies.*`: `50`). Missing paths or markers panic at startup.
   - Platform strings default to `253` (`MaxKubernetesNameLength`), and DNS label fields use `63` (`MaxDNSLabelLength`).
   - Reflected Go slices and maps without a field cap, plus post-render `resource.*` collections (other than `resource.metadata.annotations`), use `DefaultDeclTypeMaxItems` and `DefaultDeclTypeMaxProperties` (`2,500`). `resource.metadata.annotations` uses Kubernetes's `256 KiB` ceiling (`52,428` entries and `262,144` B values). `externalRefs` and `applied` dynamic subtrees use `100`.
   - `metadata.annotations` and `DataPlaneData.annotations` use Kubernetes's `256 KiB` total annotation ceiling: `MaxAnnotationEntries = 52,428` and `MaxAnnotationValueLength = 262,144`. `oc_merge` fails closed to `math.MaxUint64` on unknown-size maps.
   - Non-workflow `metadata.labels` is bounded to `MaxMetadataLabels = 16`. `WorkflowMetadataContext.Labels` keeps `MaxElements = 0` (unbounded).
4. **Unpathed and unknown nodes.** `EstimateSize` recovers dropped or truncated paths with `extractExprPath` (handling `dyn()`, `_?._`, `_[_]`, and `_[?_]`, while rejecting `has()`). Unpathed nodes use `cel-go`'s `ComputedSize()` when present, fall back to `253` for unpathed strings, and return `nil` (failing closed to `math.MaxUint64`) for unpathed collections without `ComputedSize()`. `oc_hash`, `oc_generate_name`, `oc_dns_label`, and `list.join` (via `joinCostOption` in `EnvOptions()`) resolve AST string and list-element bounds (ternaries, `+`, `orValue`, `.filter()`, `.map()`, `.split()`) and fail closed to `DefaultMaxLength` (`1.5 MiB`) or `math.MaxUint64` when unknown.

## Layer 2 scope (`schemaDefaults.enabled = true`)

- **Applied (`spec.parameters` only).** 8 template webhooks (`ComponentType`, `Trait`, `ResourceType`, `EndpointType`, and their cluster variants), 3 release webhooks (`ComponentRelease`, `ResourceRelease`, and `EndpointRelease`), and 8 matching `openchoreo-api` services.
- **Excluded (always disabled).** `Workflow` and `ClusterWorkflow` (webhooks and API), `ProjectType` and `ClusterProjectType` (API), `environmentConfigs` (all webhooks and `Component` API), all 5 rendering pipelines, and scaffolding.
- **Wiring note.** `cmd/main.go` passes `sdDefaults` explicitly to the 8 schema-defaulted template webhooks and the 3 release webhooks. `Workflow` and `ClusterWorkflow` do not accept `limits.SchemaDefaults` at all. `handlerservices/schema_defaults_test.go` locks the API exclusion list.

## Prometheus metrics

`internal/validation/cost/webhook_checker.go` registers two metrics.

- `openchoreo_cel_cost_validation_total` with labels `kind`, `mode`, and `outcome` (`within_budget`, `over_budget`, `ratcheted`, `throttled`, `timeout`, or `error`).
- `openchoreo_cel_cost_validation_duration_seconds` with label `kind`.
