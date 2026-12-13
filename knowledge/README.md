# HA-Cupbearer Knowledge Base

## Positioning

This directory is **the project's own notebook** — ADR-style records kept for
self-hosting and maintenance of this service.

- It does **not** define external behavior. The version-manifest contract is
  owned by [Armorial Contract](https://github.com/CoreMatch/MC-Contract) at
  `/home/lnb/Desktop/HA/maintanance/Cupbearer/knowledge/0006-version-manifest.md`.
  API shapes, field semantics, and validation rules are normative there, not
  here.
- When an entry here conflicts with Armorial Contract, **fix the entry, not the
  contract**.
- Entries describe only the project's verified current state. Every claim
  carries evidence (`file:line`). Claims that could not be verified are
  marked `not verified`. Gaps and unimplemented items are recorded as-is,
  without sugar-coating.

## Entries

| ID | Title | One-line claim |
|---|---|---|
| [0001](0001-scope-and-boundary.md) | Scope and boundary | Read-only delivery service: it serves the manifest and artifact files placed on disk; it has no upload/ingest API and no authentication. |
| [0002](0002-manifest-v1-serving-and-validation.md) | Manifest v1 serving and validation | The manifest file is loaded, normalized, and validated on every request; a missing file yields an empty manifest; `/api/v1/projects` is the binary-only projection consumed by Cupbearer WebUI. |
| [0003](0003-sha256-not-verified-server-side.md) | sha256 is not verified server-side (unimplemented) | Manifest `sha256`/`size_bytes` are format-checked only; the server never hashes served files, so content identity is currently a consumer-side duty. |
| [0004](0004-configuration-shape.md) | Configuration shape | `config.yaml` is auto-generated on first start from `DefaultConfig` (`:2700`, `./data/artifacts`, `./data/manifest.json`); no sample service config is shipped; compose deployments use the same port. |
| [0005](0005-platform-compose-template-lives-here.md) | Platform compose template lives here | `deploy/` hosts the whole-platform Compose orchestration whose build contexts point at sibling repos; it is deployment tooling, not part of the service's API surface. |
| [0006](0006-version-manifest.md) | HA Cupbearer version manifest | Migrated back from HA-Contract (now MC-Contract) `docs/dev/HA-Cupbearer/version-manifest.md` on 2026-11-07 (source: HA-Contract@bab2a05). |
| [0007](0007-bare-metal-orchestration-scope.md) | Bare-metal orchestration scope and boundary | Config v2 adds an opt-in orchestrator that drives Tinyvisor (artifact → version dir + symlink → script upsert → restart → health → optional post-deploy smoke → rollback), gated by a one-pass graded preflight (blockers refuse with the full report); `manager: aapanel` projects that declare `baremetal.process.panel` restart through the aaPanel guard plugin (`panel_guard`), while undeclared `aapanel`/`manual` projects stay foreign/read-only; mutating endpoints are token-gated fail-closed. |
| [0008](0008-local-e2e-orchestration-verification.md) | Local end-to-end orchestration verification | 2026-11-08 local closed loop on real MaintenanceView binaries: deploy → up-to-date re-run → upgrade → rollback with binary-fingerprint proof; records what was real vs. local_path placeholder. |
| [0009](0009-config-template-code-reconciliation.md) | Config template ↔ code reconciliation | 2026-11-08 full field-by-field audit of deploy/config/*.yaml.tmpl vs each service's config loader: versions, dead/missing fields, ${VAR} injection, stale comments; fixes (missing template mounts, haskinlib seed chain, version markers) and the deliberately-open items. |
| [0010](0010-avalon-cascade-no-helper-measured-boundary.md) | Avalon + Cascade no-helper form: measured boundary | 2026-11-08 isolated deployment of the no-helper form: what works (supervision, control plane, edge room-snapshot flow), what cannot work by design (game start, `/v1/health`, Cascade `/readyz`), what unlocks game start, and the first-mover deployment pitfalls. |
| [0011](0011-container-orchestration-minimal-loop.md) | Container orchestration: design and first closed loop | 2026-11-08 container runtime opened: `runtime` selector, image-as-version, digest-pinned rollback, orphan reconcile; `registry` source still schema-only at that point. |
| [0012](0012-registry-image-source-live-pull.md) | Registry image source: live pull, digest-first pinning, host-login auth | 2026-11-11 `registry` source really pulls at deploy time: `repo@sha256:…` digest-first, post-pull reconciliation fails loud, auth follows the host docker login, pull errors classified 401/403/404/429; measured by pulling a published image back into a live container. |
| [0013](0013-multiarch-images-manifest-list-digests.md) | Multi-arch publication: ten images as manifest lists, pinned by list digest | 2026-11-11 all ten images rebuilt as amd64+arm64 manifest lists (arm64 under QEMU); manifests pin the list digest; pull-and-reconcile verified on both platforms; `go.mod`-vs-`GO_VERSION` toolchain pitfall recorded. |
| [0014](0014-container-path-trigger-first-positioning.md) | Container path positioning: trigger-first interaction, management kept as opt-in capability | 2026-11-11 author directive: bare-metal is the body; container default interaction is the one-click trigger (`POST /api/v1/deploy/container/trigger`, manifest refs → compose override → `compose up -d` → truthful report); implemented container-level management kept as opt-in, nothing removed. |
| [0015](0015-go-toolchain-unified-1.26.10.md) | Go toolchain unified at 1.26.10: no per-service GO_VERSION overrides | 2026-11-12 all Dockerfiles default to 1.26.10 (aligned with go.mod; CI already follows go.mod); compose build override lost its per-service GO_VERSION exceptions; ten images rebuilt with zero build args, six byte-identical (reproducibility proven), four re-pinned in manifests + compose template. |
| [0016](0016-first-run-bootstrap-mv-autostart-infra.md) | First-run bootstrap layer, WebUI autostart, per-path infra | 2026-11-12 one-click first-run initialization (credentials, databases, keys, rendered configs) with the WebUI auto-start supervised form and per-path MySQL/Redis infra semantics; measured E2E on a clean environment. |
| [0017](0017-rename-to-ha-cupbearer.md) | Rename to HA-Cupbearer | 2026-11-12 author directive: HA-Services-Deployer → HA-Cupbearer (the Grail's water is poured by the cupbearer); full rename map, compatibility decisions, and the single surviving record of the old name. |
| [0018](0018-legacy-layout-freeze-scope-and-migration-entry-point.md) | Legacy layout freeze scope and the explicit migration entry point | 2026-12-14 spec §5 decisions: rollback is not frozen (only new updates are, via `checkLayoutFace` + `deployManaged`); flatten → verify → unfreeze ordering so a failed migration keeps the old launch target; no deploy CLI exists, so the entry point is `MigrateLegacy` behind `POST /api/v1/deploy/migrate`; snapshot/migration code fidelity fixes registered in contract 1.21.0. |
| [0019](0019-public-catalog-website-exposure.md) | Public catalog website exposure | Server-rendered HTML on the distribution listener (GitHub-Releases shape, no client fetch); `website.enabled` decides only whether the pages exist and `node.public` decides whether anonymous pulls work — a private node publishes its catalog with no download links; exposure modes filter listing only, and hidden/missing/empty answer 404/404/200 rather than 403. |
