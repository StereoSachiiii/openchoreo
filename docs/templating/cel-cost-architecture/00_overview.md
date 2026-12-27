# CEL cost enforcement overview

PR #701 prevents runaway CEL template evaluation across OpenRiti template CRDs. It combines static admission-time cost estimation with identical runtime caps so a template cannot exhaust controller CPU or memory during reconciliation.

## Vault map

- [[01_reference]] lists every package, hard ceiling, Helm value, CLI flag, environment variable, and size bound rule.
- [[02_admission_and_runtime]] traces admission webhooks, static cost estimation, the UPDATE ratchet, the watchdog, and runtime guards.
- [[03_bounded_schema]] explains `schema.BoundedSchema`, `InjectDefaultBounds`, and copy semantics.
- [[04_ux_and_rollout]] describes user-facing behavior for each failure scenario and the rollout procedure.
- [[05_decisions_and_tradeoffs]] records the core architectural decisions, known tradeoffs, and the branch drift check.
- [[06_visual_diagrams]] provides Mermaid diagrams for request flows, package dependencies, config wiring, size bound resolution, and Layer 1 versus Layer 2.

## Two-branch strategy

The implementation is split across two stacked branches so reviewers can evaluate the core cost engine separately from opt-in schema defaults.

- **Layer 1 (`feat/701-cel-cost-clean`).** Adds `internal/limits/limits.go`, the static CEL cost engine in `internal/validation/cost/`, domain estimators, embedded Workload CRD bounds, render-wide `forEach` and patch caps of `10,000`, the UPDATE ratchet, 10 template admission webhooks, runtime `CostBudget` and `forEach` guards, Helm wiring, and the rollout guide.
- **Layer 2 (`feat/701-cel-cost-layer2`).** Adds opt-in platform `schemaDefaults` (disabled by default), `schema.BoundedSchema`, aggregated admission warnings, explicit `SchemaDefaults` wiring through webhooks and 8 `openriti-api` services, and `null` Helm defaults for `schemaDefaults.*`. After syncing Layer 1 into Layer 2, use the branch hygiene check in [[05_decisions_and_tradeoffs]] to verify Layer 1 core paths stay clean.

## End-to-end architecture

```mermaid
flowchart LR
    Helm["Helm values.yaml<br/>(null defaults to Go built-ins or env)"] -->|CLI flags| Bin["cmd/main.go and<br/>cmd/openriti-api/main.go"]
    Bin -->|CELExecutionLimits and SchemaDefaults| WH["10 Template Webhooks and<br/>3 Release Webhooks"]
    Bin -->|SchemaDefaults| API["openriti-api<br/>8 Schema Services"]
    CR["Template CR<br/>(CREATE or UPDATE)"] --> WH
    WH --> Extract["schemautil.ExtractAndValidateSchemas<br/>and ExtractSchemasStrict"]
    Extract --> Eff["schema.BoundedSchema<br/>ResolveRefs and InjectDefaultBounds"]
    Eff --> Decl["schemautil.SchemaToDeclType<br/>and decltype.ExtractFields"]
    Decl --> Dom["Domain Estimators<br/>component, endpoint, resource, workflow"]
    Dom --> Cost["internal/validation/cost/<br/>SpecEstimator and declTypeCostEstimator"]
    Cost --> Check["WebhookCostChecker<br/>1s Watchdog, Ratchet, and Mode"]
    Check -->|Admit, Warn, or Reject| K8s["Kubernetes API Server"]
    K8s -->|Reconcile| RT["Runtime Guards<br/>internal/template/ (CostBudget and forEach cap)"]
```
