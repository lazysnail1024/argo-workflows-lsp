# Development

Requires the exact Go version in [go.mod](go.mod) and a native C compiler (`GOWORK=off`, `CGO_ENABLED=1`, `GOTOOLCHAIN=local`). Dependencies resolve via `go.mod`/`go.sum` with `-mod=readonly`; no sibling checkout, Python, or Rust toolchain is required.

## Build, lint, and test

```sh
go mod download && go mod verify
go build -mod=readonly -o build/argo-workflows-ls ./cmd/argo-workflows-ls
go vet -mod=readonly ./cmd/... ./internal/... ./tools/... ./tests/...
go run -mod=readonly ./tools/devtool lint-repo
go run -mod=readonly ./tools/devtool check-modeled-rules --source-dir compat/upstream/semantic
go test -mod=readonly -race -count=1 ./internal/... ./tools/...
go test -mod=readonly -race -short -count=1 -timeout 10m ./tests/e2e/...
```

## Full E2E with real Argo CLI 3.6.0, Helm 3/4, and packaging

```sh
go run -mod=readonly ./tools/devtool install-tools --output artifacts/local/tools
go run -mod=readonly ./tools/devtool native-build --output artifacts/local/build --platform linux/amd64
ARGO_WORKFLOWS_E2E_BINARY="$PWD/artifacts/local/build/argo-workflows-ls" \
ARGO_WORKFLOWS_TEST_ARGO="$PWD/artifacts/local/tools/argo" \
ARGO_WORKFLOWS_TEST_HELM3="$PWD/artifacts/local/tools/helm" \
ARGO_WORKFLOWS_TEST_HELM4="$PWD/artifacts/local/tools/helm4/helm" \
ARGO_WORKFLOWS_TEST_TOOLS_REQUIRED=1 \
ARGO_WORKFLOWS_TEST_PACKAGING=1 \
ARGO_WORKFLOWS_E2E_REPORT="$PWD/artifacts/local/e2e-report.json" \
  go test -mod=readonly -v -count=1 -timeout 15m ./tests/e2e/...
```

## Formal verification (TLA+)

Requires JDK 21 (`java` on `PATH`, or staged under `artifacts/tools/jdk21`). See [spec/tla/README.md](spec/tla/README.md) for the specification architecture and invariants.

```sh
go run -mod=readonly ./tools/devtool install-tla --output artifacts/tools
go run -mod=readonly ./tools/devtool verify-tla
```

## Release identity and contracts

- Release version check: `go run -mod=readonly ./tools/devtool release-version --source-commit "$(git rev-parse HEAD)"`
- Hash-locked toolkit dependency contract: [contracts/toolkit.lock.json](contracts/toolkit.lock.json) and [contracts/toolkit-design-8.md](contracts/toolkit-design-8.md) (verified by `devtool lint-repo`).
- CI workflows (including 8-shard E2E alignment checked by `lint-repo`): [.github/workflows/native.yml](.github/workflows/native.yml) and [.github/workflows/release.yml](.github/workflows/release.yml).
- Standalone Zed adapter: [`lazysnail1024/zed-argo-workflows`](https://github.com/lazysnail1024/zed-argo-workflows).
