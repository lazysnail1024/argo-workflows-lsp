# TLA+ Formal Verification Suite (`spec/tla`)

This directory contains a 2-layer, 11-module TLA+ formal specification suite plus concrete trace validation for `argo-workflows-lsp`, verified exhaustively with SANY and TLC (`tla2tools.jar` v1.7.4, SHA-256 pinned).

## Architecture

### Layer 0: Upstream `k8s-crd-toolkit` Public Contracts (`contracts/toolkit-design-8.md`)
- `ToolkitTypesAndSource.tla` (`MC_ToolkitEdit`): immutable `source.Snapshot` coordinates and atomic reverse-order `edit.Apply` preconditions.
- `ToolkitYamlAndSchema.tla`: `yamlview`, `yamlvalue` provenance (`exact`/`derived`/`ambiguous`, `Shared`), and `schemaquery` completeness/budget semantics.
- `ToolkitIndex.tla` (`MC_ToolkitIndex`): `index.Index` `Begin`/`Commit`/`Reuse`/`Remove` tickets, pending hiding, scope migrations, capacity admission, and monotonic scope generations.
- `ToolkitWorkspace.tla` (`MC_ToolkitWorkspace`): `workspace.Documents` overlay/read-ticket authority, `WorkQueue` retired-ticket pending semantics, and `Membership` scan pass reconciliation.

### Layer 1: `argo-workflows-lsp` Semantic & Concurrency Models
- `LSPCatalog.tla` (`MC_Phase1_Catalog`, `MC_Phase1_CatalogSym`): multi-worker discovery, `catalogReadiness` accounting, buffer-vs-disk authority, and symbol query proof validation.
- `LSPScheduler.tla` (`MC_Phase1_Scheduler`): event loop, dual request lanes, asymmetric `requestCurrent`, cloned-buffer proof fencing (`catalogProof.buffers` + `proofsValid`), cancellation, and streaming diagnostics.
- `LSPEditAndActions.tla` (`MC_Phase2_EditActions`): buffer lifecycle, >5 MiB refusal (`unavailable`), `pendingAction` version/revision fencing, `codeAction/resolve`, and `versionedEdits`.
- `AnalysisFactStore.tla` (`MC_Phase2_FactStore`): bounded LRU `FactStore` (`8 MiB` text / `512k` nodes), per-invocation caches, `MergeInvocation`, and `100k` logical-node expansion admission.
- `ArgoSemantics.tla` (`MC_Phase3_ArgoSemantics`): DAG bitset-vs-DFS reachability equivalence, 9 modeled version-gated semantic rules, `auto` union soundness, and `hooks` self-visibility parity with `rename.go`.
- `SafeRefactoringAndQueries.tla` (`MC_Phase4_SafeRefactoring`): `RenameLocal` (`renameControlPath`, `templateDefaults`, expression conversion), `RenameResource` (closed policy, `resourceBindings` capture check, unknown-namespace guards), `SafeLocalPlan`/`SafeScopePlan`/`noNewErrors`, `ExplainCompatibility`, and fault-tolerant CST `RecoverDefinition`.
- `HelmAndRenderCache.tla` (`MC_Phase5_HelmAndRenderCache`): `AdversaryFS` TOCTOU verification for `rendercache` (`writeFile`, `Seal`, `inspect`, `Remove`), `workspace.RenderRequest.Inputs`, `cli.openCustomRenderOutput`, `helmsource.Project`, and `cli.toolRun` output budget.
- `Trace_LSPScheduler.tla` (`MC_Trace_LSPScheduler`): concrete Go-to-TLA+ trace validation matching `internal/lsp/tla_conformance_test.go`.

## Mapping & Drift Protection

`spec/tla/mapping.json` maps every TLA+ module and action to exact Go source files, types, struct fields, methods, and functions. `devtool verify-tla` parses every mapped `.go` file with `go/ast` and fails closed if any symbol or TLA+ identifier drifts.

## Running Locally

```bash
GOWORK=off GOTOOLCHAIN=local CGO_ENABLED=1 go run -mod=readonly ./tools/devtool install-tla --output artifacts/tools
GOWORK=off GOTOOLCHAIN=local CGO_ENABLED=1 go run -mod=readonly ./tools/devtool verify-tla
```

To check a single model:

```bash
GOWORK=off GOTOOLCHAIN=local CGO_ENABLED=1 go run -mod=readonly ./tools/devtool verify-tla --only MC_Phase1_Scheduler
```
