# Lessons Learned

This page retains confirmed problems, root causes, current fixes, and regression
coverage. Implementation boundaries live in [architecture.md](architecture.md),
and verification commands live in [CI.md](CI.md).

## 1. Windows Verification Succeeded Yet Server Activation Failed

**Observed failure.** Moving a Windows executable directory immediately after
verifying and running the `.exe` triggered `Permission denied` when another
process held a share-delete-blocking handle.

**Fix and regression.** The standalone Zed installer reserves the final `.gen2-*`
generation path, verifies hashes and identity in place, and atomically creates
`.complete/` without moving an executed `.exe`. Maintained and tested in
[`lazysnail1024/zed-argo-workflows`](https://github.com/lazysnail1024/zed-argo-workflows)
(`src/distribution.rs` and `cargo xtask`).

## 2. Non-Workflows YAML Reported Workflow Timeout Diagnostics

**Observed failure.** When attached to general YAML/Helm buffers, the server
previously fetched workspace state before checking resource ownership, polluting
unrelated Kubernetes manifests with config errors or `WF_ANALYSIS_INCOMPLETE`.

**Fix and regression.** [internal/lsp/publication.go](../internal/lsp/publication.go)
checks top-level API group/kind ownership first across all eight CRD kinds
(including quoted/flow syntax, bounded alias/merge, and multi-doc streams) and
clears diagnostics when a document stops being an Argo Workflows resource.
Covered in [internal/lsp](../internal/lsp) and
[tests/e2e/cli_workspace_test.go](../tests/e2e/cli_workspace_test.go).

## 3. Large Directory Discovery Bound to Single-Request Deadlines

**Observed failure.** Tying full directory discovery to a single five-second
request context prevented large workspaces from converging during active edits.

**Fix and regression.** The persistent catalog uses the session context while
individual file tasks, foreground requests, and diagnostic publications each
enforce bounded deadlines; CLI collection uses bounded parallel pre-parsing
([internal/lsp/catalog.go](../internal/lsp/catalog.go),
[internal/analysis/preparse.go](../internal/analysis/preparse.go)).

## 4. Lifecycle Boundaries Cannot Rely on Duplicated State

**Observed failure.** Dropping root/epoch checks allowed obsolete scans to sweep
newer roots; missing close observations dropped newly saved files; rejecting an
input without advancing file stamps let older workers commit stale data.

**Fix and regression.** `Documents` is the single text authority, `WorkQueue`
coalesces work, `Membership` tracks scan observations, and input acceptance +
invalidation run under one catalog lock. Verified by
[internal/lsp/catalog_test.go](../internal/lsp/catalog_test.go).

## 5. Successful Foreground Queries Do Not Prove External Diagnostics Published

**Observed failure.** Advancing external diagnostic completion markers during
foreground queries masked missed-watcher creations/deletions, and excluded
buffers could resolve Quick Fixes against the wrong disk scope.

**Fix and regression.** Only accepted diagnostic publications confirm external
diagnostics ([internal/lsp/catalog_inputs.go](../internal/lsp/catalog_inputs.go)),
`query_cache.go` includes candidate generation in cache identity, and
`opened:<URI>` buffers reacquire isolated scope inputs
([internal/lsp/document_workspace.go](../internal/lsp/document_workspace.go)).

## 6. Text Similarity Does Not Prove Binding or Editable Locations

**Observed failure.** Treating plain metadata literals as workflow references
corrupted unrelated annotations during Rename or caused false collisions;
alias/merge and dynamic values can have semantic dependencies without unique
editable spans.

**Fix and regression.** Domain analysis tracks field roles and `exact`/`derived`/`shared`
origins ([internal/analysis/semantic_origin.go](../internal/analysis/semantic_origin.go)),
retaining missing targets as dependencies while requiring exact independent
origins for Rename ([internal/analysis/index_test.go](../internal/analysis/index_test.go),
[tests/e2e/lsp_lifecycle_editing_test.go](../tests/e2e/lsp_lifecycle_editing_test.go)).

## 7. Logical Cache Budgets Do Not Equal Process Memory

**Observed failure.** Caching closed-file text in an LRU kept full strings alive
without saving reads, dependency closures could ignore already-open buffers, and
concurrent cold schema compilation spiked heap usage.

**Fix and regression.** Closed-file LRU text caching was removed, summaries copy
short substrings, requests reserve all open buffers before charging closed
dependencies, cold schema compilation uses a single cancelable permit, and the
LSP sets a 288 MiB soft memory limit when running standalone
([internal/assets/schema_test.go](../internal/assets/schema_test.go),
[internal/lsp/memory_test.go](../internal/lsp/memory_test.go)).

## 8. Third-Party Error Formatting and Schema Compilation Queues as Hotspots

**Observed failure.** Expr error-pointer indentation performed quadratic string
concatenation and `jsonschema/v6` scanned its pending queue linearly during cold
compilation, threatening the five-second CLI deadline on large workloads.

**Fix and regression.** Both patches are tracked by hash in
[contracts/expr-patch.json](../contracts/expr-patch.json) and
[contracts/jsonschema-patch.json](../contracts/jsonschema-patch.json), applied
exclusively via `tools/devtool vendor-native`, and verified by
[internal/assets/schema_test.go](../internal/assets/schema_test.go) and
[docs/VENDORED_PATCHES.md](VENDORED_PATCHES.md).

## 9. Output Backpressure After Completed Analysis Must Not Flip Exit Codes

**Observed failure.** When a completed CLI analysis wrote a large report to a
slow stdout pipe past the five-second deadline, re-checking `ctx.Err()` turned
`analysisComplete: true` into exit code `3`.

**Fix and regression.** [internal/cli/cli.go](../internal/cli/cli.go) freezes
the terminal outcome when analysis finishes so output backpressure never rewrites
a completed result, while genuine analysis timeouts still report incomplete and
exit `3`. Verified in [tests/e2e/cli_workspace_test.go](../tests/e2e/cli_workspace_test.go).

## 10. Separate Multi-Version Matrix Runtime from Per-Version Analysis Deadlines

**Observed failure.** Running 146 full subprocess checks sequentially on slow
Intel macOS runners hit outer suite timeouts even when each five-second analysis
succeeded.

**Fix and regression.** The Go hybrid E2E suite shares compiled schemas in-process
with bounded worker concurrency (`TestMultiVersionCatalogAndAuto` in
[tests/e2e/catalog_compatibility_test.go](../tests/e2e/catalog_compatibility_test.go))
while preserving the full 146-release / 1,052 version-kind matrix on Linux and
keeping the five-second product analysis deadline intact.

## 11. Guards Against False Passes in Acceptance Suites

**Observed failure.** Relying solely on process exit codes or empty case lists
can mask skipped or truncated checks.

**Fix and regression.** Every Go E2E run emits a structured JSON report recording
product, platform, binary SHA-256, test counts, and pass status; `tools/devtool verify-reports`
rejects missing platforms, zero tests, failed counts, or mismatched staged binary
hashes in CI.

## 12. Cross-Platform Path, URI, and Line-Ending Identity

**Observed failure.** Windows drive letters leaked into URI authority fields,
CRLF/LF differences broke fixture hashes, and case-colliding filenames dirtied
macOS/Windows checkouts.

**Fix and regression.** Local URI conversion is centralized in
[internal/fileuri/fileuri.go](../internal/fileuri/fileuri.go), fixtures enforce
explicit line endings via [.gitattributes](../.gitattributes), and all five
platforms execute native build, packaging, and E2E verification in
[native.yml](../.github/workflows/native.yml).

## 13. Strict YAML Projection Must Preserve Keys Being Typed

**Observed failure.** Rejecting incomplete keys like `paral` broke completion,
while replacing them directly with a synthetic marker hid duplicate keys, explicit
tags, and shared anchors; repeated decoding of large trailing comments also
threatened the 128 MiB five-second boundary.

**Fix and regression.** [internal/analysis/query_context.go](../internal/analysis/query_context.go)
appends `: null` to incomplete keys, validates original semantics through shared
`yamlvalue.Project` before creating marker snapshots, and relies on shared
safe ASCII comment omission without relaxing input byte budgets. Verified in
[tests/e2e/cli_workspace_test.go](../tests/e2e/cli_workspace_test.go) and
[tests/e2e/schema_queries_test.go](../tests/e2e/schema_queries_test.go).

## 14. Shared Schema Query Contracts Must Stay Separated from Real CRD Checks

**Observed failure.** After moving schema graph traversal into shared
`schemaquery`, unrelated sibling value errors or `not` constraints could hide
valid structural completions if branch selection conflated value validity with
shape matching.

**Fix and regression.** Real upstream CRD query behavior and synthetic
`schemaquery` boundary contracts are tested independently in
[tests/e2e/schema_queries_test.go](../tests/e2e/schema_queries_test.go).

## 15. Global Session Epochs and Single Foreground Queues Starve Current-File Queries

**Observed failure.** A single foreground queue placed light queries behind slow
heavy work, and global session-epoch invalidation cancelled valid reads whenever
an unrelated file changed.

**Fix and regression.** [internal/lsp/serve.go](../internal/lsp/serve.go) and
[internal/lsp/request.go](../internal/lsp/request.go) separate light and heavy
lanes, retain active slots until cancelled workers finish, validate per-request
buffer/dependency proofs, and skip session cache writeback on cross-epoch reads.

## 16. Self-Repairing Closed-File Reads Must Not Invalidate Themselves

**Observed failure.** Foreground closed-file reads that discovered missed-watcher
changes could reject themselves with `ContentModified`, and passive worker
requeues incremented input stamps unnecessarily under concurrent writes on macOS ARM.

**Fix and regression.** Read publication and observed hash/stamp updates run
under one catalog lock, passive requeues do not advance stamps, distinct new
bytes always supersede stale parse tickets, and per-URI read-to-publish windows
are cancelably serialized ([internal/lsp/catalog_inputs.go](../internal/lsp/catalog_inputs.go),
[internal/lsp/catalog_query_repair_test.go](../internal/lsp/catalog_query_repair_test.go),
[internal/lsp/catalog_query_race_test.go](../internal/lsp/catalog_query_race_test.go),
[internal/lsp/catalog_readiness_test.go](../internal/lsp/catalog_readiness_test.go)).

## 17. Local Quick Fixes and Cross-File Resource Renames Need Distinct Proof Scopes

**Observed failure.** Blocking independent local fixes on full-directory indexing
hurt cold-index usability, whereas falling back blindly from local Rename errors
to resource Rename masked exact Expr parser errors.

**Fix and regression.** [internal/analysis/local_edits.go](../internal/analysis/local_edits.go)
proves local fix isolation independently, while
[internal/analysis/externalrename.go](../internal/analysis/externalrename.go)
dispatches from CST cursor position and proves full closed-scope safety for
cross-file resource renames. Verified in
[tests/e2e/lsp_lifecycle_editing_test.go](../tests/e2e/lsp_lifecycle_editing_test.go).

## 18. Output Item Caps Do Not Bound Query Work

**Observed failure.** Sorting all URIs under the catalog lock and scanning
unboundedly on zero-hit workspace symbol queries stalled concurrent edits.

**Fix and regression.** [internal/lsp/catalog_symbols.go](../internal/lsp/catalog_symbols.go)
borrows pages of at most 64 immutable summaries outside the lock with a
1,100,000-visit cumulative budget and cancelable waits, and shared candidate
scans use `SymbolsWithPrefixContext` ([internal/lsp/catalog_symbols_test.go](../internal/lsp/catalog_symbols_test.go),
[internal/analysis/index_queries_test.go](../internal/analysis/index_queries_test.go)).

## 19. Fast Repeated Identical Queries Can Hide Cold New-Position Costs

**Observed failure.** Re-projecting shared CSTs, copying full sequence child
slices per element, and re-parsing already-indexed callers slowed fresh query
positions even when repeated identical queries hit the result cache.

**Fix and regression.** Projections share by bytes/release/span while preserving
independent logical alias/merge budgets, sequence children are materialized once,
and `FactStore` shares bounded immutable parse facts across catalog and requests
([internal/analysis/projection_cache_test.go](../internal/analysis/projection_cache_test.go),
[internal/analysis/facts_store_test.go](../internal/analysis/facts_store_test.go)).

## 20. Cold Exact-Version Schema Compilation Consumes Product Deadline

**Observed failure.** Cold compilation of expanded 4.0.0 schemas exhausted the
five-second analysis deadline on Intel macOS because identical sub-schemas were
compiled repeatedly.

**Fix and regression.** [internal/assets/compact.go](../internal/assets/compact.go)
structurally deduplicates identical schema subtrees in private cold-compilation
copies while preserving annotations, literal data (`const`/`enum`/`default`/`examples`),
and scope-sensitive keywords. Verified by
[internal/assets/schema_test.go](../internal/assets/schema_test.go) and
[tests/e2e/catalog_compatibility_test.go](../tests/e2e/catalog_compatibility_test.go).

## 21. Archive Self-Consistency Must Still Bind Source, Licenses, and Runtime Identity

**Observed failure.** Checking archive checksums alone does not prove binary
provenance, exact source commits, or unmodified legal notices.

**Fix and regression.** `tools/devtool package-native`, `release-stage`, and
`release-collect` verify exact clean `git archive` source trees, `-buildvcs=true`
metadata, `version --json` identity, original licenses, Windows static runtime
notices (`scripts/windows-runtime.json`), and runtime dependency inspection
(`ldd`/`otool -L`/`objdump -p`). Verified by
`TestNativeBuildPackageAndRelease` in
[tests/e2e/tools_process_packaging_test.go](../tests/e2e/tools_process_packaging_test.go).

## 22. Unobserved Disk Configuration Edits Can Outlive In-Memory Index Epochs

**Observed failure.** Modifying `.argo-workflows-ls.yaml` on disk without
sending a watched-file event allowed Rename or resolved Quick Fix to emit an
edit before the background 30s config refresh ran.

**Fix and regression.** [internal/lsp/serve.go](../internal/lsp/serve.go) and
[internal/lsp/edits.go](../internal/lsp/edits.go) reacquire effective root
configuration (keeping open config buffers authoritative) right before
delivering any `WorkspaceEdit`, refusing changed or invalid configs with
`STALE_INPUT`. Verified in
[tests/e2e/lsp_lifecycle_editing_test.go](../tests/e2e/lsp_lifecycle_editing_test.go).

## 23. Unrelated Trailing Syntax Errors Can Mask Intact Local Template Bindings

**Observed failure.** Appending an unclosed flow value such as `arguments: [`
after intact `templates` broke go-to-definition on `entrypoint: main`.

**Fix and regression.** [internal/analysis/definition_recovery.go](../internal/analysis/definition_recovery.go)
attempts bounded EOF flow closing (at most two `]`/`}`) solely for plain YAML
Definition requests when the entire `templates` block and call scope are intact
in the original text, without writing to `FactStore` or weakening diagnostics,
References, or edits. Verified in
[internal/analysis](../internal/analysis) and
[tests/e2e/lsp_lifecycle_editing_test.go](../tests/e2e/lsp_lifecycle_editing_test.go).
