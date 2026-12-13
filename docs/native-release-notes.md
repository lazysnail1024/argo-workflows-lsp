# Argo Workflows language server - 0.0.1

This first `0.0.1` native release adopts `k8s-crd-toolkit` `v0.0.1` (`toolkit-design-8`), adds read-only CST recovery for damaged YAML definition and document-symbol queries, enforces a full CI TLA+ formal verification and live Go-to-TLA+ NDJSON trace suite, and delivers verified scheduler, catalog, fact-store, render-cache, and semantics fixes while retaining automatic compatibility across Argo Workflows 3.0.0-4.1.6 (146 bundled releases across all 8 CRDs).

- Upgrades `github.com/lazysnail1024/k8s-crd-toolkit` to `v0.0.1` (`41f6d94cbd7d136a92519e6c27cd71043d98b106`) and aligns `contracts/toolkit.lock.json` digests.
- Adds read-only CST recovery for `textDocument/definition` and `textDocument/documentSymbol` on damaged YAML buffers and reduces recovery parses, key scans, and header/buffer overhead.
- Adds mandatory CI-enforced SANY2 + TLC model checking (Layer 0 toolkit contracts and Phase 1-5 behavioral specs) and live Go-to-TLA+ NDJSON trace validation with negative controls across `LSPScheduler`, `LSPCatalog`, `AnalysisFactStore`, `ArgoSemantics`, and `HelmAndRenderCache`.
- Fixes verified concurrency, proof-gating, LRU fact-store, manifest-backed `rendercache`, DAG/expression semantics, and CLI safety defects across `internal/lsp`, `internal/analysis`, `internal/rendercache`, `internal/workspace`, and `internal/cli`, while retaining all `0.0.1-alpha.7` unrendered Helm template definition navigation improvements and explicit-only Helm rendering boundaries.

Native executables and archives cover Linux amd64/arm64, macOS amd64/arm64, and Windows amd64, with license/source provenance and `SHA256SUMS`. The independent Zed adapter (`lazysnail1024/zed-argo-workflows`) pins this native release separately after native assets are published.

Use the Helm extension for Helm syntax; see the README for one-time language associations and known source-navigation limits. Separate visible roots remain separate indexes in Zed; open a common parent for cross-repository navigation.
