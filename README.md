# argo-workflows-lsp

[![Native LSP acceptance](https://github.com/lazysnail1024/argo-workflows-lsp/actions/workflows/native.yml/badge.svg)](https://github.com/lazysnail1024/argo-workflows-lsp/actions/workflows/native.yml)
[![Release](https://img.shields.io/github/v/release/lazysnail1024/argo-workflows-lsp?include_prereleases)](https://github.com/lazysnail1024/argo-workflows-lsp/releases)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

Offline Language Server Protocol (LSP) server and static-analysis CLI for **Argo Workflows** (`argo-workflows-ls`).

Provides local YAML diagnostics, deep workflow semantics, Expr template-variable validation, schema completion, hover documentation, cross-file navigation, safe refactoring, and explicit Helm chart validation across all eight official Argo Workflows CRDs—with zero cluster access required.

> **Using Zed?** Install the precompiled Zed extension from [`lazysnail1024/zed-argo-workflows`](https://github.com/lazysnail1024/zed-argo-workflows).

## Showcase: What `argo-workflows-ls` Catches

Given a DAG workflow with a typo in `dependencies`:

```yaml
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: demo
spec:
  entrypoint: main
  templates:
    - name: worker
      container:
        image: alpine:3.20
    - name: main
      dag:
        tasks:
          - name: build
            template: worker
          - name: deploy
            template: worker
            dependencies: [buil]
```

Running `argo-workflows-ls check --root . --format human` reports:

```text
file:///.../workflow.yaml:18:28: WF_DEPENDENCY_MISSING DAG task does not exist: buil
```

In addition to `WF_DEPENDENCY_MISSING`, the analyzer catches missing local templates (`WF_LOCAL_TEMPLATE_MISSING`), missing required input parameters (`WF_ARGUMENT_MISSING`), DAG dependency cycles (`WF_DAG_CYCLE`), duplicate template/task/parameter names (`WF_DUPLICATE_SYMBOL`), invalid `depends` syntax and version-gated task results (`WF_DEPENDS_SYNTAX`), undeclared expression references (`WF_REFERENCE_SCOPE`), and unresolved/ambiguous cross-file `templateRef` targets (`WF_TEMPLATE_REF_UNRESOLVED` / `WF_TEMPLATE_REF_AMBIGUOUS`).

## Capabilities

| Area | What Is Supported |
| --- | --- |
| **Offline CRD Catalog** | **146 bundled Argo Workflows releases (`3.0.0` - `4.1.6`)** covering all **8 official CRDs** (`Workflow`, `WorkflowTemplate`, `ClusterWorkflowTemplate`, `CronWorkflow`, `WorkflowEventBinding`, `WorkflowTaskSet`, `WorkflowTaskResult`, `WorkflowArtifactGCTask`). Default `auto` mode validates against complete supported releases; exact `targetVersion` pinning is optional. |
| **Workflow Semantics** | Full static analysis on `Workflow`, `WorkflowTemplate`, `ClusterWorkflowTemplate`, and `CronWorkflow`: local templates, `steps` & `dag` dependency graphs, loop-result constraints (`AnySucceeded`/`AllFailed`), template inheritance, and Expr AST variable checks (never executing expressions). |
| **Editor Intelligence** | Compiled-schema field & enum completion, hover docs, document symbols, paginated workspace symbols, Go to Definition & Find References across local templates and cross-file `templateRef`/`workflowTemplateRef` targets. |
| **Safe Edits & Rename** | Versioned Quick Fixes for schema typos, enum values, missing templates, and version pins; local template/parameter/step/task Rename; verified cross-file `WorkflowTemplate` & `ClusterWorkflowTemplate` Rename (requires closed complete scope, known namespace, unique exact origins, and versioned open buffers). |
| **Helm Charts** | Plain YAML under chart `templates/` gets full analysis. Raw Helm templates support conservative Go to Definition on literal template names and escaped Argo tags. Explicit Helm 3/4 chart rendering runs only on `render-check` or the editor's saved-chart code action (with optional `renderProfiles`). |
| **Analysis & Version Explanations** | Read-only `argo-workflows/explainAnalysis` (and `explain-config`) showing owning root/scope, document vs workspace completeness, rename refusal reasons, and compatible release candidates under modeled static rules. |

## CLI Commands & Configuration

| Command | Purpose |
| --- | --- |
| `argo-workflows-ls serve --stdio` | Start the JSON-RPC 2.0 LSP server over stdio |
| `argo-workflows-ls check [--root DIR] [--format human\|json]` | Run offline schema and workflow semantic diagnostics |
| `argo-workflows-ls explain-config [--root DIR] [--file FILE]` | Inspect effective `.argo-workflows-ls.yaml`, scopes, and modeled compatibility |
| `argo-workflows-ls render-check [--profile NAME] [--file FILE]` | Explicitly render a Helm chart and validate generated YAML |
| `argo-workflows-ls render-cache [--remove DIR]` | List or safely remove verified generated render directories |
| `argo-workflows-ls lint-official --argo-binary PATH` | Compare local workspace findings against an explicit `argo` CLI binary |
| `argo-workflows-ls version --json` | Print server version, source commit, catalog hash, and supported releases |

Optional project configuration (`.argo-workflows-ls.yaml`):

```yaml
schemaVersion: 2
targetVersion: "auto" # or an exact release such as "3.6.0"
defaultNamespace: argo
referencePolicy: closed
scopes:
  - name: workflows
    include: ["workflows/**"]
```

## Scope & Non-Goals

- **100% local and offline:** never connects to a Kubernetes cluster, never runs workflow controllers, never evaluates dynamic expressions, and never invokes Helm implicitly on open or save.
- **Explicit safety boundaries:** non-Workflows YAML is ignored; dynamic, aliased, merged, or ambiguous source origins never receive unsafe edits.

## Ecosystem

| Repository | Role |
| --- | --- |
| [`lazysnail1024/argo-workflows-lsp`](https://github.com/lazysnail1024/argo-workflows-lsp) | Standalone Go language server & CLI for Argo Workflows (this repo) |
| [`lazysnail1024/zed-argo-workflows`](https://github.com/lazysnail1024/zed-argo-workflows) | Precompiled Zed editor extension & installer for Argo Workflows |
| [`lazysnail1024/argocd-lsp`](https://github.com/lazysnail1024/argocd-lsp) | Standalone Go language server & CLI for Argo CD |
| [`lazysnail1024/zed-argocd`](https://github.com/lazysnail1024/zed-argocd) | Precompiled Zed editor extension & installer for Argo CD |
| [`lazysnail1024/k8s-crd-toolkit`](https://github.com/lazysnail1024/k8s-crd-toolkit) | Shared Go core library (snapshots, YAML CST/projection, schema queries, index) |

## Documentation & Development

- [Configuration & `.argo-workflows-ls.yaml`](docs/configuration.md)
- [Multi-version CRD catalog & modeled rules](docs/multi-version-support.md)
- [Zed multi-root workspaces](docs/zed-workspaces.md)
- [Distribution, releases & troubleshooting](docs/distribution.md)
- [Contributor build, lint & test guide](DEVELOPMENT.md) · [Documentation index](docs/README.md) · [Pinned toolkit contract](contracts/toolkit-design-6.md)

## License

[MIT](LICENSE). Embedded CRD schemas and Go dependencies retain their upstream licenses.
