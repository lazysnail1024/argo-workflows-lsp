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
| [internal/cli](../internal/cli) | Dispatches `version`, `check`, `serve --stdio`, `explain-config`, `render-check`, and `lint-official`; freezes CLI terminal outcomes before writing output; enforces child process timeouts, bounded combined output, and Unix process-group / Windows Job Object reclamation ([cli.go](../internal/cli/cli.go), [process_unix.go](../internal/cli/process_unix.go), [process_windows.go](../internal/cli/process_windows.go)). |
| [internal/workspace](../internal/workspace) | Product config (`.argo-workflows-ls.yaml`), scope/target selection, candidate discovery and Helm/chart boundaries, bounded stable disk reads, one-shot CLI collection, request input budgets, and shared read-only `RenderRequest` for CLI and LSP ([config.go](../internal/workspace/config.go), [config_open_unix.go](../internal/workspace/config_open_unix.go), [config_open_windows.go](../internal/workspace/config_open_windows.go)); discovery and resolve never launch external tools. |
| [internal/rendercache](../internal/rendercache) | Held handles, origin markers, and exact inventory for default generated render directories; explicit list/clean refusing modified files, foreign entries, or path substitution; custom output directories stay outside ownership tracking. |
| [internal/helmsource/source.go](../internal/helmsource/source.go) | Detects actual Helm actions and projects supported literals and simple scalars at original byte positions; refuses navigation on structural actions, dynamic keys, or ambiguous identity. |
| [internal/fileuri/fileuri.go](../internal/fileuri/fileuri.go) | Converts between local absolute paths and `file://` URIs, including Windows drive letters and percent-encoding boundaries. |
| [internal/buildinfo/info.go](../internal/buildinfo/info.go) | Exposes server version, source commit identity, and the actual linked toolkit version from Go build metadata. |
| [compat/catalog.go](../compat/catalog.go) | Read-only embedded catalog resolving supported releases, GVK/schema mappings, upstream provenance, and `catalogHash`. |
| [internal/assets/schema.go](../internal/assets/schema.go) | Loads embedded schemas, rejects external schema fetches, structurally deduplicates identical sub-schemas on cold exact-version compilation without altering raw bytes or metadata queries, caches immutable compiled schemas, and serializes cold compilation behind a single cancelable permit. |

[internal/workspace/config.go](../internal/workspace/config.go) manages
`.argo-workflows-ls.yaml`, default namespaces, reference policies, effective
scope targets, metadata reads via `Describe`, excluded-directory / nested-root /
symlink filtering via `Candidate`, bounded single-file reads via `ReadText`,
one-shot CLI collection (selecting scope before validating targets), chart
discovery and `RenderRequest` resolution, and unified open-buffer + closed-dependency
request budgets. Disk reads verify file type, identity, size, and modification
time before and after reading to reject observed concurrent modifications.

### LSP and Persistent Indexing

LSP transport, scheduling, persistent indexing, and editing live in
[internal/lsp/lsp.go](../internal/lsp/lsp.go) (with race and lifecycle tests in
[internal/lsp/catalog_test.go](../internal/lsp/catalog_test.go)):

| Subsystem | Ownership and responsibilities |
| --- | --- |
| Stdio transport & session loop | JSON-RPC framing, capability negotiation, request routing, UTF-16 incremental edits, LSP document versions, and `unavailable` states over immutable snapshots borrowed from shared `Documents`; single owner of mutable session state and transport writes; `ServeWithOptions` supports in-process sessions alongside stdio; two bounded lanes (light queries and heavy requests, each max 1 active + 8 queued) plus one diagnostic worker; admission precedes snapshot cloning and actual input proofs gate delivery. |
| Persistent catalog & discovery | Session catalog, root/file state, atomic input acceptance and invalidation, `WorkQueue` scheduling, two file workers, `Index.Begin/Reuse/Commit`, reverse-dependency invalidation, config refresh, resumable `Scanner`, directory priority hints, `Membership` sweep rounds, deletion confirmation, incremental readiness counters, scope completeness, and progress logging. |
| Input tickets, symbol paging & query cache | `Documents` read tickets, forward/reverse dependency closure materialization, root/scope/file proofs, diagnostic completion confirmation, paginated borrowing of up to 64 immutable `DomainSymbol` summaries per page with cancelable out-of-lock scanning, isolated `opened:<URI>` scope reacquisition for excluded buffers, and complete-scope query result caching keyed by method/params, text, config, and candidate generation. |
| Diagnostics, edits, explanations & Helm/render | Resource ownership checks and diagnostic publication (local then external); Rename and Code Action protocol handling with versioned `WorkspaceEdit` generation, deferred resolve tokens, input fingerprints, and delivery-time config/safety rechecks; read-only analysis explanations (`argo-workflows/explainAnalysis`); unknown-namespace `WorkflowTemplate` candidate listing; conservative Helm go-to-definition at original source coordinates; and saved-chart render actions executing bounded rendering only on explicit command invocation. |

`initialize` advertises incremental UTF-16 sync, completion, hover, definition,
references, document symbols, workspace symbols, and workspace folder updates;
edits additionally respect `workspace.workspaceEdit.documentChanges`.

### Workflow Semantics and Safe Editing

Domain logic lives in [internal/analysis/analysis.go](../internal/analysis/analysis.go)
(with `FactStore` tests in [internal/analysis/facts_store_test.go](../internal/analysis/facts_store_test.go)):

| Subsystem | Domain responsibilities |
| --- | --- |
| Ownership, schema & projection | Identifies API group/kind and multi-document ownership; maps schema validation results to source diagnostics while distinguishing missing schemas from analysis failures; calls shared `yamlvalue.Project` while preserving Workflow ownership/version checks, per-logical-result expansion budgets, and exact/derived/shared semantic origin tracking. |
| Local semantics & expressions | Local templates, parameter/output bindings, call-site arguments, DAG/steps dependencies, and expression references/source ranges via the Expr lexer/parser/AST (with an 8 KiB per-line length bound before lexing, never evaluating expressions). |
| External resolution & indexing | `templateRef`/`workflowTemplateRef`, namespace and `clusterScope` matching, template inheritance, caller dependencies with scope-aware incomplete/ambiguous handling, and summarization into shared `index.Facts` and detached `DomainSymbol` records. |
| Schema & domain queries | Builds temporary query contexts for unfinished YAML and invokes shared `schemaquery` (`Lookup`, `Values`, `AllowsKey`, `Type`, `SelectShapes`); local and cross-resource completion, definition, references, and symbol locations; up to 20 same-name `WorkflowTemplate` candidates (from up to 1,000 indexed matches) when caller namespace is unknown; and bounded EOF flow-collection recovery (at most two `]`/`}`) solely for plain YAML Definition requests without writing to `FactStore` or weakening diagnostics/edits. |
| Safe edits, Rename & fact reuse | Edit planning, YAML scalar encoding, binding safety checks, version-pin Quick Fixes, simulated document-local fix isolation, CST-dispatched local vs cross-file `WorkflowTemplate`/`ClusterWorkflowTemplate` Rename proving closed complete scope, unique declaration, known namespace, exact origins, capture freedom, and zero new errors; single-analysis reuse, bounded CLI pre-parsing, shared immutable `FactStore` handoff, and external diagnostic fact reuse. |

## Shared Toolkit and Isolation Boundaries

[go.mod](../go.mod) pins the published `k8s-crd-toolkit` release
`v0.0.1-alpha.2` (commit `2668c0767ff7fa23610306031593d2c1a272966e`).
[toolkit.lock.json](../contracts/toolkit.lock.json) records the source, module
ZIP, and contract SHA-256 digests (`published: true`); builds use `-mod=readonly`
with no sibling checkout or `replace`. [toolkit-design-6.md](../contracts/toolkit-design-6.md)
is the hash-verified API contract.

| Shared package | Usage in this repository | Decisions owned by Workflows |
| --- | --- | --- |
| `source` | Immutable `Snapshot`, `Revision`, `Span`, and UTF-16 mapping across workspace, analysis, and LSP | Local URI policy, LSP document versions, config, and resource limits |
| `yamlview` | Syntax view and original source ranges in `internal/analysis` | Resource GVK ownership, schema selection, and diagnostics |
| `yamlvalue` | Strict effective YAML values and alias/merge provenance (`Shared` flag) in `internal/analysis/analysis.go` | Explicit tag rejection, GVK/version gating, per-logical-result expansion budgets |
| `schemaquery` | Direct queries on compiled `jsonschema/v6` graphs with finite sibling constraints | Offline catalog, release selection, Kubernetes/Argo semantics, LSP wording, and fixability |
| `edit` | Text edit plans turned into versioned `WorkspaceEdit` | Rename/Quick Fix safety, candidate uniqueness, config identity, and client capability checks |
| `workspace.Documents` | Single authority for open buffer bytes, revisions, and read tickets (`internal/lsp/lsp.go`) | LSP versions, unavailable/recovery policies, and catalog invalidation |
| `workspace.Scanner` / `Membership` | Bounded directory scanning and sweep observation in `internal/lsp/lsp.go` | Root ownership, exclusions, Helm filtering, config epochs, and Ready/Limited classification |
| `workspace.WorkQueue` | Coalescing per-URI priority work queue in `internal/lsp/lsp.go` | Priority rules, worker tasks, worker count (2), and deadlines |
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
and [internal/lsp/lsp.go](../internal/lsp/lsp.go).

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
| Catalog & schema generation | `tools/devtool collect-catalog`, `tools/devtool check-modeled-rules`, and `tools/devtool normalize-schemas` ([tools/devtool/main.go](../tools/devtool/main.go)); runtime reads embedded assets only. |
| Native packaging & release | `tools/devtool native-build`, `package-native`, `release-stage`, `release-collect`, `release-verify-tag`, `verify-reports`, and `run-e2e` ([tools/devtool/main.go](../tools/devtool/main.go), [rune2e_unix.go](../tools/devtool/rune2e_unix.go), [rune2e_windows.go](../tools/devtool/rune2e_windows.go)); verified by [native.yml](../.github/workflows/native.yml) and published by [release.yml](../.github/workflows/release.yml). |
| Zed extension | Maintained separately in [`lazysnail1024/zed-argo-workflows`](https://github.com/lazysnail1024/zed-argo-workflows); does not build Go or embed domain analysis or schemas. |

Native builds never import Rust/Zed or read adapter versions, and packaged
archives never contain editor adapter payloads. See [CI](CI.md) for verification
commands and [distribution.md](distribution.md) for installation and recovery.
