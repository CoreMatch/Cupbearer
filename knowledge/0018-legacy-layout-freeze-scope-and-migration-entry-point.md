# 0018 — Legacy Layout Freeze Scope and the Explicit Migration Entry Point (2026-12-14)

## Status

Accepted (implemented on `feat/bare-metal-runtime-20261214`, contract 1.21.0)

## Context

Spec §5 freezes regular updates of a `legacy_releases_current` unit until an
explicit migration verifies. Three things had to be decided by the implementer
because the spec and the contract leave them open, and each one is a decision
that a later reader must not re-litigate silently.

## Decision

**Rollback is not frozen; only new updates are.** The freeze lives in
`checkLayoutFace`, which the deploy scope of preflight calls (`preflightScope`),
and in the write entry point `deployManaged`. `executeRollback` has no layout
gate at all: a soft-link switch back to a recorded release is a recovery action,
and stripping an operator of the rollback path on a unit we have not yet migrated
would make the freeze more dangerous than the drift it prevents. The assertion is
tested (`TestLegacyUpdatesFrozenUntilMigrated` checks that the rollback preflight
carries no `layout_migration` blocker).

**Flatten first, unfreeze last.** `MigrateLegacy` writes the stable executable by
same-volume atomic rename from the live release bytes, repoints the launch
reference, restarts, health-probes, reads the digest back, and only then clears
`releases/` and `current`. Verification precedes any removal, so a failed run
leaves the old launch target usable and the record in `failed` with the freeze
still in force. On success the on-disk releases are first recorded into
Cupbearer storage (`recordLegacyReleases`), which is what makes rollback survive
the removal. `deployBaremetal` is the unchanged legacy pipeline (reachable from
compat paths and tests); `deployManaged` is the gate in front of it.

**There is no per-target deploy CLI in this repository.** `cmd/` does not exist;
`main.go` only carries the `distribution` subcommand. So "per-target execution
entry" lands as the orchestrator method `MigrateLegacy(ctx, project, dryRun)`
behind two deploy-operator routes (`POST /api/v1/deploy/migrate`,
`GET /api/v1/deploy/migrations`), which is also the only surface the contract can
register. A future CLI is a wrapper, not a second implementation.

## Contract fidelity fixed here

`GET /api/v1/deploy/snapshots/{snapshot}...` requires `project` in the query, so
the four catalogue routes were registered with that parameter and with
`snapshot_project_required` / `snapshot_filter_invalid` /
`snapshot_cursor_invalid` when the 1.21.0 contract registration was made. Two
codes were emitted by the wrong route and were corrected against the registry:
a backend that cannot stream a baseline now says `snapshot_download_unsupported`
(it had been reporting `snapshot_backend_unavailable`, which belongs to the
catalogue store), and a residual catalogue store failure answers 503
`snapshot_backend_unavailable` instead of an uncoded 500. The migrations list
response gained the envelope `message` the unified format requires.

## Consequences

- Contract 1.21.0 removed `x-planned` from the four snapshot routes and added the
  migration surface, so those six routes take part in the bidirectional drift
  check; the 1.20.0 mirror / sync-run / catalogue routes stay exempt because that
  work has not landed.
- A frozen unit is still listed, inspected, preflighted and rolled back; only new
  Cupbearer updates refuse with `layout_migration_required`.
- Migration records live in Cupbearer storage
  (`<bm>/migrations/<unit>/record.json`), never inside the unit.
