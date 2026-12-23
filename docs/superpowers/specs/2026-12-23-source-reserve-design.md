# Shared source outcomes and recoverable reserve

Status: Proposed. Awaiting user review before implementation planning.

## Goal and numbered agreement

Keep sources that supply nodes passing every enabled check, regardless of source order. Reduce recurring work for unproductive sources without losing their URLs permanently.

1. Test an identical connection once and credit every source containing it. Emit one copy in the output subscription.
2. Distinguish positive evidence, completed checks with no useful nodes and missing evidence. Missing evidence never advances a failure streak.
3. Skip successfully parsed empty node lists without scheduling probes. Fetch and parse failures remain unknown, not empty successes.
4. Move managed URL sources with a sustained zero-useful streak into persistent reserve instead of stamping them dead for 30 days.
5. Recheck reserve sources in bounded batches through the normal worker pipeline. Reactivate a source when any node passes every enabled check.
6. Preserve hand-added, curated and inline source ownership. They may receive outcome reporting but are not automatically moved into reserve.
7. Preserve existing definitive URL-death handling separately from reserve decisions.
8. Recover earlier probation removals only where provenance establishes that reason. Do not clear the whole dead map.
9. Roll out with old probation withdrawal disabled until the worker and crawler agree on the new outcome contract.
10. Verify attribution, incomplete cycles, persistence/restart recovery and bounded admission; review performance and architecture separately.

Out of scope: relaxing filters, fabricating passing nodes, changing manual-source ownership, clearing all dead caches, promising recovery of unavailable historical configuration or claiming the earlier node-count drop has a proven cause.

## Current code constraints

- `internal/stable/merge.go:Merge` deduplicates by lowercased server and port. Credentials and protocol settings do not participate. Its first entry owns the probe label.
- `internal/stable/checker.go:countSourceStages` credits the source encoded in that label. Existing published-node metrics represent exclusive attribution.
- `Checker.RunOnce` preserves the previous published list on no entries, no survivors, cancellation or probe failure. Source outcomes currently reach the observer only after successful publication.
- `internal/crawl/outcomes.go` folds a metrics snapshot using the publication timestamp.
- `internal/crawl/probation.go:withholdCondemned` currently dead-stamps withdrawn URLs and adds them to the deny set.
- `internal/crawl/state.go` stores dead URLs as expiry timestamps without a removal reason. That map alone cannot distinguish historical probation removals from definitive URL deaths.

## Identity and attribution

Do not equate endpoint identity with connection identity. A positive result may be shared only among configurations whose effective connection parameters match, excluding display names and provenance. Protocol, credentials, TLS settings and transport settings remain significant. Unknown or unsupported equivalence must fail closed: do not share its verdict.

Preserve the existing endpoint-level merge policy in this change. Build source membership for exact connection matches alongside it. If two configurations share server and port but differ in connection parameters, the non-selected configuration is untested. Its source cannot receive a negative verdict solely because the other configuration failed, or a positive verdict solely because it passed.

This intentionally permits some sources to remain active as unknown. It avoids expanding probe volume or silently changing output deduplication. A future change to probe competing configurations is separate work, not a prerequisite to safe reserve handling.

The implementation plan must specify the supported identity extraction paths from the repository's parsers before code changes. No heuristic that strips all fragments or compares only IP addresses is acceptable across all schemes.

Keep existing exclusive published-node metrics unchanged. Add distinct shared usefulness and evidence-completeness reporting rather than changing the meaning of existing dashboard totals. Shared per-source counts need not sum to output node count.

## Outcome contract

Worker outcomes form an atomic completed evaluation snapshot, independent of whether the stable subscription was replaced. Include a schema version, a generation identifier, completion time and a source identity tied to the evaluated configuration. A renamed source or replaced URL cannot inherit evidence from an older configuration.

For each source:

- Useful: at least one exact connection from its current body passed all enabled checks.
- Zero useful: fetching and decoding succeeded, no node passed, and every relevant node has a conclusive verdict under the current configuration.
- Unknown: incomplete fetch/parse/probe/filter work, unsupported identity, an untested competing connection, an old report or an absent source row.

Positive evidence can establish usefulness despite another node being unknown. Negative evidence requires completeness. Cached negative results only count when their scope, expiry and configuration are valid; otherwise they are unknown. An empty successfully decoded list is a conclusive zero without probes.

Cancellation and infrastructure failures do not create negative snapshots. A completed evaluation with no survivors may report its outcomes while preserving the last good public subscription. Re-reading a generation is idempotent; a restarted worker must not collide with an earlier generation. Evidence from a different source/configuration generation does not extend an existing streak.

The crawler must reject unsupported schema versions, truncated snapshots and missing completeness information. It must never fall back to exclusive published-node counts.

## Reserve lifecycle

States: active, reserved and trial. Store the full managed source descriptor, lifecycle state, last consumed outcome generation, zero streak, last useful time and next eligible trial time in the crawler state. Preserve headers and other source-specific fetch settings present in the source descriptor.

Active sources remain in `private.yaml`. A completed zero-useful observation advances the streak. Positive evidence clears it. Unknown evidence pauses it. Keep the existing configured probation observation count initially; reset old exclusive-attribution streaks during migration rather than treating them as shared-outcome evidence.

At the threshold, persist the source in reserve before removing its active entry. Do not write a dead stamp for that transition. Keep the existing per-cycle removal cap during rollout.

Reserved sources stay outside active `private.yaml` except for admitted trials. Rediscovery of a reserved URL refreshes provenance without bypassing the trial budget. Selection is oldest-due-first with deterministic ties so new discoveries cannot starve older reserve entries.

Admitted trial sources temporarily enter the normal worker configuration. Useful evidence promotes them to active. A conclusive zero returns them to reserve with a later eligible time. Missing evidence is retried within a bounded trial lease, then returned to reserve without calling the source dead. Count both new trials per cycle and concurrent outstanding trials, so a stalled worker cannot accumulate unbounded active trials.

Trial interval, concurrent cap and per-cycle admission budget are explicit configuration. Before selecting deployment defaults, inspect the current cycle duration, source volume and fetch/probe limits. Defaults must bound added work and guarantee eventual revisit; no capacity claim is made without measurement.

State-file and YAML writes are not one atomic transaction. Use an idempotent reconciliation protocol: persist transition intent first, apply YAML second, then finalize state. A crash or failed write must leave a recoverable source, never an unrecorded deletion. Manual ownership takes precedence during reconciliation. Refuse destructive transitions if state cannot be loaded or persisted.

## Recovery and rollout

1. Inspect current configuration and pause old probation withdrawals without disabling URL-liveness cleanup. Record the observed setting and verification.
2. Back up live state and private configuration to private operator storage, without copying subscription credentials into tracked files or logs.
3. Enumerate available historical snapshots and structured withdrawal records. Match full URL plus removal evidence. Do not infer reason from a dead expiry timestamp alone.
4. Import confirmed probation removals into reserve, removing only the corresponding justified dead stamp. Retain all ambiguous dead entries and report recoverable versus unclassified totals.
5. Deploy worker reporting before enabling the new crawler fold. Verify unsupported/old reporting leaves reserve transitions disabled.
6. Admit recovered sources using the same trial limits as normal reserve entries. Compare additional unique fully passing nodes, cycle duration and active/reserve counts across completed observations. Do not promise restoration of a historical node count.

## Verification and performance

Required behavior checks:

- Identical connection in A and B: one probe, both useful, one output node; reversing source order preserves usefulness.
- Repeated node within A counts once for A.
- Same endpoint with different credentials or transport: no shared success and no fabricated negative verdict for the untested configuration.
- Successful empty parse schedules no probes; failed fetch/parse produces unknown.
- Fully completed zero-survivor evaluation updates source evidence without replacing the previous stable output.
- Cancellation, infrastructure error, stale generation and missing rows do not advance a negative streak.
- Restart, source replacement and changed filter configuration cannot reuse incompatible evidence.
- Reserve transitions survive failures before and after each persistence/YAML boundary.
- Rediscovery cannot bypass reserve admission; a stalled trial consumes bounded capacity and eventually releases it without dead-stamping.
- A passing reserve trial returns to active; a zero trial returns to reserve; older due entries are not starved.
- Manual/curated/inline sources remain outside automatic reserve transitions.
- Recovery touches only records with confirmed probation provenance.

Use targeted package/caller tests and the project compile gate through `nix-shell`. Perform mutation checks in a temporary archive export for attribution, completeness, reserve persistence and admission limits. No mutations in the live worktree.

Measure small mirrored and disjoint source fixtures. Avoid a network probe per membership edge, avoid per-edge string copies and reuse indexed membership storage. Added membership storage is an explicit cost that must be measured and accepted by the performance reviewer. Do not materialize credentials in metrics or log labels.

Update operator guides, routes, metric documentation and Grafana only alongside implemented contracts. Verify the deployed service surface after implementation approval and deployment.
