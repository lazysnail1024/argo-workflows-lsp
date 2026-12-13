# TLA+ Formal Verification Suite (`spec/tla`)

This directory contains a 2-layer TLA+ formal specification suite plus live Go-to-TLA+ NDJSON trace validation for `argo-workflows-lsp`, verified exhaustively with SANY and TLC (`tla2tools.jar` v1.8.0 and `CommunityModules-deps.jar` 202612012002, both SHA-256 pinned, zero TLC warnings allowed).

## Architecture

### Layer 0: Upstream `k8s-crd-toolkit` Public Contracts (`contracts/toolkit-design-8.md`)
- `ToolkitTypesAndSource.tla` (`MC_ToolkitEdit`): immutable `source.Snapshot` coordinates and atomic reverse-order `edit.Apply` across arbitrary replacement counts, verifying failure immutability and untouched byte preservation.
- `ToolkitIndex.tla` (`MC_ToolkitIndex`): `index.Index` `Begin`/`Commit`/`Reuse`/`Remove` tickets, pending hiding, scope migrations, `Files`/`Symbols`/`References`/`Bytes` limits, and `IndexRemove` affected/semanticChanged parity with upstream `k8s-crd-toolkit`.
- `ToolkitWorkspace.tla` (`MC_ToolkitWorkspace`): single-serial `workspace.Documents` overlay and `BeginRead`/`PublishRead` ticket authority, `WorkQueue` ready/overflow lanes with refill/wake/retired tickets, and `mem.active`-guarded `Membership` scan pass reconciliation (matching `workspace/membership.go:37` so repeated `Finish` cannot flip `finishedComplete`).

### Layer 1: `argo-workflows-lsp` Concurrency, Cache & Semantic Models
- `LSPCatalog.tla`:
  - `MC_Phase1_Catalog`: 2 URIs + 2 Workers (`Workers` symmetry-reduced), multi-pass discovery (`root.mem.pass <= 2`), `NoTarget`-accurate `catalogReadiness` accounting, buffer-vs-disk authority, and retired-worker recreate.
  - `MC_Phase1_CatalogSym`: 2 URIs + 2 Workers (`S_2 x S_2` symmetry over `Workers` and `URIs`, `wq.nextExec <= 2`, `idx.nextTicket <= 4`, `MaxSerial = 3`, `queryEpoch <= 9`), exhaustively verifying cross-file 2-indexed-file `workspaceSymbols` paging, `addFile`/`removeQueryFile` `queryEpoch` fencing, and non-matching → matching transitions.
  - `MC_Phase1_CatalogLiveness`: constraint-free temporal progress (`Prop_WorkerProgress`, `Prop_DiscoveryScanCompletes`, `Prop_SymQueryTerminates`) covering single-pass discovery (`root.mem.pass < 1`), 1 worker with up to 2 pops (`wq.nextExec < 2`), `CoordWatcherDelete` + monotonic `DiskToggleDelete`, and `SymQuery` termination.
- `LSPScheduler.tla` (`MC_Phase1_Scheduler`): event loop (`MC_MaxEpoch = 3`), dual request lanes, `didOpen`/`didChange`/empty `didChange`/`didClose`/oversized `unavailable` refusal (both whole and incremental) and full-text recovery, `commitBuffer` retaining `sActions` while `refuseBuffer` clears them, `CatalogBecomeReady` + `BGEmitURI` `localSnap`-vs-live-`rootReady` `keep` re-queuing, concurrent disk chart file edits (`diskFileProof`), asymmetric `requestCurrent`, `proofsValid`, cancellation, and session-aware diagnostic monotonicity (`Inv_DiagnosticVersionMonotonic`).
- `AnalysisFactStore.tla` (`MC_Phase2_FactStore`): concurrent LRU `FactStore` with non-atomic `CaptureStart`/`StoreCommit` interleaving, exact `(URI, Revision, Text)` `Restore` identity matching, `MergeInvocation` with non-zero worker `graphNodes`, `complete = FALSE` capture rejection, `admitProjection` enforcement on both miss and cache-hit paths, and state-based completeness/identity/budget invariants.
- `ArgoSemantics.tla` (`MC_Phase3_ArgoSemantics`): exhaustive DAG bitset-vs-DFS reachability equivalence across all `2^15` directed graphs and ambiguity masks. (Static version-rule boundaries, `auto` union soundness, and `semantics.go`-vs-`rename.go` DAG/spec-level expression parity are verified directly in Go property/differential tests in `internal/analysis/semantics_property_test.go`.)
- `HelmAndRenderCache.tla` (`MC_Phase5_HelmAndRenderCache`): explicit `dirFiles` directory-map model and non-atomic `AdversaryFS` TOCTOU + crash-recovery verification for `rendercache` (`created` -> `Seal` -> `inspect` -> `Remove` splitting `RC_MarkDeleting` from non-atomic `RC_RemoveVerifyTemp`/`RC_RemoveUnlinkTemp`, recoverable seal-temp/mid-remove crashes vs fail-closed manifest-less empty `chart-<nonce>` dir; atomic `.stage-<nonce>` `Create()` publish is documented in the crash-recovery boundary and tested directly in `internal/rendercache/cache_test.go`), `workspace.RenderRequest.Inputs`, opened-`os.Root` + `O_NONBLOCK|O_NOFOLLOW` `readVerified`, and CLI `outputBudget` — all verified via state-based invariants with zero tautological witness flags. (`helmsource.Project` safety invariants are verified directly via differential and fuzz tests in `internal/helmsource/projection_property_test.go`.)

### Live Go-to-TLA+ NDJSON Trace Validation
- `Trace_LSPScheduler.tla` (`Trace_LSPScheduler.cfg`): reads live NDJSON execution traces exported from real `ServeWithOptions` sessions (`IOEnv.TRACE_PATH`) using non-circular pre-accept `overBudget` computation (including incremental over-budget edits) and replays every step against `LSPScheduler` via `INSTANCE`, checking post-state epoch/buffer/unavailable/abort/wire-response parity and all safety invariants.
- `Trace_LSPCatalog.tla` (`Trace_LSPCatalog.cfg`): reads live NDJSON execution traces emitted directly by internal `catalog.go` hooks — including a live concurrent `catalog.worker()` + `catalog.discover()` goroutine-loop trace — and replays every step against `LSPCatalog` via `INSTANCE`.
- Both suites run under `-race` in `devtool verify-tla` and CI (`tla-verify` with `CGO_ENABLED=1`) and include negative-control counterexample tests in `internal/lsp/tla_conformance_test.go` that intentionally corrupt exported traces (stale `helmDefinition` after sibling edit / unavailable recovery / disk modification, stale `rename` after empty `didChange`, `codeAction/resolve` on unavailable buffer, ignored over-budget incremental change, `workspaceSymbols` accepting concurrent `addFile` or mid-page mutation, and `NoTarget` readiness drift) and assert TLC fails closed (`Inv_TraceConforms`).

## Mapping vs. Semantic Conformance

`spec/tla/mapping.json` performs **symbol-existence checking only**: `devtool verify-tla` parses each mapped `.go` file with `go/ast` to ensure mapped Go files, types, struct fields, methods, functions, and TLA+ identifiers exist and have not silently drifted. Actual behavioral and semantic conformance between the Go implementation and the TLA+ specifications is enforced by the live Go-to-TLA+ NDJSON trace validation (`Trace_LSPScheduler.tla`, `Trace_LSPCatalog.tla`, and `internal/lsp/tla_conformance_test.go`), which runs as part of `devtool verify-tla` and the CI `tla-verify` gate.

## Running Locally

```bash
GOWORK=off GOTOOLCHAIN=local CGO_ENABLED=1 go run -mod=readonly ./tools/devtool install-tla --output artifacts/tools
GOWORK=off GOTOOLCHAIN=local CGO_ENABLED=1 go run -mod=readonly ./tools/devtool verify-tla
```

To check a single model or only the NDJSON trace conformance suite:

```bash
GOWORK=off GOTOOLCHAIN=local CGO_ENABLED=1 go run -mod=readonly ./tools/devtool verify-tla --only MC_Phase1_Scheduler
GOWORK=off GOTOOLCHAIN=local CGO_ENABLED=1 go run -mod=readonly ./tools/devtool verify-tla --only trace
```
