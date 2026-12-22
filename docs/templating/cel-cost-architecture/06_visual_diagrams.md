# CEL cost enforcement diagrams

This page provides visual diagrams of the CEL cost enforcement system at a glance. Every diagram reflects the current implementation (2-tier semaphore, 4-pass UPDATE ratchet, `256 KiB` annotation bounds, and terminating metadata-only bypass). For full tables and symbol details, see [[01_reference]].

## 1. Solution overview

```mermaid
flowchart LR
    Sub["Template CR submitted"] --> WH["Admission webhook"]
    WH --> Est["Estimate worst-case CEL cost statically"]
    Est --> Check{"Over budget?"}
    Check -->|No| Admit["Admit"]
    Check -->|Yes| Mode{"Mode?"}
    Mode -->|warn| Warn["Admit with Warning headers"]
    Mode -->|enforce| Deny["Reject with field path and fix"]
```

## 2. Package dependency graph

Arrows point from importer to imported package. Dashed edges indicate Layer 2 (`schemaDefaults`) wiring.

```mermaid
flowchart TD
    WH["internal/webhook/* (10 template + 3 release webhooks)"]
    DOM["internal/validation/component, endpoint, project, resource, workflow"]
    COST["internal/validation/cost (SpecEstimator, WebhookCostChecker, Regressions)"]
    SU["internal/validation/schemautil (OpenAPI to CEL DeclType)"]
    DT["internal/validation/decltype (Go reflection and Workload CRD bounds)"]
    SCH["internal/schema (BoundedSchema and InjectDefaultBounds)"]
    LIM["internal/limits (CELExecutionLimits and SchemaDefaults)"]

    WH --> DOM
    WH --> COST
    WH --> SU
    WH -.-> SCH
    DOM --> COST
    DOM --> SU
    DOM --> DT
    COST --> LIM
    SU --> DT
    SU -.-> SCH
    DT --> LIM
    SCH -.-> LIM
```

## 3. CREATE request flow

Existing OpenAPI and CEL syntax validation runs first. Cost estimation runs only if structural validation passes.

```mermaid
flowchart TD
    Apply["kubectl apply"] --> API["kube-apiserver"]
    API --> Val["Validator.ValidateCreate"]
    Val --> Struct{"Schema and CEL syntax valid?"}
    Struct -->|No| Err422["Return 422 Invalid"]
    Struct -->|Yes| Off{"mode == off?"}
    Off -->|Yes| AdmitOff["Admit"]
    Off -->|No| Checker["WebhookCostChecker.CheckCreate (1s timeout, 2 per kind inside 4 per pod sem, 200ms acquire)"]
    Checker --> Dom["Per-kind estimator builds CEL env and SpecEstimator"]
    Dom --> Verdict{"Verdict?"}
    Verdict -->|WITHIN BUDGET| AdmitOK["Admit"]
    Verdict -->|OVER BUDGET| Mode{"Mode?"}
    Mode -->|warn| AdmitWarn["Admit with split Warning headers"]
    Mode -->|enforce| Deny["Deny with diagnostics"]
```

## 4. UPDATE request and ratchet flow

Updates are blocked only when they introduce a new violation or worsen an existing one. `CheckUpdate` holds one semaphore slot pair and one shared `1s` deadline across both `estimateNew` and lazy `estimateOld`.

```mermaid
flowchart TD
    Upd["Validator.ValidateUpdate"] --> Term{"Terminating and spec unchanged?"}
    Term -->|Yes| AdmitTerm["Admit immediately (finalizer safe)"]
    Term -->|No| Struct{"Schema and CEL syntax valid?"}
    Struct -->|No| Err422["Return 422 Invalid"]
    Struct -->|Yes| Unchanged{"Spec unchanged?"}
    Unchanged -->|Yes| AdmitNoop["Admit and skip cost check"]
    Unchanged -->|No| Off{"mode == off?"}
    Off -->|Yes| AdmitOff["Admit"]
    Off -->|No| EstNew["Estimate new object"]
    EstNew --> NewOK{"WITHIN BUDGET?"}
    NewOK -->|Yes| AdmitOK["Admit (old object never parsed)"]
    NewOK -->|No| EstOld["Lazily extract and estimate old object (same 1s timer and slot)"]
    EstOld --> Reg{"4-pass Regressions found?"}
    Reg -->|No| Ratchet["Admit with ratchet warning (even in enforce mode)"]
    Reg -->|Yes| Mode{"Mode?"}
    Mode -->|warn| WarnReg["Admit with warning (regressed violations only)"]
    Mode -->|enforce| DenyReg["Deny (regressed violations only)"]
```

## 5. Configuration wiring path

`celCostLimit` defaults to `2000000` in `values.yaml`. All other `cel*` and `schemaDefaults.*` keys default to `null` so environment variables and built-in Go defaults work out of the box.

```mermaid
flowchart LR
    H1["Helm values.yaml (celCostLimit, celCostMode, ...)"] --> Tpl["_helpers.tpl container args"]
    H2["Helm values.yaml (schemaDefaults.*)"] -.-> Tpl
    Tpl --> CM["controller-manager (stdlib flag and env)"]
    Tpl -.-> API["openchoreo-api (pflag and koanf)"]
    CM --> L1["limits.CELExecutionLimits"]
    CM -.-> L2["limits.SchemaDefaults"]
    API -.-> L2
    L1 --> TWH["10 template webhooks"]
    L1 --> CTRL["5 rendering controllers"]
    L2 -.-> TWH8["8 template webhooks (parameters only)"]
    L2 -.-> RWH["3 release webhooks"]
    L2 -.-> APISVC["8 openchoreo-api schema services"]
```

## 6. Size bound resolution decision tree

`declTypeCostEstimator` resolves the maximum size of every list, map, and string in a CEL expression.

```mermaid
flowchart TD
    Field["Field in CEL expression"] --> Kind{"Schema field or platform field?"}

    Kind -->|Schema: parameters or environmentConfigs| HasBound{"Author set maxItems, maxProperties, or maxLength?"}
    HasBound -->|Yes| Clamp["Use author bound clamped to 3 MiB"]
    HasBound -->|No| L2{"Layer 2 enabled and parameters?"}
    L2 -->|Yes| Inject["Inject 500 items, 500 properties, or 32,768 characters"]
    L2 -->|No| Fallback["Use 1.5 MiB physical fallback and record MissingBound"]

    Kind -->|Platform field| Known{"Bound known in Workload CRD or limits.go?"}
    Known -->|Yes| UsePlat["Use CRD or limits.go bound (annotations: 52,428 entries and 256 KiB, non-workflow labels: 16)"]
    Known -->|No| Unb{"Workflow metadata.labels or unpathed collection?"}
    Unb -->|Yes| FailClosed["Fail closed to math.MaxUint64 (unbounded)"]
    Unb -->|No| Generic["Fallback: 253 for strings, 2,500 for context slices, maps, and resource.*, 100 for externalRefs and applied"]
```

## 7. Layer 1 versus Layer 2

```mermaid
flowchart LR
    subgraph L1["Layer 1 (feat/701-cel-cost-clean)"]
        L1A["Static cost engine, modes, and 4-pass UPDATE ratchet"]
        L1B["Missing bound falls back to 1.5 MiB with YAML fix"]
        L1C["Touches 10 template webhooks and 5 controllers"]
    end

    subgraph L2["Layer 2 adds (feat/701-cel-cost-layer2, off by default)"]
        L2A["Injects 500 / 500 / 32,768 on omitted parameters bounds"]
        L2B["8 template webhooks emit 1 aggregated bound warning"]
        L2C["3 release webhooks return 422 on oversized payloads (even in warn mode)"]
        L2D["8 openchoreo-api services expose injected bounds to UI and CLI"]
    end

    L1 --> L2
```
