# Documentation Index

This directory maintains the implementation, usage, and maintenance rules for
the current source tree, together with durable lessons learned and regression
requirements. Implementation facts are governed by the corresponding source
code, lockfiles, and executable Go tests.

| Topic | Entry point |
| --- | --- |
| Installation, startup, and minimal usage examples | [Project README](../README.md) |
| Modules, index lifecycle, shared dependencies, and isolation boundaries | [Architecture](architecture.md) |
| Past issues, root causes, fixes, and regression coverage | [Lessons Learned](lessons-learned.md) |
| Building the native server, testing, and updating dependencies | [Development](../DEVELOPMENT.md) |
| Configuration fields, scopes, version precedence, and CLI exit codes | [Configuration](configuration.md) |
| Offline CRD catalog, version coverage, and update procedure | [Multi-Version Support](multi-version-support.md) |
| Native and adapter distribution, offline installation, and recovery | [Distribution](distribution.md) |
| CI workflows, required gates, devtool commands, and E2E verification | [CI](CI.md) |
| Vendored Expr and JSON Schema patches and regeneration rules | [Vendored Patches](VENDORED_PATCHES.md) |
| Multi-root and workspace behavior in Zed | [Zed Workspaces](zed-workspaces.md) |

The [toolkit contract](../contracts/toolkit-design-6.md) and
[implementation lock](../contracts/toolkit.lock.json) are dependency verification
inputs; [native release notes](native-release-notes.md) is the release workflow
input. They retain their paths and are not maintained as historical design
records. Source capabilities can differ from an already published binary; inspect
`argo-workflows-ls version --json` to determine runtime identity.

## Maintenance Boundaries

Usage guides document implemented behavior; module and dependency boundaries live
in `architecture.md`, test execution and CI gates live in `CI.md`, and versions
and publication rules live in `distribution.md`. `lessons-learned.md` retains
observed failures, root causes, fixes, and regression references. Completed stage
plans, audit snapshots, and migration logs are not archived here. API contracts,
release inputs, catalog provenance, fixtures, and licenses have active consumers
and follow their respective identity rules.
