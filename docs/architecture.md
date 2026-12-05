# Architecture

This repository contains the native Go language server ([VERSION](../VERSION)).
The standalone Zed extension (`extension.toml`, `native-server-version`, and
adapter CI) lives in
[`lazysnail1024/zed-argo-workflows`](https://github.com/lazysnail1024/zed-argo-workflows).
Current release versions and pins are tracked in
[the independent versions table](distribution.md#independent-versions). Changes
on `main` do not replace an already published binary with the same version;
check `argo-workflows-ls version --json` (`sourceCommit`, `toolkitVersion`,
`catalogHash`) to determine runtime identity.

## Goals and Product Boundaries

The server first determines whether a YAML document belongs to Argo Workflows,
then provides schema diagnostics, local workflow semantics, completion, hover,
and symbols for the current file; known cross-file references support
go-to-definition and find-references. Rename and safe Quick Fixes are enabled
only after proving complete inputs, unique bindings, and exact source locations.
Current-file responsiveness never waits for full directory discovery.

The eight supported CRD kinds, exact version boundaries, and `auto` whole-release
schema selection are documented in [multi-version-support.md](multi-version-support.md).
`Workflow`, `WorkflowTemplate`, `ClusterWorkflowTemplate`, and `CronWorkflow`
include workflow semantics; the other four kinds receive schema validation.
Analysis is purely local and static: the server never connects to a cluster or
executes controllers or dynamic expressions. General YAML syntax belongs to a
generic YAML language server. Plain YAML under chart `templates/` without Helm
actions is analyzed normally; actual Helm template sources follow a separate
conservative read-only navigation path and are never treated as rendered
resources. Helm is invoked only on explicit `render-check` or saved-chart Code
Action execution.

## Module Layout

### Native Entrypoints and Runtime Support

| Module | Ownership and entrypoints |
| --- | --- |
| [cmd/argo-workflows-ls/main.go](../cmd/argo-workflows-ls/main.go) | Thin `main` wrapper delegating to `internal/cli.Run` so the compiled binary preserves the canonical module path while enabling in-process testing. |
| [internal/cli](../internal/cli) | Dispatches `version`, `check`, `serve --stdio`, `explain-config`, `render-check`, and `lint-official`; freezes CLI terminal outcomes before writing output; enforces child process timeouts, bounded combined output, and Unix process-group / Windows Job Object reclamation ([cli.go](../internal/cli/cli.go), [tools.go](../internal/cli/tools.go), [process_unix.go](../internal/cli/process_unix.go), [process_windows.go](../internal/cli/process_windows.go)). |
| [internal/workspace](../internal/workspace) | Product config (`.argo-workflows-ls.yaml`), scope/target selection, candidate discovery and Helm boundaries, bounded stable disk reads, one-shot CLI collection, and request input budgets. |
| [internal/workspace/render.go](../internal/workspace/render.go) | Shared read-only `RenderRequest` for CLI and LSP; profile, root/scope, source file, and ordered values identity; discovery and resolve never launch external tools. |
| [internal/rendercache](../internal/rendercache) | Held handles, origin markers, and exact inventory for default generated render directories; explicit list/clean refusing modified files, foreign entries, or path substitution; custom output directories stay outside ownership tracking. |
| [internal/helmsource/source.go](../internal/helmsource/source.go) | Detects actual Helm actions and projects supported literals and simple scalars at original byte positions; refuses navigation on structural actions, dynamic keys, or ambiguous identity. |
| [internal/fileuri/fileuri.go](../internal/fileuri/fileuri.go) | Converts between local absolute paths and `file://` URIs, including Windows drive letters and percent-encoding boundaries. |
| [internal/buildinfo/info.go](../internal/buildinfo/info.go) | Exposes server version, source commit identity, and the actual linked toolkit version from Go build metadata. |
| [compat/catalog.go](../compat/catalog.go) | Read-only embedded catalog resolving supported releases, GVK/schema mappings, upstream provenance, and `catalogHash`. |
| [internal/assets/schema.go](../internal/assets/schema.go), [compact.go](../internal/assets/compact.go) | Loads embedded schemas, rejects external schema fetches, structurally deduplicates identical sub-schemas on cold exact-version compilation without altering raw bytes or metadata queries, caches immutable compiled schemas, and serializes cold compilation behind a single cancelable permit. |

`internal/workspace/config.go` manages `.argo-workflows-ls.yaml`, default
namespaces, reference policies, and effective scope targets. `stream.go` reads
configuration metadata via `Describe`, filters excluded directories, nested
roots, and symlinks via `Candidate`, and performs bounded single-file reads via
`ReadText`. `disk.go` serves one-shot CLI collection by selecting scope before
validating targets. `budget.go` accounts all open buffers and closed dependency
text against one request budget. Disk reads verify file type, identity, size,
and modification time before and after reading to reject observed concurrent
modifications.

### LSP and Persistent Indexing

| File | Ownership and responsibilities |
| --- | --- |
| [stdio.go](../internal/lsp/stdio.go) | JSON-RPC framing, capability negotiation, request routing, UTF-16 incremental edits, LSP document versions, and `unavailable` states over immutable snapshots borrowed from shared `Documents`. |
| [serve.go](../internal/lsp/serve.go), [request.go](../internal/lsp/request.go) | Single owner of mutable session state and transport writes; `ServeWithOptions` supports in-process sessions alongside stdio; two bounded lanes (light queries and heavy requests, each max 1 active + 8 queued) plus one diagnostic worker; admission precedes snapshot cloning and actual input proofs gate delivery. |
| [catalog.go](../internal/lsp/catalog.go) | Session catalog, root/file state, atomic input acceptance and invalidation, `WorkQueue` scheduling, two file workers, `Index.Begin/Reuse/Commit`, and reverse-dependency invalidation. |
| [catalog_discovery.go](../internal/lsp/catalog_discovery.go) | Config refresh, resumable `Scanner`, directory priority hints, `Membership` sweep rounds, deletion confirmation, scope completeness, and progress logging. |
| [catalog_readiness.go](../internal/lsp/catalog_readiness.go) | Incremental per-file readiness contributions to root/scope counters so readiness checks do not scan every file record. |
| [catalog_inputs.go](../internal/lsp/catalog_inputs.go) | `Documents` read tickets, forward/reverse dependency closure materialization, root/scope/file proofs, and diagnostic completion confirmation. |
| [catalog_symbols.go](../internal/lsp/catalog_symbols.go) | Paginated borrowing of up to 64 immutable `DomainSymbol` summaries per page with cancelable out-of-lock scanning, bounded ordering, and delivery proofs. |
| [publication.go](../internal/lsp/publication.go) | Checks resource ownership first, clears diagnostics for non-Workflows YAML, and publishes local then external diagnostics while distinguishing config errors, incomplete analysis, and unrelated files. |
| [document_workspace.go](../internal/lsp/document_workspace.go) | Reacquires current input for isolated `opened:<URI>` buffers excluded from disk scopes so Quick Fix never targets the wrong scope. |
| [query_cache.go](../internal/lsp/query_cache.go) | Reuses final query results for complete scopes after reacquiring current inputs; keyed by method/params, text, config, and candidate generation. |
| [edits.go](../internal/lsp/edits.go) | Rename and Code Action protocol handling, versioned `WorkspaceEdit` generation, deferred resolve tokens, input fingerprints, and delivery-time config/safety rechecks. |
| [explanation.go](../internal/lsp/explanation.go) | Derives read-only analysis explanations from current buffer/catalog state, separating file and scope completeness and exposing explicit source actions and `argo-workflows/explainAnalysis`. |
| [reference_candidates.go](../internal/lsp/reference_candidates.go) | Lists same-name `WorkflowTemplate` candidates and read-only open actions when caller namespace is unknown, without claiming proven cross-resource binding. |
| [helm.go](../internal/lsp/helm.go) | Conservative go-to-definition at original source coordinates for supported literal Helm sources targeting static resources in the same chart. |
| [render.go](../internal/lsp/render.go), [workspace/chart.go](../internal/workspace/chart.go) | Discovers nearest ancestor Chart, creates and revalidates saved-chart render actions, executes bounded rendering only on explicit command invocation, and opens generated YAML per client capabilities. |

`initialize` advertises incremental UTF-16 sync, completion, hover, definition,
references, document symbols, workspace symbols, and workspace folder updates;
edits additionally respect `workspace.workspaceEdit.documentChanges`.

### Workflow Semantics and Safe Editing

Domain logic lives under [internal/analysis](../internal/analysis):

| File group | Domain responsibilities |
| --- | --- |
| [ownership.go](../internal/analysis/ownership.go), [schema.go](../internal/analysis/schema.go) | Identifies API group/kind and multi-document ownership; maps schema validation results to source diagnostics while distinguishing missing schemas from analysis failures. |
| [projection.go](../internal/analysis/projection.go), [semantic_origin.go](../internal/analysis/semantic_origin.go), [expansion.go](../internal/analysis/expansion.go) | Calls shared `yamlvalue.Project` while preserving Workflow ownership/version checks, per-logical-result expansion budgets, and exact/derived/shared semantic origin tracking. |
| [local.go](../internal/analysis/local.go), [references.go](../internal/analysis/references.go), [arguments.go](../internal/analysis/arguments.go), [depends.go](../internal/analysis/depends.go) | Local templates, parameter/output bindings, call-site arguments, and DAG/steps dependencies. |
| [expressionreferences.go](../internal/analysis/expressionreferences.go) | Identifies expression references and source ranges via the Expr lexer/parser/AST without evaluating expressions. |
| [external.go](../internal/analysis/external.go), [external_exit.go](../internal/analysis/external_exit.go), [inherited_parameters.go](../internal/analysis/inherited_parameters.go) | `templateRef`/`workflowTemplateRef`, namespace and `clusterScope` matching, template inheritance, and caller dependencies with scope-aware incomplete/ambiguous handling. |
| [index.go](../internal/analysis/index.go) | Summarizes resources into shared `index.Facts` and detached `DomainSymbol` records. |
| [queries.go](../internal/analysis/queries.go), [query_context.go](../internal/analysis/query_context.go), [query_schema.go](../internal/analysis/query_schema.go) | Builds temporary query contexts for unfinished YAML and invokes shared `schemaquery` (`Lookup`, `Values`, `AllowsKey`, `Type`, `SelectShapes`) without maintaining a private fallback schema walker. |
| [domain_queries.go](../internal/analysis/domain_queries.go), [domain_external_completion.go](../internal/analysis/domain_external_completion.go), [symbols.go](../internal/analysis/symbols.go) | Local and cross-resource completion, definition, references, and symbol locations. |
| [reference_candidates.go](../internal/analysis/reference_candidates.go) | Enumerates up to 20 same-name `WorkflowTemplate` candidates (from up to 1,000 indexed matches) for static external refs with unknown caller namespace, retaining truncation and completeness flags. |
| [definition_recovery.go](../internal/analysis/definition_recovery.go) | Bounded EOF flow-collection recovery for plain YAML Definition requests only, appending at most two `]`/`}` characters when the entire `templates` block and call scope are intact in the original text; never writes to `FactStore` or weakens diagnostics/edits. |
| [edits.go](../internal/analysis/edits.go), [quickfixes.go](../internal/analysis/quickfixes.go), [localrename.go](../internal/analysis/localrename.go), [pin.go](../internal/analysis/pin.go) | Edit planning, YAML scalar encoding, binding safety checks, and version-pin Quick Fixes. |
| [local_edits.go](../internal/analysis/local_edits.go) | Simulates document-local fixes to prove resource identity, exported templates, and external call boundaries are unchanged so safe local fixes do not block on full-directory indexing. |
| [externalrename.go](../internal/analysis/externalrename.go) | Selects local vs resource Rename from CST cursor position; proves closed complete scope, unique declaration, known namespace, exact origins, capture freedom, and zero new errors for `WorkflowTemplate`/`ClusterWorkflowTemplate` renames. |
| [invocation.go](../internal/analysis/invocation.go), [preparse.go](../internal/analysis/preparse.go), [facts.go](../internal/analysis/facts.go), [facts_store.go](../internal/analysis/facts_store.go), [external_facts.go](../internal/analysis/external_facts.go) | Single-analysis reuse, bounded CLI pre-parsing, shared immutable `FactStore` handoff across catalog and requests, and external diagnostic fact reuse. |

## Shared Toolkit and Isolation Boundaries

[go.mod](../go.mod) pins the published `k8s-crd-toolkit` release
`v0.0.1-alpha.2` (commit `2668c0767ff7fa23610306031593d2c1a272966e`).
[toolkit.lock.json](../contracts/toolkit.lock.json) records the source, module
ZIP, and contract SHA-256 digests (`published: true`); builds use committed
vendor with no sibling checkout or `replace`. [toolkit-design-6.md](../contracts/toolkit-design-6.md)
is the hash-verified API contract.

| Shared package | Usage in this repository | Decisions owned by Workflows |
| --- | --- | --- |
| `source` | Immutable `Snapshot`, `Revision`, `Span`, and UTF-16 mapping across workspace, analysis, and LSP | Local URI policy, LSP document versions, config, and resource limits |
| `yamlview` | Syntax view and original source ranges in `internal/analysis` | Resource GVK ownership, schema selection, and diagnostics |
| `yamlvalue` | Strict effective YAML values and alias/merge provenance (`Shared` flag) in `projection.go` and `query_context.go` | Explicit tag rejection, GVK/version gating, per-logical-result expansion budgets |
| `schemaquery` | Direct queries on compiled `jsonschema/v6` graphs with finite sibling constraints | Offline catalog, release selection, Kubernetes/Argo semantics, LSP wording, and fixability |
| `edit` | Text edit plans turned into versioned `WorkspaceEdit` | Rename/Quick Fix safety, candidate uniqueness, config identity, and client capability checks |
| `workspace.Documents` | Single authority for open buffer bytes, revisions, and read tickets (`catalog.go`, `catalog_inputs.go`) | LSP versions, unavailable/recovery policies, and catalog invalidation |
| `workspace.Scanner` / `Membership` | Bounded directory scanning and sweep observation in `catalog_discovery.go` | Root ownership, exclusions, Helm filtering, config epochs, and Ready/Limited classification |
| `workspace.WorkQueue` | Coalescing per-URI priority work queue in `catalog.go` | Priority rules, worker tasks, worker count (2), and deadlines |
| `index.Index` | Opaque key-prefix symbol/reference storage and cancelable prefix scans (`SymbolsWithPrefixContext`) | Key encoding (`[kind, namespace, name]`), dependency closures, ambiguity/missing semantics, and publication proofs |

Dependency flow is strictly one-way (`argo-workflows-lsp` -> `k8s-crd-toolkit`).
The toolkit has no Argo schemas, LSP scheduler, or editor dependencies, and
`argo-workflows-lsp` and `argocd-lsp` never import each other.

## Input, Indexing, and Request Coordination

1. **Single authority for open inputs**: `Documents` owns open text, revisions,
   read tickets, and total open-byte accounting; atomic UTF-16 `didChange`
   batches reject stale versions or invalid ranges without mutating state.
2. **Invalidation precedes background work**: `session.accept` updates
   `Documents` and invalidates catalog state under one lock, advancing file
   stamps so stale workers cannot commit outdated results.
3. **Current file stays responsive**: Local diagnostics run immediately without
   waiting for full directory scans; closed-file foreground queries fetch only
   required dependencies under a five-second deadline while background discovery
   uses the session context.
4. **Resumable bounded scans**: `Scanner.Next(ctx, 64)` bounds each scan slice
   to 64 work units and 50 ms; only a complete `Membership` sweep for the
   current root/epoch may prune unseen files.
5. **Maintenance convergence**: Periodic maintenance rounds (every ~30s) detect
   missed filesystem notifications, including same-size/mtime content edits,
   while reusing summaries when bytes are unchanged.
6. **Separate publication and query readiness**: Only accepted diagnostic
   publications confirm external diagnostic completion; ordinary queries never
   advance that marker.
7. **Request isolation and delivery proofs**: Light (`Hover`, `Completion`,
   `DocumentSymbol`) and heavy lanes each permit 1 active + 8 queued requests.
   Read-only queries revalidate their own buffer revision, root epoch, and
   dependency proofs; cross-epoch reads may still deliver valid results without
   writing stale entries into session caches. Edit delivery additionally
   reacquires effective root configuration before publishing `WorkspaceEdit`
   and refuses drifted/invalid configs with `STALE_INPUT`.

## Budgets and Lifecycles

| Limit | Current bound |
| --- | --- |
| Single resource text / config text | 5 MiB / 1 MiB |
| Authoritative open text / total request input text | 128 MiB each (open buffers reserved before closed dependencies) |
| Catalog files / `Documents` entries | 100,000 / 100,002 |
| Index symbols / references & deps / logical strings | 1,000,000 / 2,000,000 / 128 MiB |
| Domain symbol summaries | 64 MiB total, 1,000,000 items; 8 MiB per file |
| `WorkQueue` | 512 ready, 100,002 outstanding, 2 file workers |
| LSP request admission | 2 lanes (light/heavy), each 1 active + 8 queued; 1 diagnostic worker; 5s worker deadline |
| CLI one-shot discovery | 50,000 YAML candidates; 5s analysis deadline |
| YAML projection & schema queries | 100,000 expanded/visited nodes per document, 1 MiB scalar, 100,000 effective nodes per logical alias/merge result |
| Per-request parse reuse / shared `FactStore` | 50 MiB / 8 MiB text and 512,000 nodes across catalog and session |
| External diagnostic fact reuse | 20,000 keys / 4 MiB |
| Name candidates / workspace symbols | 1,000 / 20,000; 1,100,000 file/symbol visit budget per request |
| Cold schema compilation | 1 cancelable permit; warm hits read immutable cache directly |
| LSP Go soft memory target | 288 MiB (preserves lower caller limit; skipped for in-process test sessions; restored on exit) |

## Work Observability

`ARGO_WORKFLOWS_LS_TRACE=1` enables opt-in structured work tracing to stderr
(or an injected `LockedWriter` for in-process tests). Each request, input
acceptance, background file index task, config refresh, and diagnostic batch
carries its own counter context; when disabled, tracing hooks return immediately
before context lookups or clock reads. Trace records never include document
text, configuration contents, or URI lists, and never alter scheduling, caching,
or input proofs. See [internal/worktrace/trace.go](../internal/worktrace/trace.go)
and [internal/lsp/serve.go](../internal/lsp/serve.go).

| Field | Counted boundary |
| --- | --- |
| `readAttempts` / `readFailures` | Bounded input acquisition attempts and terminal failures (stat, budget, identity, or stability rejections; missing optional config still counts failed open). |
| `readFiles` / `readBytes` | Completed file reads and bytes read, retained even if a subsequent stability check rejects the snapshot. |
| `parseCalls` / `parseBytes` | Product invocations of the YAML parser and submitted input byte length (normal, preparse, Helm, recovery, and synthetic queries tracked separately; view cache hits are not parses). |
| `projectionCalls` / `configDecodes` | YAML value projections and strict/presence config decodes. |
| `schemaLoads` / `schemaCompiles` | Embedded schema JSON decodes and cold schema compilations (with call, hit, and permit-wait counters). |
| `schemaQueries` | Product calls to `Lookup`, `Type`, `Values`, `AllowsKey`, and `SelectShapes`. |
| `domainPasses` / `domainResources` | Local/external domain rule passes and inspected resource count; external diagnostic cache hits are tracked separately. |
| `factsRestored` / `projectionsRestored` | Document views and projections restored into the current request from `FactStore`, reported alongside `resultCacheHits`. |

Foreground `start` and `finish` records separate queue time, worker service,
terminal reply, and worker-slot release (`cancelToReplyNanoseconds` vs
`cancelToReleaseNanoseconds`). When tracing is active, the first parser call of a
request emits `parse-start` with request identity, parse purpose, and submitted
byte count so cancellation tests can trigger deterministically after parsing
begins.

## Build, Adapter, and Release Isolation

| Boundary | Implementation |
| --- | --- |
| Catalog & schema generation | `tools/devtool collect-catalog`, `tools/devtool check-modeled-rules`, and `tools/devtool normalize-schemas` ([tools/devtool/compat.go](../tools/devtool/compat.go)); runtime reads embedded assets only. |
| Go vendoring | `tools/devtool vendor-native` ([tools/devtool/compat.go](../tools/devtool/compat.go)) restores native parser sources and verifies/reapplies the Expr and JSON Schema patches. |
| Native packaging & release | `tools/devtool native-build`, `package-native`, `release-stage`, `release-collect`, `release-verify-tag`, and `verify-reports` ([tools/devtool/native.go](../tools/devtool/native.go), [release.go](../tools/devtool/release.go)); verified by [native.yml](../.github/workflows/native.yml) and published by [release.yml](../.github/workflows/release.yml). |
| Zed extension | Maintained separately in [`lazysnail1024/zed-argo-workflows`](https://github.com/lazysnail1024/zed-argo-workflows); does not build Go or embed domain analysis or schemas. |

Native builds never import Rust/Zed or read adapter versions, and packaged
archives never contain editor adapter payloads. See [CI](CI.md) for verification
commands and [distribution.md](distribution.md) for installation and recovery.
