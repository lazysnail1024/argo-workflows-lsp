# Vendored Dependency Patches

The native language server maintains two explicitly tracked third-party source
patches. They are product-level performance fixes rather than shared toolkit
domain logic or undocumented vendor drift. Module versions and upstream licenses
remain unchanged.

| Dependency | Patched file | Problem solved and semantic boundary |
| --- | --- | --- |
| `github.com/expr-lang/expr v1.16.9` | [file/error.go](../vendor/github.com/expr-lang/expr/file/error.go) | Builds error-pointer indentation with `strings.Builder` instead of quadratic string concatenation; leaves tokenizer, parser, coordinates, and user-facing error text unchanged. |
| `github.com/santhosh-tekuri/jsonschema/v6 v6.0.3` | [compiler.go](../vendor/github.com/santhosh-tekuri/jsonschema/v6/compiler.go) | Tracks pending schemas with a `map[urlPtr]*Schema` lookup while preserving ordered-slice enqueue, traversal, and final cache insertion order; adds no extra concurrency state. |

## Identity Records and Regeneration

[expr-patch.json](../contracts/expr-patch.json) and
[jsonschema-patch.json](../contracts/jsonschema-patch.json) record the module
version, original file SHA-256, patch path, patched SHA-256, and rationale. The
patches themselves live in [expr-linear-error.patch](../contracts/expr-linear-error.patch)
and [jsonschema-indexed-queue.patch](../contracts/jsonschema-indexed-queue.patch).
Any dependency upgrade or patch update must re-verify these inputs and outputs
rather than silently accepting different upstream bytes.

From the repository root:

```sh
GOWORK=off go run -mod=vendor ./tools/devtool vendor-native
```

This command runs `go mod vendor`, restores native parser sources, and verifies
and reapplies both patches. Running plain `go mod vendor` is insufficient to
reconstruct buildable native inputs and patches.

The shared toolkit pin is tracked separately by
[toolkit.lock.json](../contracts/toolkit.lock.json) and its
[contract](../contracts/toolkit-design-6.md); local third-party patches in this
repository are not toolkit changes. The `gopkg.in/yaml.v3` package brought in
through shared `yamlvalue` keeps its upstream source and license intact without
local semantic patches; explicit tag rejection is passed via `yamlvalue.Options`.

## Verification After Regeneration

- Expr formatting and bounded expression behavior are verified by
  [internal/analysis](../internal/analysis) tests and the domain/LSP E2E tests
  in [tests/e2e](../tests/e2e).
- JSON Schema compilation, structural equivalence, and multi-version coverage
  are verified by [internal/assets/schema_test.go](../internal/assets/schema_test.go)
  and `TestMultiVersionCatalogAndAuto` in
  [tests/e2e/catalog_compatibility_test.go](../tests/e2e/catalog_compatibility_test.go).

The product five-second analysis deadline, exact target selection, complete
counts, and schema semantics remain unchanged. See [CI](CI.md) for verification
commands and [Lessons Learned](lessons-learned.md) for root-cause context.
