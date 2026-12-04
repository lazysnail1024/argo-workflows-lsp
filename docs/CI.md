# Automated Acceptance and CI

This document describes the pure-Go CI workflows, required gates, build/packaging
tooling, and E2E test suites for the current source tree. Candidate acceptance is
determined by a complete GitHub Actions run against the exact source commit;
local runs do not replace hosted five-platform verification.

## Workflows and Responsibilities

| Entry point | Scope and gate |
| --- | --- |
| [native.yml](../.github/workflows/native.yml) | Five-platform Go native build, release staging, `go vet`, modeled-rule verification, internal `-race` tests, hybrid Go E2E suite, and the required `Acceptance gate` PR check. |
| [release.yml](../.github/workflows/release.yml) | Release workflow triggered on `VERSION` updates on `main`, `v*` tags, or `workflow_dispatch`; calls `native.yml`, verifies all five platforms and `SHA256SUMS`, creates/verifies the immutable `v<VERSION>` tag, and publishes GitHub Release assets. See [distribution](distribution.md). |
| Zed extension CI | Maintained independently in [`lazysnail1024/zed-argo-workflows`](https://github.com/lazysnail1024/zed-argo-workflows) (`.github/workflows/ci.yml`, `release.yml`, and `released-install.yml`). |

The native matrix covers `linux/amd64`, `linux/arm64`, `darwin/amd64`,
`darwin/arm64`, and `windows/amd64`. The Go version comes from [go.mod](../go.mod),
CGO requires the pinned C compiler per runner, and all module dependencies are
vendored (`-mod=vendor`, `GOPROXY=off`). No Python runtime or Rust toolchain is
used in this repository's workflows. Acceptance jobs run with read-only
`contents: read` permissions; only the `publish` job in `release.yml` requests
`contents: write`.

## Native Workflow Pipeline

1. **`prepare` (`Resolve exact candidate source and version`)**: runs
   `go run -mod=vendor ./tools/devtool release-version` to verify [VERSION](../VERSION)
   and clean committed source at `github.sha`.
2. **`linux-full` (`Native / linux/amd64`)**:
   - Installs checksum-pinned `argo` `3.6.0`, `helm` `3.19.0`, and `helm4` `4.3.1`
     via `go run -mod=vendor ./tools/devtool install-tools`.
   - Builds the isolated release binary in a temporary `git worktree` with
     `-buildvcs=true` via `tools/devtool native-build`.
   - Stages and validates the platform binary, legal `.zip` archive, and
     `release-linux-amd64.json` via `tools/devtool release-stage`.
   - Runs `go vet -mod=vendor ./cmd/... ./internal/... ./tools/... ./tests/...`,
     `tools/devtool check-modeled-rules --source-dir compat/upstream/semantic`,
     and `go test -mod=vendor -race -count=1 ./internal/analysis ./internal/assets ./internal/cli ./internal/lsp ./internal/workspace ./tools/...`.
   - Runs the full pure-Go hybrid E2E suite (`go test -mod=vendor -v -count=1 -timeout 15m ./tests/e2e/...`)
     with real `argo`, `helm` 3/4, packaging verification, and JSON report output.
3. **`native` (`Native / <platform>` for `linux/arm64`, `darwin/amd64`, `darwin/arm64`, `windows/amd64`)**:
   - Runs `tools/devtool native-build` (enforcing `scripts/windows-runtime.json`
     and static linking on Windows) and `tools/devtool release-stage`.
   - Runs `go test -mod=vendor -short -count=1 -timeout 15m ./tests/e2e/...`
     against the staged release binary with packaging verification and JSON report output.
4. **`acceptance` (`Acceptance gate` on PRs)**:
   - Requires `prepare`, `linux-full`, and `native` to succeed.
   - Downloads all five per-platform staged asset bundles and all five E2E JSON reports.
   - Runs `tools/devtool verify-reports` to verify every platform passed with zero
     failures and tested the exact staged binary SHA-256.
   - Runs `tools/devtool release-collect` to re-verify all five archives, licenses,
     source identities, runtime dependencies, and generate `SHA256SUMS`.

## Pure-Go Test Suites and Architecture

All behavioral E2E tests live in [tests/e2e](../tests/e2e) and follow a hybrid
execution model:

- **In-process fast path**: calls `internal/cli.Run` and `internal/lsp.ServeWithOptions`
  over `io.Pipe()`, sharing compiled embedded JSON schemas across tests while
  preserving exact CLI flags, exit codes, JSON-RPC framing, and cancellation semantics.
- **Real subprocess path**: spawns the compiled `argo-workflows-ls` binary for
  CLI output delivery, LSP stdio lifecycle/shutdown, process group / Job Object
  reclamation (`tools/toolhelper`), real `argo` 3.6.0 / `helm` 3 & 4 rendering,
  and native build/package/release verification.

| Test file | Behavioral coverage |
| --- | --- |
| [harness_test.go](../tests/e2e/harness_test.go) | Shared binary build/pinning, dual in-process & subprocess LSP clients, and verifiable JSON E2E report writer (`ARGO_WORKFLOWS_E2E_REPORT`). |
| [cli_workspace_test.go](../tests/e2e/cli_workspace_test.go) | CLI smoke, `version --json`, `explain-config`, output delivery/write failures, workspace config, scopes, and YAML projection boundaries. |
| [catalog_compatibility_test.go](../tests/e2e/catalog_compatibility_test.go) | Catalog provenance, `check-modeled-rules`, all 146 exact releases / 1,052 version-kind pairs, 4.1.6 CEL rules, `auto` vs exact pins, all 9 modeled compatibility rules, `joint-empty`, and LSP `explainAnalysis`. |
| [domain_semantics_test.go](../tests/e2e/domain_semantics_test.go) | Local workflow semantics (all 15 fixtures), external `templateRef`/`workflowTemplateRef` resolution (all 8 scenarios), inheritance, DAG dependencies, and aggregate boundaries. |
| [schema_queries_test.go](../tests/e2e/schema_queries_test.go) | Real CRD schema completion (plain & snippets), hover, and branch filtering across versions, plus synthetic `schemaquery` contract tests. |
| [lsp_lifecycle_editing_test.go](../tests/e2e/lsp_lifecycle_editing_test.go) | Subprocess stdio LSP lifecycle/shutdown, worktrace cancellation recovery, Quick Fixes, local Rename, cross-file resource Rename, delivery-time config revalidation, and reference candidates. |
| [tools_process_packaging_test.go](../tests/e2e/tools_process_packaging_test.go) | Subprocess tool boundaries & descendant PID reclamation (`tools/toolhelper`), real `argo` 3.6.0 / `helm` 3 & 4 integration, and `devtool` native-build / package / release staging controls. |

## Local Verification Commands

From the repository root with the Go version from [go.mod](../go.mod) and a C compiler:

```sh
# Static checks, modeled-rule provenance, and internal race tests
go vet -mod=vendor ./cmd/... ./internal/... ./tools/... ./tests/...
go run -mod=vendor ./tools/devtool check-modeled-rules --source-dir compat/upstream/semantic
go test -mod=vendor -race -count=1 ./internal/analysis ./internal/assets ./internal/cli ./internal/lsp ./internal/workspace ./tools/...

# Native build and full E2E suite (writes verifiable JSON report)
go run -mod=vendor ./tools/devtool native-build --output artifacts/local/build --platform linux/amd64
ARGO_WORKFLOWS_E2E_BINARY="$PWD/artifacts/local/build/argo-workflows-ls" \
ARGO_WORKFLOWS_TEST_PACKAGING=1 \
ARGO_WORKFLOWS_E2E_REPORT="$PWD/artifacts/local/e2e-report.json" \
  go test -mod=vendor -v -count=1 -timeout 10m ./tests/e2e/...

# Fast race-checked E2E subset
go test -mod=vendor -race -short -count=1 -timeout 10m ./tests/e2e/...
```

To include the real `argo` 3.6.0, `helm` 3.19.0, and `helm` 4.3.1 integration
tests on `linux/amd64`, install the checksum-pinned tools once and export their
paths:

```sh
go run -mod=vendor ./tools/devtool install-tools --output artifacts/local/tools
ARGO_WORKFLOWS_E2E_BINARY="$PWD/artifacts/local/build/argo-workflows-ls" \
ARGO_WORKFLOWS_TEST_ARGO="$PWD/artifacts/local/tools/argo" \
ARGO_WORKFLOWS_TEST_HELM3="$PWD/artifacts/local/tools/helm" \
ARGO_WORKFLOWS_TEST_HELM4="$PWD/artifacts/local/tools/helm4/helm" \
ARGO_WORKFLOWS_TEST_TOOLS_REQUIRED=1 \
ARGO_WORKFLOWS_TEST_PACKAGING=1 \
ARGO_WORKFLOWS_E2E_REPORT="$PWD/artifacts/local/e2e-report.json" \
  go test -mod=vendor -v -count=1 -timeout 10m ./tests/e2e/...
```

## Relationship to Real Editor Acceptance

Native CI verifies real CLI/stdio execution, packaging provenance, and checksums
across all five platforms. Zed extension installer/WASI acceptance runs in
[`lazysnail1024/zed-argo-workflows`](https://github.com/lazysnail1024/zed-argo-workflows).
Neither replaces a live Zed GUI session; see [distribution.md](distribution.md)
for the real-editor acceptance checklist and [lessons-learned.md](lessons-learned.md)
for past root causes.
