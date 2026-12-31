# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Project Overview

`omni-infra-provider-truenas` is a TrueNAS infrastructure provider for the Sidero Labs Omni platform, developed by Bear Binary. Licensed under MIT. It manages Talos Linux VMs on TrueNAS via the JSON-RPC 2.0 API.

**Requires TrueNAS 25.04 or later.** TrueNAS 27 is the primary version. The legacy REST v2.0 API is NOT supported.

## Prerequisites

- **Go 1.26+**
- **golangci-lint v2+** — must be built with the same major Go version. If you see `unsupported version` errors from the linter, upgrade: `brew upgrade golangci-lint`
- **betterleaks** — secret scanner, runs as a pre-push git hook and in CI. Install: `brew install betterleaks`. Config: `.betterleaks.toml`, baseline: `.betterleaks-baseline.json`

Fastest path to a working env: `make dev-setup` (drives [jarvy](https://jarvy.dev) via `jarvy.toml`). `make dev-diff` previews, `make dev-doctor` diagnoses. Manual install works too — the tool list above is authoritative; jarvy.toml mirrors it.

## Build & Test Commands

```bash
make build            # Build binary to _out/
make test             # Run all unit tests
make test-v           # Verbose tests
make test-integration # Integration tests (requires TRUENAS_TEST_HOST + TRUENAS_TEST_API_KEY)
make lint             # Run golangci-lint (requires v2+)
make image            # Build Docker image
make generate         # Regenerate protobuf from api/specs/specs.proto
```

## Architecture

Uses the standard Omni VM provider pattern with `infra.NewProvider()` + `provision.Step`:

- **Entry point**: `cmd/omni-infra-provider-truenas/main.go` — env var config, builds the Omni client, acquires the singleton lease, registers via `infra.NewProvider()` with health check
- **TrueNAS JSON-RPC client**: `internal/client/` — WebSocket transport with API key auth. VM CRUD, device attachment, storage operations via JSON-RPC 2.0 methods. TrueNAS 25.10 removed implicit Unix socket auth, so WebSocket is the only supported transport.
- **Provisioner**: `internal/provisioner/` — 4 provision steps (`createSchematic`, `uploadISO`, `createVM`, `healthCheck`) + `Deprovision()`
- **Singleton lease**: `internal/singleton/` — distributed lease on `infra.ProviderStatus` annotations. Prevents two processes with the same `PROVIDER_ID` from racing on provisioning. Fail-fast on conflict; stale-heartbeat takeover after `PROVIDER_SINGLETON_STALE_AFTER` (default 45s). SDK has no built-in leader election — we must do this ourselves.
- **COSI resources**: `internal/resources/machine.go` — Machine typed resource backed by protobuf `api/specs/specs.proto`
- **Provider metadata**: `internal/resources/meta/meta.go` — `ProviderID = "truenas"`

### Transport
WebSocket (`wss://<host>/websocket`): JSON-RPC 2.0 with API key auth. Required in all deployments. TrueNAS 25.10 removed implicit Unix socket authentication, so the socket transport was dropped in v0.14.0. With `TRUENAS_API_USERNAME` set, login uses `auth.login_ex`: SCRAM-SHA-512 or `API_KEY_PLAIN`, chosen by `TRUENAS_AUTH_MECHANISM` (`auto`, `plain`, `scram`). Without it, login uses `auth.login_with_api_key`, which TrueNAS 27 deprecates and 28 removes.

### Key SDK packages
- `github.com/siderolabs/omni/client/pkg/infra` — Provider registration and lifecycle
- `github.com/siderolabs/omni/client/pkg/infra/provision` — Provision step framework
- `github.com/cosi-project/runtime` — COSI resource types

### Provision flow
1. `createSchematic` — Generate Talos image factory schematic with qemu-guest-agent extension
2. `uploadISO` — Download Talos nocloud ISO from Image Factory, upload to TrueNAS (SHA-256 dedup via singleflight)
3. `createVM` — Create zvol, VM, attach CDROM+DISK+NIC, start VM, poll for RUNNING
4. `healthCheck` — Verify VM still exists on TrueNAS; reset state for re-provision if deleted externally.

### Configuration
All via environment variables (`.env` file loaded automatically). Key ones: `OMNI_ENDPOINT`, `OMNI_SERVICE_ACCOUNT_KEY`, `TRUENAS_HOST`, `TRUENAS_API_KEY`, `TRUENAS_API_USERNAME`, `TRUENAS_AUTH_MECHANISM`, `DEFAULT_POOL`, `DEFAULT_NETWORK_INTERFACE`. See `.env.example`.

## Documentation Map

- **`README.md`** — Project overview, badges, quick start, configuration reference, usage guide
- **`AGENT.md`** — Step-by-step setup guide designed for AI assistants to walk users through deployment
- **`CONTRIBUTING.md`** — Issues-only contribution model (no PRs accepted)
- **`SECURITY.md`** — Vulnerability disclosure policy
- **`CHANGELOG.md`** — Curated release history (v0.1.0 through current)
- **`llms.txt`** — Structured plaintext for AI/LLM discoverability
- **`docs/architecture.md`** — Detailed architecture with Mermaid diagrams (system context, provision sequence, transport detection)
- **`docs/troubleshooting.md`** — Common issues and solutions (startup failures, provisioning, debugging)
- **`docs/testing.md`** — Unit, integration, and E2E test setup
- **`docs/storage.md`** — Storage guide: Longhorn (recommended default) and NFS auto-storage. democratic-csi was previously listed as advanced; dropped from the supported list 2026-06-03 (no project movement, no active development).
- **`docs/sizing.md`** — Control plane sizing guide: triggers (apiserver p99, etcd slow fsync, OOM, kubectl top pressure), sizing table by cluster scale, HA resize via MachineSet rolling, single-CP in-place on TrueNAS, ZFS/SLOG considerations for etcd.
- **`docs/cni.md`** — CNI selection guide: Flannel (default), Cilium, Calico with Talos-specific setup steps
- **`docs/networking.md`** — Networking guide: bridges, DHCP reservations, MetalLB, VIP, UniFi/pfSense/OPNsense/Mikrotik setup
- **`docs/backlog.md`** — Feature roadmap and backlog items
- **`docs/getting-started.md`** — Beginner tutorial: NAS to running Kubernetes cluster, no prior experience needed
- **`docs/upgrading.md`** — Version upgrade guide and breaking changes
- **`docs/release-testing.md`** — Pre-release validation and promotion process: trigger matrix, pre-soak test matrix (fresh / upgrade / skip-version / rollback), soak window durations, signals to watch, promotion criteria, TrueNAS apps catalog chart bump, post-promotion rollback path. **Required reading before promoting any pre-release to stable.**
- **`docs/provider-research.md`** — Internal research: analysis of all existing Omni providers (architecture patterns, boot methods, SDK usage)

## Release Process

Two flavors of release, both driven by `.github/workflows/release.yaml` on tag push.
The workflow detects the tag shape and adapts:

- **Stable** — `vX.Y.Z` (no `-` in the version core). Published as the repo's "Latest
  release" and tagged in GHCR as `:latest` and `:X.Y` in addition to the version-pinned
  tags. Cut via the `cutting-release` skill.
- **Pre-release** — `vX.Y.Z-rc.N` / `-beta.N` / `-alpha.N`. Workflow's `Detect prerelease`
  step keys off the `-` in the tag name and (a) passes `--prerelease` to
  `gh release create` so the release does not become "Latest", (b) suppresses the
  `:latest` and `:X.Y` Docker tags so a soak-window image cannot displace the stable
  pull. Cut via the `cutting-pre-release` skill when a fix or feature needs validation
  in a real deployment before promotion to stable — patch releases alone are no longer
  safe for first-touch fixes now that the system is live.

Both paths require: signed tag (`git tag -s`), a matching `## [vX.Y.Z…]` entry in
`CHANGELOG.md` (the workflow extracts release notes from it via awk), and explicit
per-version push authorization from the user.

**Provider is on the TrueNAS apps community train** (`truenas/apps` →
`ix-dev/community/omni-infra-provider-truenas/`). A bad stable release lands in
the TrueNAS UI as "Update Available" for every existing install. Therefore every
minor or major bump (and any patch that touches a surface in the trigger matrix)
goes through:

1. `cutting-pre-release` — cut `vX.Y.Z-rc.N`
2. `validating-pre-release` — run the soak matrix and observe the soak window
   per `docs/release-testing.md`
3. `cutting-release` — promote to `vX.Y.Z` from the same commit as the passing rc
4. Catalog chart bump in `truenas/apps` (third-party repo → `public-pr-guard`
   rules apply: hand the maintainer a draft, do not auto-submit)

Skipping the soak on a minor / major bump is the explicit anti-pattern this
process exists to prevent.

## Contribution Model

This project uses an issues-only contribution model. No pull requests are accepted. Contributors open issues describing what they want, and can optionally prototype in a fork. The team handles merges.
