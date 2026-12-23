# Source reserve implementation plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Replace irreversible probation and stale-liveness removals with a durable reserve and bounded normal-worker trials, while preserving manual ownership and definitive URL deaths.

**Architecture:** The worker publishes a versioned atomic evaluation on its private metrics listener. The crawler consumes that contract, journals lifecycle changes before touching YAML and reconciles unfinished changes on restart. Reserve admission uses the existing worker pipeline rather than a second checker.

**Tech Stack:** Existing Go packages, JSON crawler state, YAML overlays, existing HTTP and metrics infrastructure, Docker Compose and Grafana. No new dependency is required by this plan.

**Spec:** `docs/superpowers/specs/2026-12-23-source-reserve-design.md`. The task context records approval of that spec despite its historical status line. This implementation plan still requires user approval before production edits.

## Global constraints

- Only marked managed URL sources with an empty Body are lifecycle candidates. Name and Feed never establish ownership. Preserve Name, URL, Body, Feed, Managed and HWID exactly.
- Reserve transitions never stamp Dead. Definitive HTTP 404/410/451 and advertised-expiry handling retain their separate dark-cycle guards, TTL and prune protection.
- Unknown, missing, stale or incompatible evidence never increments a zero streak. Reset all legacy exclusive-attribution streaks on migration.
- Preserve endpoint-level merge and all existing exclusive worker metrics. The companion worker plan owns connection identity, shared attribution and outcome publication.
- Initial proposed deployment: probation 6 observations, interval 24h, admission budget 1 per crawler cycle, concurrent trial cap 2 and lease 3h. These bound source admission, not nodes, runtime or capacity.
- State intent precedes YAML application; YAML application precedes lifecycle finalization. Failed state load/save disables destructive lifecycle work. An empty StatePath is not durable storage.
- Private URLs, bodies, HWIDs and credentials stay out of tracked fixtures, logs and metric labels. Tests use synthetic descriptors.
- Implement dependency-ordered integration phases through subagents. Parent alone performs tests, compilation, mutation checks, performance measurements, review, commits and deployment. No gates or product changes occur while writing this plan.
- Each unit below owns at most five explicit files; units are ownership boundaries, not independently green commits. Serialize overlapping file edits, not disjoint work. After the shared contract lands, worker and reserve phases may proceed in parallel on disjoint files. Parent obtains separate architecture and performance reviews and resolves every finding before deployment.

## Review focus

1. An evaluation begun before trial admission can finish afterward. Test the start-time fence in unit 3; completion time alone cannot promote or reject the trial.
2. A hand edit can claim a reserved name or URL, including a different HWID. Test ownership revalidation and cooperative locking in unit 4; never overwrite the incumbent.
3. A directory-sync or final state-save failure can follow a successful rename. Test every persistence boundary in unit 4; keep the descriptor and outstanding capacity until reconciliation succeeds.
4. A fully reserved corpus legitimately has no active managed URLs. Test this separately from truncated or missing YAML in unit 5.
5. A historical probation event can precede a later definitive death. Test exact-stamp recovery conflicts in unit 7; preserve ambiguous Dead records.

## Ownership, phases and file map

The companion plan, `docs/superpowers/plans/2026-12-23-source-outcomes.md`, owns `internal/sourceoutcome`, connection membership, checker completeness, worker HTTP wiring and worker outcome metrics. It must land its shared package before unit 2, and its producer before rollout. Once that contract lands, its worker implementation and this reserve implementation may run in parallel wherever file ownership is disjoint. This plan owns these integration phases:

| Phase | Units | Deliverable |
|---|---|---|
| A | 1-6 | Coherent crawler cutover: durable schema, strict transport, lifecycle, reconciliation, RunOnce, discovery and all affected legacy tests |
| B | 7, 8 | Evidence-backed recovery and environment controls |
| C | 9, 10 | Metrics, dashboard and operator docs, integrated with the worker producer |
| D | 11 | Parent-only integration acceptance and rollout |

Phase A has one integration boundary after the last edit across units 1-6, not a green gate or commit per unit. Replacing outcomeReading in unit 2 invalidates old probation callers until unit 5 removes them; old fold references in github_test.go belong to unit 6 and must also be migrated before this boundary. Units 1 and 5 own the affected state/probation tests; units 2 and 6 own their transport/GitHub test migrations. Do not keep obsolete types, fold methods or compatibility shims just to make an intermediate unit compile.

All commands listed under units are parent-owned acceptance selections, deferred until the containing integration phase's final coherent edit. Do not run red checks, compilation or other gates between ongoing edits. At each phase boundary the parent runs its listed focused selections, including affected existing callers, then reviews and commits the coherent phase through the selective commit API. For phase A this includes migrated GitHub/probation tests, not just newly named reserve tests. Later shared-file work is serialized; disjoint work may proceed in parallel subject to interface dependencies. Unit 11 supplies isolated mutation proofs against the completed implementation, not red checks against a half-migrated worktree.

`state.go` holds persisted types/migration. New `reserve.go` holds lifecycle decisions; new `reconcile.go` owns the journal/YAML protocol; new `ownership.go` owns strict reads and the cooperative writer lock. `outcomes.go` becomes the strict JSON transport. New `recovery.go` validates/imports private recovery evidence. Existing `crawl.go`, `discover.go` and `github.go` remain the only scheduling and discovery implementation. Delete the obsolete exclusive probation path rather than keeping a fallback.

## Shared interfaces and decisions

### Worker contract, owned by the companion plan

Use `internal/sourceoutcome.SchemaVersion = 1`, `SourceID(src config.SubscriptionSource) string`, `Decode(r io.Reader) (*Snapshot, error)` and `Validate(s *Snapshot) error`.

`Snapshot` fields: `SchemaVersion int`, `Generation string`, `ConfigGeneration string`, `StartedAt time.Time`, `CompletedAt time.Time`, `Complete bool`, `SourceCount int`, `Sources []SourceOutcome`. JSON names are `schema_version`, `generation`, `config_generation`, `started_at`, `completed_at`, `complete`, `source_count`, `sources`.

`SourceOutcome` fields: `SourceID string`, `Name string`, `Feed string`, `Managed bool`, `UsefulNodes int`, `Complete bool`, `State State`. JSON uses snake_case. State is `Useful="useful"`, `Zero="zero"` or `Unknown="unknown"`. Useful requires a positive count and can have Complete=false. Zero requires count 0 and Complete=true. Unknown requires count 0 and Complete=false. Snapshot Complete means the evaluation finished with every configured row, not that every row is conclusive.

Decode rejects bodies over 16 MiB, missing required fields (including false booleans and empty Feed), unknown fields, nulls, duplicate keys, trailing/truncated JSON, unsupported schema, duplicate source IDs, count mismatch, invalid timestamps/generations and inconsistent states. StartedAt must be nonzero and no later than CompletedAt. Generation uses a restart-unique process epoch and sequence; ConfigGeneration uses process epoch and effective policy revision, changing on relevant policy reload but not source-set-only churn. SourceID covers the entire descriptor including Name and HWID. The crawler must use that function, not implement another fingerprint. Identical full descriptors coalesce to one JSON row; SourceCount counts distinct IDs. Source-only reload invalidates the endpoint until another evaluation completes without changing ConfigGeneration. Metric-label collisions cannot substitute for exact JSON identities.

`GET /source-outcomes` is on the worker metrics listener; warmup/invalidation is 503 and other methods are 405. No Prometheus-text fallback exists.

### Lifecycle state and local interfaces

New lifecycle state schema is 1; absent/zero schema is the only legacy migration. Unsupported versions refuse writes. Persist `Sources map[string]reserveRecord`, keyed by shared SourceID, and preserve existing unrelated state fields. Add `SchemaVersion int` and `NextTransition uint64` for persistent operation IDs.

`reserveRecord` stores `Descriptor source`, `Lifecycle sourceLifecycle` (active/reserved/trial), `SourceID string`, `ConfigGeneration string`, `LastGeneration string`, `LastCompletedAt time.Time`, `ZeroStreak int`, `LastUsefulAt time.Time`, `NextTrialAt time.Time`, `AdmittedAt time.Time`, `LeaseDeadline time.Time`, `LastRediscoveredAt time.Time`, `Provenance string` and `Pending *transitionIntent`. AdmittedAt is the successful YAML application fence, not the initial planning time. Provenance is bounded private metadata, not a per-rediscovery log history.

`transitionIntent` stores `ID uint64`, `Expected source`, `Desired source`, `From sourceLifecycle`, `To sourceLifecycle`, `WantPresent bool`, `Reason string`, `RecordedAt time.Time`, `LeaseDeadline time.Time` and optional `ExpectedDeadExpiry time.Time` for recovery. Reasons are `zero-useful`, `stale-liveness`, `trial-zero`, `lease-expired`, `trial-useful` and `confirmed-historical-probation`. Every intent retains the full descriptor even if its expected YAML entry is already absent. Trial promotion needs no YAML rewrite but follows durable state finalization.

Exact functions to introduce:

- `sourceIdentity(src source) string`: lossless conversion to config.SubscriptionSource then shared SourceID.
- `(*state).migrateLifecycle(pf privateFile, now time.Time) error`.
- `fetchOutcomes(ctx context.Context, client *http.Client, url string) (*sourceoutcome.Snapshot, error)`.
- `(*state).foldSourceOutcomes(snapshot *sourceoutcome.Snapshot, current []source, now time.Time) error`.
- `selectDueTrials(records map[string]reserveRecord, now time.Time, perCycle, concurrent int) []string`, returning stable IDs.
- `(*state).reservedURLs() map[string]struct{}`: URL suppression for reserved records and pending removals; admitted trials are excluded, and Dead remains a separate set.
- `(*Crawler).planSourceTransitions(st *state, pf privateFile, stale map[string]bool, now time.Time) error`.
- `(*Crawler).reconcileSources(ctx context.Context, st *state, now time.Time) error`.
- `(*Crawler).persistLifecycle(st *state) error`: strict durable persistence; legacy best-effort discovery persistence must not authorize transitions.
- `readOwnership(privatePath string, curatedPaths []string) (ownershipSnapshot, error)`; snapshot contains the parsed private file, curated names/URLs and content revisions of all files read.
- `withSourceWriteLock(ctx context.Context, statePath string, fn func() error) error`: cooperative exclusive lock at `statePath + ".lock"`, held across strict reread, intent save, YAML application and finalization. All crawler state/YAML writers participate, not just reserve code.

Reject stale snapshots whose CompletedAt is not newer than the record's LastCompletedAt, repeats of LastGeneration, snapshots more than 3h old or timestamps in the future. Define `outcomesMaxAge = 3*time.Hour` in `outcomes.go`; expose that fixed acceptance bound in operator docs, not as a second lease setting. Accept no partial snapshot. A ConfigGeneration change resets the streak before consuming new evidence. Descriptor changes start a separate record and cannot inherit evidence. A valid unknown row pauses the streak, but its generation is consumed durably. A missing row pauses without inventing evidence. Trial resolution additionally requires StartedAt >= AdmittedAt and completion no later than the fixed lease deadline. At the deadline lease expiry takes precedence over a late report.

### Transaction and queue rules

1. Before expensive discovery, replay pending transitions and expire leases using current ownership, even if later discovery fails or its budget expires. Invalid state disables lifecycle writes; it never triggers an empty replacement state.
2. Build and validate the complete proposed YAML, run applicable prune protection and persist intent before changing YAML. At threshold, cap new active-to-reserved transitions at `max(2, eligibleActiveManagedURLs*25/100)` per cycle; outstanding removal intents occupy this allowance before new work. Trials/manual/inline entries are outside that denominator.
3. Strictly reread private and every configured curated overlay under the writer lock before each application. Unreadable, missing or malformed configured curated files suspend lifecycle changes. Managed descriptor edits invalidate pending evidence/intents. Manual or curated ownership always wins, including a same-URL/different-HWID entry. Preserve a blocked reserved descriptor without admission; do not seize ownership back.
4. Name reuse does not permit overwrite. Admission uses the existing collision-free naming helper and updates SourceID before evaluating the reminted descriptor. A source manually removed while active is not automatically recreated by reconciliation. An absent entry is only a completed removal when a matching durable removal intent explains it.
5. Atomic writes use a unique same-directory temporary file, file sync, rename and parent-directory sync for state and YAML. A directory-sync error is an error even after rename. Finalization failure leaves the durable intent; replay detects already-applied YAML and finishes without duplicate writes. If admission replay cannot establish the original application time, set AdmittedAt to replay time conservatively and never extend LeaseDeadline.
6. Concurrent trial accounting includes pending admissions and expired trials whose removal has not finalized. New budget zero stops admission but never replay or lease cleanup. Sort by NextTrialAt ascending then SourceID; take min(per-cycle budget, remaining concurrent slots). Completed/expired attempts set NextTrialAt to attempt completion/expiry plus interval. New imports receive nondecreasing due timestamps at import time; rediscovery never moves priority or extends a lease.
7. A finite backlog receives eventual revisits only with positive budgets, recurring successful crawler writes and a running worker/crawler. A continually growing earlier-due import stream or permanent write failure voids that claim.
8. Re-reading cannot protect an arbitrary noncooperating writer racing the rename. The supported operator protocol is stop the crawler for edits or acquire the same lock; only one crawler process may write the shared state. Detect revision changes and replan, but do not claim that detection is an atomic filesystem compare-and-swap.

## Phase A: coherent crawler integration (units 1-6)

### Schema and consumer ownership

### Unit 1: persistent lifecycle records and migration

**Files (3):** Modify `internal/crawl/state.go`; create `internal/crawl/reserve_state_test.go`; modify `internal/crawl/state_test.go`.

**Interfaces:** Produces lifecycle/intent types, state fields and migrateLifecycle above. Keeps legacy Probation decoding only for migration; coordinates removal of legacy fold methods with unit 5 caller migration and unit 6 GitHub test migration before the phase A gate.

- [ ] Add `TestLifecycleMigrationResetsExclusiveStreaks`: legacy Barren=5 and Barren=6 both become ZeroStreak=0; exact full descriptors survive; Dead, Productive, Repos, GitHub and bulk-prune history remain unchanged.
- [ ] Add `TestLifecycleMigrationRefusesUnsupportedState`, `TestLifecycleMigrationExcludesManualAndInline` and `TestLifecycleMigrationIsIdempotent`; test malformed/loadFailed state refuses migration persistence and a second migration preserves trial deadlines.
- [ ] Implement schema validation and migration; preserve all six descriptor fields, initialize only eligible active records and persist migration before any destructive decision.
- [ ] Deferred parent phase A selection: `nix-shell --run 'go test ./internal/crawl -run "TestLifecycleMigration" -count=1'`. Expected PASS after all units 1-6 integrate; no independent unit gate or commit.

### Unit 2: strict outcome transport

**Files (2):** Replace `internal/crawl/outcomes.go`; replace `internal/crawl/outcomes_test.go`.

**Interfaces:** Consumes shared Decode/Validate and produces fetchOutcomes above. Preserve bounded HTTP timeout behavior; shared Decode owns the 16 MiB JSON bound. Define outcomesMaxAge for unit 3.

- [ ] Replace permissive metric parser tests with `TestFetchSourceOutcomesStrict`: valid Useful/Zero/Unknown rows pass; old metrics, 503, 404, non-2xx, oversized body, truncated JSON, duplicate keys/rows, absent Complete, null, wrong version, invalid count and trailing JSON return errors and no snapshot.
- [ ] Add `TestFetchSourceOutcomesCancellation` with a deterministic blocked test server; context cancellation returns promptly without partial evidence.
- [ ] Replace old sourceOutcome/outcomeReading/foldLine/foldSample and parser helpers completely. Use shared decoding and retain no exclusive-count fallback.
- [ ] Deferred parent phase A selection: `nix-shell --run 'go test ./internal/crawl -run "TestFetchSourceOutcomes" -count=1'`. Expected PASS only after units 3-6 replace all old consumers and test references; no check between transport replacement and caller migration.

### Lifecycle, reconciliation and caller ownership (same phase A gate)

### Unit 3: evidence folding, transition planning and fair admission

**Files (3):** Create `internal/crawl/reserve.go`; create `internal/crawl/reserve_test.go`; modify `internal/crawl/crawl.go` (Options only).

**Interfaces:** Implements sourceIdentity, foldSourceOutcomes, selectDueTrials, reservedURLs and planSourceTransitions. Add Options fields `ReserveInterval time.Duration`, `TrialMaxConcurrent int`, `TrialBudget int`, `TrialLease time.Duration`. A zero TrialBudget is an explicit off switch.

- [ ] Add `TestReserveEvidence`: five fresh complete zero observations leave active, sixth queues reserve; positive clears streak; positive with incomplete row is useful; unknown/missing/cancelled/incompatible snapshots never add zero evidence. Assert repeat generation, older completion, future time and >3h age do not mutate evidence. Policy epoch change starts a new streak; Name/URL/Body/Feed/Managed/HWID replacement cannot reuse it.
- [ ] Add `TestReserveTrialEvidenceFence`: a snapshot started before admission but completed after it cannot resolve the trial; fresh useful promotes active, complete zero returns reserve and unknown waits only until the fixed deadline. Restart and rediscovery do not extend the deadline. A late completion cannot defeat expiry.
- [ ] Add `TestReserveAdmissionBoundsAndFairness`: seven due records, budget=1/cap=2 admit one; one outstanding plus one pending fills cap; failed removal keeps cap full; budget=0 still allows expiry planning. Deterministic ties use SourceID. Repeated rediscovery and new imports cannot jump older entries. Two failed oldest attempts get later due times, allowing the next entries through.
- [ ] Add `TestReserveRemovalCap`: population 20 permits 5, population 3 permits at most 2, with pending intents deducted. Manual/inline/trials do not enlarge the cap.
- [ ] Implement the pure decisions and exact timing rules above without filesystem writes, private logging or alternate probes. Add `BenchmarkReserveSelection` in reserve_test.go with 80 and 800 synthetic records for the parent-only measurement in unit 11.
- [ ] Deferred parent phase A selection: `nix-shell --run 'go test ./internal/crawl -run "TestReserve(Evidence|TrialEvidenceFence|AdmissionBoundsAndFairness|RemovalCap)" -count=1'`. Expected PASS after the coherent phase's last edit.

### Unit 4: durable reconciliation and edit ownership

**Files (5):** Create `internal/crawl/reconcile.go`, `internal/crawl/ownership.go` and `internal/crawl/reconcile_test.go`; modify `internal/crawl/crawl.go` and `internal/crawl/state.go`.

**Interfaces:** Implements reconcileSources, persistLifecycle, readOwnership and withSourceWriteLock. Existing saveState/writePrivate/writeFileAtomic remain call boundaries; update all their crawler writer callers to the lock protocol. Keep best-effort discovery saves distinct from strict lifecycle saves.

- [ ] Add `TestReserveReconcileCrashBoundaries` with injected failures before/after intent persistence, temp write, file sync, rename, directory sync and final state save. Reload state/YAML after each failure; assert descriptor retained, no dead stamp, no duplicate admission and eventual exact convergence after retry. Failed persistence cannot commit in-memory consumed evidence.
- [ ] Add `TestReserveReconcileOwnership`: manual adoption, current descriptor edit, same URL/different HWID, curated takeover, name collision, missing/malformed private and curated files all preserve operator entries. Reused names remint only on an authorized admission with new SourceID.
- [ ] Add `TestReserveWriterSerialization`: two cooperative writers and an operator replacement before locked reread cannot lose either edit. Test cancellation while acquiring the lock and verify unique temp files. Document the noncooperating rename race rather than pretending to solve it.
- [ ] Add `TestReserveReconcileNoDurableState`: empty StatePath, unsupported schema, loadFailed and read-only state prevent YAML mutation; unchanged YAML still finalizes pending work. Failed admission finalization keeps the original lease and conservative evidence fence on restart.
- [ ] Implement journal/application/finalization; directory-sync both files and release slots only on durable completion. No record may disappear merely because its source left private.yaml. Add `BenchmarkReserveReconcileNoChange` in reconcile_test.go with 80 and 800 synthetic records for the parent-only measurement in unit 11.
- [ ] Deferred parent phase A selections: `nix-shell --run 'go test ./internal/crawl -run "TestReserve(Reconcile|WriterSerialization)" -count=1'` and targeted race check `nix-shell --run 'CGO_ENABLED=1 go test -race ./internal/crawl -run "TestReserveWriterSerialization" -count=1'`. Expected PASS after the coherent phase's last edit.

### Unit 5: RunOnce integration and both removal paths

**Files (5):** Modify `internal/crawl/crawl.go`, `internal/crawl/probation.go`, `internal/crawl/state.go`, `internal/crawl/crawl_test.go` and `internal/crawl/state_test.go`.

**Interfaces:** RunOnce calls reconciliation before discovery, fetches/folds strict outcomes and plans intents before the final merge. Preserve withdrawRoom; remove withholdCondemned/sourceWithdrawals and all obsolete probation fold state/methods once migration is in place.

- [ ] Update `TestRunOnceRetiresASourceNotLiveForTheWholeWindow` to assert 24h plus 6 not-live cycles produces a durable reserved descriptor, no Dead entry and later trial eligibility. Update `TestRunOnceStaleRetirementObeysTheBulkPruneFloor` to assert refused removal leaves YAML and recoverable state intact.
- [ ] Add `TestRunOnceReserveBeforeDiscoveryFailure`, `TestRunOnceEmptyReservedCorpus`, `TestRunOnceTrialExcludesLegacyLiveness` and `TestRunOnceReserveSameSourcesSavesEvidence`: lease cleanup survives a later dark/aborted discovery; intentional all-reserved YAML works, truncated/missing unexplained YAML refuses; admission clears prior liveness and trials never ageManaged-retire; no-change exits still persist consumed evidence.
- [ ] Update `TestAgeManagedDropsRecordsTheCorpusNoLongerHolds` so active liveness cleanup does not delete lifecycle reserve records. Keep malformed-state and truncated-mid-cycle regression tests unchanged in purpose.
- [ ] Add `TestRunOnceDefinitiveDeathSeparateFromReserve`: definitive deaths still dead-stamp only on non-dark evidence and obey allowShrink, while stale/zero/lease transitions never do. A definitive death during trial removes it through the existing death path and releases trial capacity only after its YAML removal is reconciled; it cannot immediately retry from reserve while its Dead stamp is active.
- [ ] Integrate decisions in one validated final YAML batch. Apply existing bulk-prune protection to definitive/stale shrink proposals and the explicit reserve cap to lifecycle withdrawals before durable intent. Do not let retainManaged silently drop stale URLs outside the journal. Preserve manual, curated and inline handling.
- [ ] Deferred parent phase A selection: `nix-shell --run 'go test ./internal/crawl -run "TestRunOnce(RetiresASourceNotLiveForTheWholeWindow|StaleRetirementObeysTheBulkPruneFloor|Reserve|EmptyReservedCorpus|TrialExcludesLegacyLiveness|DefinitiveDeathSeparateFromReserve|RefusesToRebuildACorpusTruncatedMidCycle)|TestAgeManagedDropsRecordsTheCorpusNoLongerHolds|TestLoadStateMalformedFileIsNotClobbered" -count=1'`. Include the affected existing probation/state caller tests after migrating their assertions to lifecycle behavior. Expected PASS only after unit 6's old GitHub fold references are removed too.

### Unit 6: reserve suppression across discovery

**Files (5):** Modify `internal/crawl/discover.go`, `internal/crawl/github.go`, `internal/crawl/crawl.go`, `internal/crawl/discover_test.go` and `internal/crawl/github_test.go`.

**Interfaces:** Consumes `(*state).reservedURLs() map[string]struct{}` from unit 3. It includes reserved/pending-removal URLs, not admitted trials. Thread this separate set into discovery and final mint; do not encode reserve as synthetic Dead expiries.

- [ ] Add `TestDiscoverReservedURLNeverClassified`: Telegram rediscovery updates bounded provenance and rediscovery time without a body fetch, mint, priority change or Dead stamp; DeadTTL=0 does not bypass it.
- [ ] Add `TestGitHubReservedURLNeverAdmittedOrProbed`: candidate filtering happens before novelty probing, including known-URL paths. A reserve-only source never enters the recurring census body set. Already active/manual corpus entries retain existing census behavior.
- [ ] Add `TestReservedURLFinalMintGuard` to discover_test.go: a candidate arriving after early discovery filtering still cannot mint; manual/curated same-URL entries are preserved.
- [ ] Integrate suppression at both pre-fetch paths and final mint; avoid building/copying reserve bodies or per-membership allocations. Trials remain ordinary active worker config but cannot acquire a second slot from rediscovery.
- [ ] Migrate existing github_test.go probation/outcome-fold fixtures and assertions to the strict snapshot/lifecycle contract; remove every old fold reference in the same phase as unit 5's method removal. Preserve their consumer-visible regression coverage rather than retaining obsolete APIs or merely dropping coverage.
- [ ] Deferred parent phase A selection: `nix-shell --run 'go test ./internal/crawl -run "Test(DiscoverReservedURLNeverClassified|GitHubReservedURLNeverAdmittedOrProbed|ReservedURLFinalMintGuard)" -count=1'`, plus the affected existing GitHub tests migrated above. Expected PASS after all units 1-6 integrate. Only then review and commit the coherent cutover, not unit 6 in isolation.

## Phase B: recovery and controls

### Unit 7: selective historical recovery

**Files (4):** Create `internal/crawl/recovery.go` and `internal/crawl/recovery_test.go`; modify `main.go`; create `main_test.go` in the repository root.

**Interfaces:** `type RecoveryCandidate struct { Descriptor source; WithdrawalAt time.Time; ExpectedDeadExpiry time.Time; EvidenceRef string; DescriptorEvidenceRef string; NoLaterDeathVerified bool }` is internal serialized recovery input; private references identify reviewed evidence, not URLs in logs. `type RecoveryReport struct { Imported, AlreadyPresent, Unresolved, Conflicting int }`; `func ImportRecovery(ctx context.Context, opts Options, r io.Reader, now time.Time) (RecoveryReport, error)` performs strict validated imports under the same writer lock. Add `crawl-recover <private-manifest-path>` command using the same crawler paths; it does not crawl or admit trials.

- [ ] Add `TestRecoveryRequiresFullProvenance`: missing descriptor evidence, missing any descriptor field presence (empty HWID/Feed still require explicit proof), absent exact full-URL probation event, unverifiable later-death review or changed current dead expiry remains untouched and counted unresolved/conflicting. URL matching is exact; source name or expiry alone never establishes provenance.
- [ ] Add `TestRecoverySelectiveIdempotentImport`: two confirmed synthetic candidates and three ambiguous Dead keys import only the two into reserve, selectively clear only the matching justified stamps and preserve three ambiguous keys. Re-import is a no-op. Existing active/manual/curated entries cannot be replaced. Import order gets nondecreasing due times.
- [ ] Add `TestRecoveryCrashBeforeDeadClear`: persist the complete import record/intent before clearing a justified Dead entry in the same state protocol; failure preserves the candidate or old stamp, never an unrecorded cleared URL. A stamp changed by a later definitive death cancels clearing on replay.
- [ ] Add `TestCrawlRecoverCommand` in root main_test.go: bad arguments/private manifest failure exit nonzero, valid input reports only counts; no credentials are emitted. Implement manifest presence validation and bounded parsing; this tool validates operator evidence, it does not reconstruct missing historical HWID or Feed.
- [ ] Deferred parent phase B selections: `nix-shell --run 'go test ./internal/crawl -run "TestRecovery" -count=1 && go test . -run "TestCrawlRecoverCommand" -count=1'`. Both must PASS after units 7-8 integrate; commit the reviewed phase, not intermediate edits.

### Unit 8: environment controls and staged deployment configuration

**Files (4):** Modify `main.go`, root `main_test.go`, `internal/crawl/crawl.go` and `docker-compose.yaml`.

**Interfaces:** `func reserveOptionsFromEnv(getenv func(string) string) (crawl.Options, error)` parses only the new reserve controls; merge returned fields into existing crawl options. `func (o Options) ValidateReserve() error` enforces programmatic callers too. No silent fallback on malformed/negative reserve values.

- [ ] Add `TestReserveOptionsFromEnv`: absent knobs select interval=24h, cap=2, budget=0 and lease=3h; explicit budget=1 selects initial enabled deployment. Zero budget disables admissions, never cleanup. Negative/malformed controls fail startup; interval/lease must be positive and cap >=1 when budget >0. Probation=0 independently disables zero-streak withdrawal while stale-liveness and definitive cleanup remain separate.
- [ ] Point default CRAWL_OUTCOMES at `http://sub-preprocessor:9090/source-outcomes`; retain CRAWL_PROBATION default 6 in code but explicit 0 in staged Compose until producer verification. Ship Compose trial budget 0 initially, with exact documented activation values 1/2/3h/24h. Do not enable through image build alone.
- [ ] Validate options before starting the crawler; leave existing unrelated option parsing unchanged. Update command usage for crawl-recover.
- [ ] Deferred parent phase B selection: `nix-shell --run 'go test . -run "TestReserveOptionsFromEnv|TestCrawlRecoverCommand" -count=1'`. After the phase's last edit, parent validates Compose with `docker compose config --quiet` after consulting current tool docs. Expected PASS/exit 0. Commit the coherent phase after review.

## Phase C: observability and documentation

### Unit 9: lifecycle metrics and dashboard

**Files (5):** Modify `internal/metrics/crawl.go`, `internal/crawl/reserve.go` and `deploy/grafana/sub-preprocessor.json`; create `internal/metrics/crawl_reserve_test.go`; modify `docs/guides/monitoring.md`.

**Interfaces:** Add `type ReserveStats struct { Active, Reserved, Trial, Pending int; ObservedAt time.Time }` and `func ObserveReserve(s ReserveStats)` in metrics, publishing one immutable atomic snapshot. Call only from durable loaded/finalized lifecycle state. Export `stable_crawl_source_lifecycle_sources{state="active|reserved|trial"}`, `stable_crawl_source_transitions_pending` and `stable_crawl_source_state_timestamp_seconds`. Pending is orthogonal to lifecycle, not a fourth lifecycle total. No URL, source identity, HWID or generation label. Preserve the old `stable_crawl_sources_withdrawn_total` historical metric without relabeling it as reserve state or incrementing it before a committed withdrawal.

- [ ] Add `TestReserveMetricsAtomicSnapshot`: one durable state with active=4/reserved=3/trial=2/pending=1 renders exactly those gauges with timestamp, and concurrent reads never mix generations. Failed load does not publish fabricated zero counts. Replay does not double-count events.
- [ ] Add `TestReserveMetricsNoPrivateIdentifiers` using synthetic credential-bearing descriptors through lifecycle observation; exposition contains only the specified low-cardinality data.
- [ ] Add dashboard panels for active/reserved/trial, pending transitions and state age; retain all exclusive funnel queries/labels. Add worker panels for `stable_source_shared_useful_nodes{source,feed,owner}`, `stable_source_evidence_complete{source,feed,owner}`, `stable_source_outcome_state{source,feed,owner,state="unknown|useful|zero"}` and `stable_source_outcome_completed_timestamp_seconds`. State has three one-hot rows per source; complete is a per-row 0/1. These gauges are absent while the outcome holder is invalid/uninitialized. Useful may coexist with complete=0; shared usefulness must never be summed and labeled as unique output nodes. Keep `stable_last_success_timestamp_seconds` and exclusive funnel semantics unchanged. Missing data is unknown, not zero. Keep URLs private and the outcome route on the metrics listener only.
- [ ] Parent checks: `nix-shell --run 'go test ./internal/metrics -run "TestReserveMetrics" -count=1'` and `jq -e . deploy/grafana/sub-preprocessor.json >/dev/null`. Parent checks the rendered dashboard on desktop and mobile after deployment; unchanged old funnel metrics retain meaning. Commit after review, in the same integration commit as newly exposed metrics.

### Unit 10: operator and repository guidance

**Files (5):** Modify `docs/guides/sources.md`, `docs/guides/github.md`, `docs/guides/config.md`, `README.md` and `routes.md`.

**Interfaces:** Documents implemented contract only after units 1-9 and worker producer land. No worker YAML schema change is planned; do not edit example config or AGENTS config shape unnecessarily. Worker plan supplies exact route/metric/type claims for its README/routes portions; one docs owner applies both sets.

- [ ] Replace permanent probation removal and unsupported "no hold" statements with active/reserved/trial semantics, stale-liveness retirement and selective definitive-death handling. Remove advice to delete crawler state to rebuild a truncated corpus; restore coordinated backups instead.
- [ ] Document all new env names, compiled admission default 0 versus proposed enabled deployment 1, strict contract rejection, 3h freshness bound, unknown pause, source/policy resets, lease behavior and shared metrics versus exclusive attribution.
- [ ] Document writer lock path, stop-or-lock operator edits, single crawler ownership, state/YAML failure behavior, manual name/URL/HWID precedence and all-reserved empty-corpus behavior. GitHub docs must cover pre-probe suppression and census exclusion.
- [ ] Document recovery manifest fields, required full descriptor/provenance and exact-stamp conflict checks, idempotent import, no automatic descriptor guessing and no blanket Dead clearing. Include the rollout sequence below in sources.md, not a new implementation diary.
- [ ] Parent documentation review traces each changed claim to implemented source and checks README/routes/guide consistency. Parent alone commits after architecture review.

## Phase D: parent-only integration acceptance and rollout

### Unit 11: parent-only integration acceptance and rollout

**Files:** No production edits in this unit; parent may update only deployment-local overrides and private operator artifacts. No live action occurs before approval and code review.

- [ ] Parent runs each phase's changed test selections only after its coherent last edit, including migrated old GitHub/probation callers at the phase A gate; do not repeat already completed selections at rollout unless later edits affect them. After final integration, run the required project compile gate: `nix-shell --run 'go build ./...'`. This compile-only gate is required by the spec; do not substitute a full test suite or full benchmark. Run focused caller tests for any changed exported API references found by LSP. No red checks run between ongoing edits; the isolated mutation proofs below establish regression sensitivity after integration.
- [ ] In a temporary archive export containing the completed implementation, parent makes one mutation at a time: bypass snapshot completeness (TestReserveEvidence must fail); remove intent-before-YAML persistence (TestReserveReconcileCrashBoundaries must fail); drop pending-slot accounting (TestReserveAdmissionBoundsAndFairness must fail); remove StartedAt admission fence (TestReserveTrialEvidenceFence must fail); bypass recovery stamp comparison (TestRecoverySelectiveIdempotentImport must fail). Restore each mutation in the export and compare to its untouched export copy. Never mutate the live worktree. Companion worker plan owns connection-attribution/completeness mutations.
- [ ] Parent runs separate architecture and performance reviews. Unit 3 adds `BenchmarkReserveSelection` to `internal/crawl/reserve_test.go`; unit 4 adds `BenchmarkReserveReconcileNoChange` to `internal/crawl/reconcile_test.go`, using 80 and 800 synthetic records and no network. Parent command: `nix-shell --run 'go test ./internal/crawl -run "^$" -bench "BenchmarkReserve(Selection|ReconcileNoChange)$" -benchtime=100ms -benchmem -count=1'`. Record observed allocations/time; no repeated full state serialization when unchanged and no recurring fetch for reserved URLs. Companion plan owns small mirrored/disjoint membership benchmarks.
- [ ] Inspect current deployed image/config and record effective crawler/worker settings. Pause old probation using explicit CRAWL_PROBATION=0 and recreate the crawler while leaving CRAWL_PRUNE enabled. Verify the running process setting; prior investigation did not pause it. Stop the crawler for a consistent private backup before migration/import.
- [ ] Back up `.crawler-state.json`, private.yaml and curated/config overlays together to approved private operator storage, preserving permissions. Preserve bounded structured withdrawal logs before rotation. Record checksums and backup time privately; never paste descriptors into tracked files or ordinary chat/log output. Ensure only one crawler writer exists.
- [ ] Deploy worker producer first while consumer/trials remain disabled. Check health, retained subscription, metrics and private `/source-outcomes`; inspect schema, StartedAt/CompletedAt, all rows and identities after a completed evaluation. Verify warmup/unsupported/malformed reporting cannot authorize transitions, including an old worker fixture against the consumer. Do not infer success from process startup alone.
- [ ] Deploy the new crawler with probation=0 and budget=0. Persist migration, verify old streaks reset and unrelated Dead/history unchanged. Reconcile pending work before discovery. Inspect current private YAML and source identities against the worker's evaluated generation, not just latest source count.
- [ ] Correlate recovery candidates privately and import only eligible complete descriptors using crawl-recover while the scheduled crawler is stopped. Report imported, already-present, unresolved descriptor/provenance and conflicting-later-death totals separately. Restart with budget 0, confirm reserve suppression and unchanged ambiguous Dead keys.
- [ ] Enable probation=6 and proposed controls interval=24h, concurrent=2, budget=1/cycle and lease=3h only after worker/consumer compatibility is verified. Verify effective environment, worker hot reload and normal-pipeline trial evidence; observe active/reserve/trial/pending gauges, one zero return, one useful promotion when available and bounded unknown expiry. Do not fabricate a live passing trial if none occurs; deterministic tests establish that branch and live observation records only what happened.
- [ ] Compare additional unique fully passing output nodes, completed cycle duration and active/reserve/trial counts across completed evaluations. If cost regresses, set budget=0 while retaining reconciliation/expiry; do not relax filters or raise concurrency to hide overhead. Keep outcome/metrics ports private. Validate dashboard panels against direct metrics, including no-data states.
- [ ] Rollback: stop crawler before restoring anything. Never run the old crawler against schema-1 state, because its loader can discard lifecycle fields on save. Keep withdrawal/admission disabled and restore only coordinated operator-approved state/config backups; preserve newly recovered descriptors privately. Worker-only rollback leaves the strict consumer unable to accept old reports and must not enable an exclusive fallback.

## Inspection evidence and recovery limits

These are read-only observations from 2026-12-23, not atomic inventory or promised recovery totals. Recompute them at rollout/import.

- Private YAML: 47 entries, 43 marked managed, 1 inline Body and 1 HWID field; curated sources overlay: 49 entries. State: 200 productive channels, 30 liveness records, 3968 Dead keys and 27 legacy probation rows (21 nonzero, none >=6). No reserve field or bulk proposal was observed.
- Retained bounded logs (100000 lines over the preceding 720h) contained 79 distinct full URLs with explicit old probation-withdrawal messages from December 21-23. All 79 matched Dead keys; 3889 other keys were unclassified. Their expiries matched withdrawal time +720h within 2 seconds, which supports stamp attribution but does not prove absence of a later death or recover Feed/HWID.
- Those 79 are confirmed event candidates, not 79 importable complete descriptors or authorization to clear 79 stamps. Logs have name/URL/time/streak/count, not full historical descriptor. Repository-local search found no backup archives; that says nothing about approved external private backups. The stable snapshot contains output/stats/time, not original descriptors.
- Observed crawler scheduling: 1h, depth 3, pages 6, prune enabled and state TTL 720h. Probation/dead-TTL/fetch-timeout overrides were absent; repository defaults 6/720h/3s are not proof of the deployed image's effective defaults.
- Worker configuration observed: interval 1h, fetch timeout 3s, per-source pipeline timeout 5m, two probe rounds, per-attempt timeout 1s, concurrency 16, max_fail 1 and max_avg_ms 800. Last cycle was 1278.426315293 seconds (about 21.3 minutes), with 88 cycles and 0 failures. Last stable stats: 84 evaluated, 58 OK, 21055 merged, 4814 tested and 17 kept; later reload logged 96 sources.
- One cycle is neither a distribution nor spare-capacity evidence. At least 79 admission opportunities are needed for 79 eligible queued entries at budget 1; stalled 3h leases and cap 2 can make this slower than one per hour. Interval 24h is retry eligibility, not a guaranteed complete-backlog sweep. A single large source can dominate work despite source-count bounds.

## Numbered spec coverage and approval boundary

| Agreement | Owner and acceptance |
|---|---|
| 1 identical connection credit, one output | Companion worker identity/membership tests; unit 9 preserves distinct shared/exclusive presentation |
| 2 useful/zero/unknown | Worker producer; units 2-3 strict consumption and evidence tests |
| 3 empty success versus failed parse | Worker empty-fetch tests; unit 2 preserves Zero versus Unknown wire distinction |
| 4 sustained zero to reserve | Units 1, 3-5 migration, cap and durable removal |
| 5 bounded normal-worker trials | Units 3-6, 8 and live activation in unit 11 |
| 6 manual/curated/inline ownership | Units 1, 4-6 and recovery ownership test |
| 7 definitive death separate | Unit 5 regression and unit 6 independent suppression |
| 8 proven historical recovery only | Unit 7 plus private evidence steps in unit 11 |
| 9 pause and worker-first rollout | Units 8, 10-11; no activation before compatibility |
| 10 tests, restart, bounds and separate reviews | Parent checks/mutations in all units and unit 11 reviews |

This document authorizes no implementation or deployment. Parent presents both coordinated plans for user approval, then delegates implementation by the recorded dependencies and ownership boundaries: serialize overlapping files, allow disjoint worker/reserve work after the shared contract, and gate only coherent integrated phases.
