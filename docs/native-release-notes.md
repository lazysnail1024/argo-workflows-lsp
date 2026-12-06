# Argo Workflows language server - 0.0.1-alpha.6

This alpha adopts `k8s-crd-toolkit` `v0.0.1-alpha.5` (`toolkit-design-8`), completes the standalone Go repository transition with a pure-Go test/release harness, and ships major architectural, performance, and observability improvements merged since `0.0.1-alpha.5`, while retaining automatic compatibility across Argo Workflows 3.0.0-4.1.6.

- Upgraded `github.com/lazysnail1024/k8s-crd-toolkit` from `v0.0.1-alpha.2` (`toolkit-design-6`) to `v0.0.1-alpha.5` (`toolkit-design-8`) and enabled `schemacompile.Options{DeduplicateSubtrees: true}` for embedded CRD schemas, paired with fast embedded catalog decoding in `compat`, dramatically reducing cold schema compilation time and allocations.
- Extracted the Zed editor adapter to its own repository (`lazysnail1024/zed-argo-workflows`), dropped vendored sources and raw schema duplicates in favor of `-mod=readonly`, replaced Python test/release scripts with the pure-Go `tools/devtool` harness, and enforced repository invariants via `devtool lint-repo`.
- Split monolithic Go packages (`internal/analysis`, `internal/lsp`, `internal/cli`, `internal/workspace`) into focused domain files and eliminated all `panic`/`recover` business control flow across production packages in favor of standard Go error chains.
- Added explicit LSP subsystem lifecycle management (`Lifecycle` + ordered start/rollback/reverse close) and a concurrency-safe slow-operation watchdog (`worktrace.Monitor`).
- Added zero-dependency structured logging (`internal/applog`, controlled via `--log-level` or `ARGO_WORKFLOWS_LS_LOG_LEVEL`, defaulting to `off`), optional CLI `--cpuprofile`/`--memprofile` flags, strongly typed CLI/LSP report payloads, and structured `schemaVersion: 1` deprecation notices (`CONFIG_SCHEMA_V1_DEPRECATED`) in `explain-config`.
- Added CGO vs `purego` build tags (`internal/buildinfo`) and exposed `goVersion`, `parserBackend`, `cgoEnabled`, and `buildTags` in `version --json`.

Native executables and archives cover Linux amd64/arm64, macOS amd64/arm64, and Windows amd64, with license/source provenance and `SHA256SUMS`. The independent Zed adapter (`lazysnail1024/zed-argo-workflows`) pins this native release separately after native assets are published.

Use the Helm extension for Helm syntax; see the README for one-time language associations and known source-navigation limits. Separate visible roots remain separate indexes in Zed; open a common parent for cross-repository navigation. This remains an alpha pre-release.
