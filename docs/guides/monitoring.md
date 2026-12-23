# Metrics and the Grafana dashboard

> **When to read this:** Read before adding, renaming or rendering a metric, or before editing `deploy/grafana/sub-preprocessor.json`. A metric name is a wire format from the moment it ships.

## Monitoring / metrics (Prometheus + Grafana)

The stable worker exports per-cycle stats as Prometheus metrics, visualized by a
Grafana dashboard. **The dashboard AND its NixOS wiring live in this repo** so they
track the metric names; the NixOS host pulls them in as a flake input — do NOT
vendor the dashboard into the nixos repo.

- `internal/metrics` renders `stable.CycleReport` as hand-rolled Prometheus text
  exposition (deliberately no `client_golang` — the `google.golang.org/protobuf =>
  metacubex/protobuf-go` replace in `go.mod` makes it risky). Served on an internal
  listener (`server.metrics_listen`, default `:9090`); `docker-compose.yaml` publishes
  it loopback-only — `127.0.0.1:9091:9090` for `sub-preprocessor`
  (`docker-compose.yaml:12`) — keep it non-public. One published port per deployment,
  and each deployment gets its own scrape job (last bullet); the second instance that
  carried one was retired 2026-08-26.
- Data flows via the nil-safe `stable.Reporter`: `RunOnce` hands a `CycleReport` to
  `metrics.Metrics.Observe` on a published cycle and `ObserveError()` on any abort.
  **Adding/renaming a metric? Update
  `deploy/grafana/sub-preprocessor.json` in the same commit.** Every family now has its panel
  half: the last exception, `stable_probe_refused_nodes`, got panel 34 on 2026-09-14, and the
  five `stable_crawl_topic_*`/`group_empty` counters got panels 35 and 36 in the same pass.
  A new through-node gate adds no metric: its series are the shared `stable_filter_*` family
  under a new `filter` value, so the dashboard edit it owes is the legend pair on the
  through-node panels, a `byName` override for `<gate> in` (dashed) and `<gate> kept` (solid)
  in a color no other gate already uses. Without it the new gate draws in Grafana's default
  palette and its two lines read as noise beside the named ones.
- **The cycle is timed per PHASE, and the probe phase is not what its name suggests.**
  `stable_cycle_phase_duration_seconds{phase}` carries `fetch`/`merge`/`dead_filter`/
  `probe`/`egress`/`publish`; they sum to slightly LESS than
  `stable_cycle_duration_seconds` because the steps between them (dead-cache write,
  survivor selection, cache prune, report assembly) belong to no phase, and the panel
  draws the total over the stack so the residue is visible rather than hidden.
  `phase="probe"` is the whole `Prober.Probe` call — payload parsing, then the TCP
  reachability pre-check at its own concurrency OUTSIDE `check.concurrency`, then the
  URL-test rounds — so `check.timeout * check.rounds` bounds only its last part. The
  pre-check is deliberately not its own phase (that needs a per-cycle path back out of
  `Probe`, and `Prober` gained a per-node `ProbeResult.Stage` instead of a second
  return value); read its share off `stable_precheck_dialled_endpoints` and
  `stable_probe_outcome_nodes{stage="condemned"}`, against `stable_precheck_trusted` (see the
  pre-check bullet below). A cycle that ABORTS publishes no
  phase numbers at all, so both families keep describing the last cycle that PUBLISHED.
- **An RSS reading from a `GOGC=off` run is not a per-phase allocation figure.** With the
  collector off, RSS approximates CUMULATIVE allocation, so the number belongs to no phase and
  cannot be attributed to one — the same attribution the
  `stable_cycle_phase_duration_seconds{phase}` bullet above exists to police. Measure with the
  collector on: over the real 163-source corpus the fetch/parse phase allocated 40.69 MB before
  the wave and 24.57 MB after.
- **`check.concurrency` is per-deployment; nothing may pin one value.**
  `config/config-example.yaml` ships 16 against its own `max_avg_ms: 800`
  (`config/config-example.yaml:265`, `:266`), with the measured rationale in its comment. The
  second compose instance, retired 2026-08-26, shipped 32 against `max_avg_ms: 4000`
  and `check.timeout: 5000ms`: 16 was the knee measured against an 800ms gate, where
  the +107ms that conc=64 adds is 13% of the budget and only 2.7% of a 4000ms one.
  That spread is the argument for DERIVING `precheckDialBudget` from `check.timeout`
  instead of hardcoding it, and one config does not weaken it — the constant it
  replaced, 500ms, was 8x tighter than the retired instance's gate and deleted nodes
  that instance was tuned to keep, and nothing stops the next deployment from shipping
  that gate again. What the retirement did change is that the derivation is now harder
  to SEE than to keep: the shipped `check.timeout: 1000ms` (`config/config-example.yaml:263`)
  over `precheckAttempts` 2 is exactly the 500ms constant. So the test that still tells
  derived from hardcoded is `TestPrecheckBudgetTracksTheDefaultTimeout`
  (`internal/stable/prober_test.go`), which strips that one line before loading,
  while `TestPrecheckBudgetCoversShippedLatencyGates` reads the shipped example
  as it stands.
- **A histogram bound that marks a gate is a CONTRACT with the config, not a default.**
  `latencyBuckets` MUST carry a bound equal to every `check.max_avg_ms` that any shipped
  config sets, because `SelectSurvivors` admits on exactly that value and a threshold
  landing between two bounds hides the one edge `stable_kept_latency_ms` was added to make
  visible. So moving a `max_avg_ms` ONTO a bound the ladder already carries is a one-file
  edit — that is what the tail past every gate is for — and moving it anywhere else adds
  its bound in the same commit. Never append a bound the ladder already has:
  `writeHistogram` emits one line per element with no dedupe, so a duplicate renders two
  identical `le=` series and Prometheus rejects the whole scrape.
  The ladder carries EVERY shipped value rather than the one this deployment runs,
  because a second deployment scrapes this same metric name under its own job and may
  gate elsewhere: 4000 sits on the ladder (`internal/metrics/metrics.go:38`) as the
  retired second instance's gate and now rides the tail that every bound past the live
  gate is already in, so keeping it costs nothing and re-adding it would cost a commit.
  All three halves are enforced rather than merely written here:
  `TestLatencyBucketsCoverShippedGates` reads the shipped example through `config.Load`
  (`shippedConfigSource`, `internal/metrics/ladder_test.go`),
  `TestLatencyBucketsCoverTheDefaultGate` covers the gate it does not exercise by
  loading it with the key stripped, and
  `TestLatencyBucketsAreStrictlyIncreasing` catches the duplicate.
- **A count of nodes the pipeline KEPT never rides `FilterReport.Dropped`.** That map renders as
  `stable_filter_dropped_nodes{filter,reason}`, which the dashboard titles "drops by reason", so a
  kept count carried through it reads as a drop. The reachability pre-check is the worked example of
  the right shape: `PrecheckReport` on `CycleReport` (like `TraceReport`), rendered by its own
  `writePrecheck` as
  `stable_precheck_{trusted,dialled_endpoints,refused_endpoints,unresolved_endpoints}`, with the
  three states apart — `trusted 1` = the verdict was used, `trusted 0` = its breaker rejected the
  verdict as implausible so every node was probed, nothing rendered = no pre-check ran. A gate that
  is OFF must not read like a gate that is FINE, and a stage that never ran must not read like one
  that ran and found nothing. A tripped breaker condemns nobody, so `stage="condemned"` reads 0
  exactly as it does for a pre-check that found every server reachable. The condemned count stays
  OUT of `Dropped` too: the pre-check is not a filter, and its counts are ENDPOINTS where every
  filter series counts NODES. The trace families carry the same absent-gating: `writeTrace` renders
  `stable_trace_{answered,unanswered,moved}_nodes` only for a cycle whose egress stage reached the
  trace (`TraceReport.State`, set only in `applyTrace`), so a gap reads "no trace ran" instead of
  the old byte-identical "trace ran and nobody answered". Metric names are a wire format from the
  moment they ship, exactly like the drop-reason strings — which cuts both ways: the gemini gate
  once had three tiles and three series of its own (`stable_gemini_gate_*`, panels 23-25), removed
  2026-09-14 because the per-filter family already carries the gate
  (`stable_filter_{in,kept,dropped}_nodes{filter="gemini"}`, `stable_filter_trusted{filter="gemini"}`)
  and a second account of one stage is a second thing to keep true. The direct account came back
  as two coverage gauges on the same per-filter family, `stable_filter_{verified,unverified}_nodes{filter}`
  (2026-10-17): `verified` counts survivors whose check reached a conclusive verdict — a pass OR a
  refusal, so a refusal appears there even when the breaker discards its drop — and `unverified`
  counts survivors that answered without the evidence the classifier reads. Both count entry
  labels after the port fold and both describe the last published cycle. An unreachable entry is
  in neither for the marker and strict gates. A tripped batch normally
  keeps it and zeroes the drop (`trusted=0`);
  DeepL instead drops failed entries even with `trusted=0`, suppressing only persistence.
  Coverage renders only for a measured account, so a ran-but-blind
  gate reads `verified 0` / `unverified N`; an absent/cancelled gate and the bandwidth filter
  render no coverage sample at all. The old cross-panel inference — `reason="blocked"` at 0 while
  the other API gates drop nodes (production 2026-09-09: gemini blocked 0, claude 2, with 223 of
  223 checks inconclusive) — is no longer the reading to use; the coverage pair states it directly.
  The count itself also survives on the per-cycle WARN `gemini gate verified nothing for these
  checks`. A marker gate's
  body that was not read to its end (a read error, the deadline expiring after the headers, or a
  body past `maxAPIBody`) is kept the same way and warned about by `apiFilter.apply`'s per-cycle
  WARN **when the bytes received carried no marker**; an observed marker is still a refusal and
  books `reason="blocked"` like any complete one. Every Gemini answer `geminiInconclusive` flags
  rides the same unverified count. DeepL is strict: a response without dual-transport
  acceptance is dropped with `reason="unverified"` (unless a `451` makes it `blocked`).
  That reason is emitted only for DeepL; marker gates still keep unverified entries.
- **`kept` means two different things, one per scope, and the per-source funnel is where that
  bites.** Each source carries four falling counts —
  `stable_source_{nodes_total,valid_nodes,tested_nodes,published_nodes}{source,feed,owner}`:
  yielded, survived the IP stage, survived the URL test, reached the published payload — with
  `stable_source_dropped_nodes{source,reason}` splitting the first gap by reason, `unsupported`
  aside (it counts unparseable input LINES, which never entered `nodes_total`). The parse
  boundary of that reason moved once, 2026-09: `parseVmess` now accepts the Xray VMessAEAD
  form (`vmess://<user>@host:port`, dispatching on the `@` cue,
  `internal/subscription/vmess.go:25-36`, the AEAD arm at :126) and re-encodes a url-safe
  base64 body in the standard alphabet (:78-99), so a source serving either shape books
  those lines as nodes instead of `unsupported` — one real source went from 0 to 411
  accepted vmess nodes — and a residual `unsupported` count now means lines that are
  genuinely not nodes, not "this source is Xray-flavoured".
  `dropped_nodes` alone carries no `feed` and no `owner`, by decision: it is 3507 of
  the 5511 per-source samples the exporter renders — 7 of every 11 per source, exact whatever the
  build — and no panel or rule asks for drops by owner, so per-source drops are the one question
  still answered through `source`. The gap readers get wrong is the first one, and it is not the probe's failure
  rate: `valid_nodes` is counted per source in `fetchSources`, BEFORE `Merge`, while
  `tested_nodes` is counted after it, and SIX stages sit between them — `Merge` drops a node
  whose line will not re-parse, one `PlaceholderNode` names, one whose lowercased `server:port`
  an earlier source already claimed, and one `relabelNode` fails; then `filterDead` skips every
  merged node the dead cache holds, before `SelectSurvivors` ever sees it; and only the
  remainder is URL-tested. The biggest term is the dedupe, not the dead-node
  skip: measured 2026-08-15, `valid_nodes` summed over sources less `stable_merged_nodes` was
  145553 on `sub-preprocessor` (`:9091`) and 64308 on the second instance (retired
  2026-08-26), against a dead skip of 34282 and 32284 and a probe loss of 3102 and 2972.
  Both readings stay: the ordering of the three terms is the finding, and it held on two
  differently curated source lists. Reach for the dead skip second, as the largest term no
  per-source series shows: merged 37760 vs probed 3478 on `sub-preprocessor` and 36109 vs
  3825 on the retired instance, so nine merged nodes in ten never reach
  the URL test at all and probe failure can account for at most the ~9% that did — read
  `stable_dead_skipped_nodes` against `stable_merged_nodes` before blaming a source's probe
  results. Since the 2026-09 round that skip counts only liveness verdicts for the
  production prober: `recordDead` never caches a converter-unmapped or parse-refused node,
  so the standing refusal population re-enters the probe every cycle — visible in
  `stable_probed_nodes` and `stable_probe_refused_nodes` — instead of inflating
  `dead_skipped` after its first refusal (see the dead-cache bullet below).
  The per-name source tables — panel 8 (`Crawler sources`) and panel 22 (`Curated sources`) —
  label the four stages `Fetched` / `IP passed` / `Probe passed` / `Published`.
  These are `nodes_total` / `valid_nodes` / `tested_nodes` / `published_nodes`, respectively;
  the global `stable_kept_nodes` still means PUBLISHED. Display labels remove the ambiguity
  without renaming any metric or changing the per-source funnel.
  The same word carries a UNIT trap one metric over: `stable_kept_latency_ms` observes one value
  per survivor, and that value is the node's MEAN over its rounds rather than a single probe
  sample (`keptLatencies`, `internal/stable/checker.go:384-390`; the `Survivor.MeanMs` it reads is the
  exact quantity `SelectSurvivors` admits on, `internal/stable/select.go:84-87`) — so
  its p90 is a percentile over per-node means, which compress the tail.
- **The per-name tables are a PAIR split by owner, not a row-for-row quality comparison.**
  Panel 8 takes `{owner="crawler"}`, panel 22 takes `{owner="curated"}`, and each ranks
  `topk(25, ...)` on `IP passed` WITHIN its own set. All four source tables are full-width:
  feeds, ownership totals, crawler sources, then curated sources. Panel 21 sums both owners
  into two rows. `owner` is an EXPORTER label, and behind it a
  FIELD rather than a regex over the name: the four per-source counters carry `feed` and `owner`
  beside `source` (`writeSources`, `internal/metrics/metrics.go:366`), read once per source off
  `SourceReport.Managed` (`:375`) and `.Feed` (`:378`, via `sourceFeed` at `:437`) — the
  entry's own fields, carried through `internal/stable/report.go:236-244` (`SourceReport`'s
  `Managed`/`Feed` fields) from the config entry (`checker.go:739-744`) and written by the
  crawler at mint, so a panel, an ad-hoc query and an
  alert cannot disagree about who owns a source and nothing anywhere parses a name to decide.
  Both tables show `source` VERBATIM and no query rewrites a label,
  so the `and on(source)` gate and the `joinByField` transformation see the SAME string, and that
  string is the `private.yaml` / `sources.yaml` key. `feed` and `owner` DO reach these two tables,
  as ordinary columns and once per joined frame, so both panels drop them in `organize`'s
  `excludeByName` exactly as they already drop `job`, `instance` and `__name__` — remove that
  exclusion and the table grows `feed 1 | owner 1` through `owner 4` behind its five real columns.
  That exclusion is the ONLY guard: the `labelsToFields` step ahead of it is inert, because with
  `format: "table"` the Prometheus datasource hands Grafana every label as a plain string FIELD
  and that transformation passes through any field carrying no labels of its own (measured against
  `@grafana/data` 10.4.19 on the shipped transformation arrays, 2026-08-18). `managed: true` is
  WRITE AUTHORITY over `config/private.yaml` — `recheckManaged` (`internal/crawl/crawl.go:540`)
  re-classifies only marked entries (`:548`, testing the field never the name, and skipping a
  `Body` source outright, `:551-554`), `mergeManaged`'s ownership switch (`:648`) passes an
  unmarked entry through verbatim (`:665-670`), and `managedCount` (`:877`) counts only marked
  URL sources so bulk-prune can never delete a hand-added source — and the recheck's liveness
  fetch now carries each managed entry's `hwid` per URL (`:563-568`), judging a source the way
  the worker fetches it — and `owner="crawler"` is that same predicate, read off the
  exposition instead of re-derived per query. Each of those three reads the field for one stated
  reason: a name says nothing about ownership, so a name test would put hand-added entries under
  the crawler's prune and shelter its own behind a rename, and at
  `managedCount` a zero denominator collapses the prune floor to its absolute arm.
  Row counts across the two are NOT comparable evidence of anything: measured on `:9091`, job
  `sub-preprocessor`, 2026-08-16 12:45 +03:00, 439 of the sources reporting series were
  crawler-managed against 45 hand-curated,
  so panel 8's 25 rows are a 5.7% window on its side while panel 22's 25 cover 55.6% of its own.
  The crawler side grows hourly — the same count read 327 a day earlier — so take the live
  denominator from panel 3 (`Sources`, with ok and total values), not a stamp here.
  **The comparison a reader reaches unaided is false, and it is false BY CONSTRUCTION.**
  `config.Load` merges the curated `config/sources.yaml` overlay at
  `internal/config/config.go:1239` (inside `mergeSourcesOverlay`, `:1218`) but appends the
  crawler's `private.yaml` only at `:1167`, and
  `Merge` dedupes FIRST-WINS on lowercased `server:port` (`internal/stable/merge.go:81-88`).
  Concurrency does not reshuffle that: `fetchSources` writes `results[i]` by index
  (`internal/stable/checker.go:720`, `:723`) and reassembles them `for i, r := range results`
  (:733), so config order survives into `Merge` intact. Every curated source therefore claims
  each shared node BEFORE any quality judgement, and panel 22's `Probe passed` and `Published` are
  inflated against panel 8's. Measured floor on the cycle behind those numbers (prod
  `config/.stable-snapshot.json`, `updated_at` 2026-08-16 09:16:16Z, whose 83/231 published split
  matches Prometheus exactly): decoding the inline harvest's body (500 node URIs; that source was
  named `tg-inline` on the date measured and is named `inline` after the cutover) and diffing
  lowercased `server:port` against the published payload found 16 published nodes attributed to a
  curated source that the inline source ALSO yields — `fifthidea` 6, `mehrtat` 5, `bahemmat` 4,
  `yafeisun` 1, at merged-slice config index 10, 2, 5 and 14 against it at 492 of 493,
  so the curated index is below the crawler one in all 16. Read `server:port` off BOTH sides with
  `subscription.Parse` — the call `Merge` uses to build `Entry.Addr` — and never off the URI text:
  `vmess` and legacy `ss`/`ssr` keep server and port inside a base64 payload, so a regex or a
  URL-shaped `server:port` extraction finds 15 of these 16 and silently skips the `vmess` one
  (`bahemmat-481` at `165.140.216.142:443`, on both sides). A FLOOR, not the total: only 1 of the
  447 `private.yaml` entries carries an inline body (file at 2026-08-16 12:15 +03:00), the other
  446 being URLs the measurement did not fetch.
- **The feed breakdown (panel 20, "Feeds: top 25") is two exporter LABELS, both of
  them fields, and its rows are still MIXED.** `feed` and `owner` ride the four per-source
  counters, so panel 20 is `sum by (feed, owner) (<metric>{job="$job"})` and nothing is derived at
  query time: `label_values(..., feed)` answers, and an alert that means a feed writes that same
  `sum by (feed, owner)` instead of carrying a `label_replace` pair of its own. Neither label is
  computed: `owner` is `SubscriptionSource.Managed` and `feed` is `SubscriptionSource.Feed`
  (`internal/config/config.go:649,654`), which the crawler writes at mint, so every URL of one
  channel shares that channel's row and a curated entry, which normally sets no `feed`, falls back
  to naming itself (`sourceFeed`, `metrics.go:437`). Group by the PAIR, never `by
  (feed)` alone: a curated name equal to some channel's slug would otherwise merge two
  owners into one row.
  Attribution is recorded, not recovered, because no fold over the NAME survives the corpus: one
  trailing strip leaves the collision form `seyedng-3631-1444c8` on its post rather than its
  channel, and a greedy strip mangles any slug ending in a digit run — `channelSlug` keeps digits
  and folds `_` to `-`, and the corpus carries `file-vpn-2`, whose `file-vpn-2-1444c8` would strip
  to `file-vpn` while `file-vpn-2-3631` must strip to `file-vpn-2`. Curated names can wear the
  minted shape too, though the shipped overlay no longer demonstrates it: `kort0881-vless-042`
  and `-041` (salvaged from the retired second instance's list 2026-08-26) would collapse
  onto a `kort0881-vless` row no channel produced, and `goida26-1` is exactly what the mint
  writes for the first postless URL of a channel slugging to `goida26` (`sourceName`,
  `internal/crawl/crawl.go:966-969`) — all five curated names that wore the shape (these
  three plus `kreemchek-26` and `plsn1337-filtered-vless-keys-2`) were removed 2026-09-10 for
  never publishing, so the collision is raised now only by crawler-minted names in
  `config/private.yaml`.
  The rows stay mixed, for a reason `owner` makes legible: the inline
  harvest (`inline`, `crawl.go:1155`) records no channel and neither does a bare-hash name
  (`unattributedNameRe`, `crawl.go:68`), so each falls back to naming itself, yet each is an
  `owner="crawler"` feed standing alone.
  The figure to read here counts BUCKETS, not rows: all four targets are gated on `topk(25, sum
  by (feed, owner) (stable_source_valid_nodes{job="$job"}))`, so the table draws 25 rows out of
  however many `(feed, owner)` pairs reported. Measured on `:3020`, host clock 2026-08-18 00:58
  +0300, 501 reporting sources landed on 110 buckets: 66 crawler feeds and 44 curated names.
  The columns are `feed | owner | Fetched | IP passed | Probe passed | Published`, and the four targets are
  stitched by `filterFieldsByName` → `merge` → `organize` — `labelsToFields` sits ahead of them
  and does nothing here either — NOT by the `joinByField` panels 8, 22 and 21 use: that
  transformation takes a SINGLE key (`byField`) and so cannot join on a pair, whereas `merge` keys
  on every field name the frames share — exactly `feed` and `owner` once the filter has dropped
  `Time`, the one exclusion doing work here, the aggregation having already dropped `__name__`,
  `job` and `instance`. Each column IS its label, so `organize` renames only `Value #A..D` and a
  query copied out of this panel works verbatim.
  The two labels add no series — the same per-source samples carry them — but they
  RE-IDENTIFY every series they touch, so a range crossing the deploy that shipped them shows a
  break. That break was accepted because nothing else consumed the old identities: 0 of 0 alert
  and recording rules citing `stable_source_` (measured 2026-08-18 +0300). Re-run that count
  before any further label change on these four families. For how many sources
  are configured, read `stable_sources_total` — panel 3, top of the same dashboard — rather than
  counting a config file; it is published per cycle, so it trails a config edit by a cycle.
- **The crawler-managed vs hand-curated split is an exporter LABEL over a FIELD, and its
  `Published` column measures ATTRIBUTION, not contribution.** The discriminator is
  `owner="crawler"` / `owner="curated"`, rendered once per source rather than matched per query
  (see the panel 8 / 22 bullet above). Underneath it is
  `SubscriptionSource.Managed` (`internal/config/config.go:649`), whose comment fixes the axis as
  OWNERSHIP rather than provenance: it "marks an entry the crawler minted and may therefore
  prune. Absent means hand-added, so forgetting the field shelters a source instead of exposing
  it." The crawler sets that field on every entry it mints and tests it on every entry it may
  touch, so the label cannot drift from the write rule it reports. Absent-means-sheltered is the
  direction that matters, and the mark is refused on a curated entry by a per-file gate so a
  curated file cannot claim it by accident: Load's pre-merge pass refuses it in config.yaml's own
  list naming the file, `mergeSourcesOverlay` refuses it in
  `sources.yaml`'s entries as it loads them, and `validateSources`
  over the merged list stays as the second gate for any other statement order —
  which is what also covers `config.yaml`.
  So do not read it as "telegram": the inline harvest (`inline`, `crawl.go:1155`) is
  crawler-managed but is harvested raw node URIs rather than a channel, and a bare-hash name
  (`unattributedNameRe`, `crawl.go:68`)
  is managed too — measured on `:9091` 2026-08-16 12:45 +03:00, before the cutover, the managed
  side was 439 names reporting series: 437 channel-attributed, 1 inline and 1 bare hash. Nor is
  it a file boundary: `private.yaml` held 447 entries at 2026-08-16 12:15 +03:00, one of them
  (`commsub`) hand-added, and it lands on the curated side by carrying no `managed:` line.
  Read the funnel across that split and the crawler looks worthless — 439 managed sources against
  45 curated, `valid` 227878 vs 57121, `published` 83 vs 231 (`:9091`, 2026-08-16 12:45 +03:00).
  **That conclusion does not follow**, for the attribution reason the panel 8 / 22 bullet above
  measures — a curated source claims every shared node before any quality judgement, with a
  measured floor of 16 published nodes on this very cycle. Breadth says it from the other side: 29 managed sources
  published
  at least one node against 18 curated ones at the same instant, so the curated lead is volume per
  source, not reach. `tested` inverts one column earlier too (139 managed vs 493 curated), for the
  same reason — it is post-merge, so it is not the probe killing crawler nodes either.
  Therefore these series CANNOT answer "what would we lose without the crawler". They are
  post-attribution by construction, while the question is about nodes NO curated source yields —
  which nothing exported distinguishes from nodes a curated source merely claimed first.
  Answering it needs the counterfactual: a cycle merged with the crawler overlay absent, or a
  per-node record of every source that also yielded each published node. Neither exists today;
  name that gap rather than squeezing an answer out of these numbers.
  Three traps when querying the split. `count by (owner)` over a per-source series — the shape
  panel 21's sources column uses — counts sources that RETURNED A BODY, not sources configured:
  439 + 45 = 484 = `stable_sources_ok`, against `stable_sources_total` 493 (`:9091`, 2026-08-16
  12:45 +03:00), so the 9 fetch failures of that cycle sit on NEITHER side and their ownership is
  unknowable from Prometheus: `fetchSources` warns and `continue`s (`checker.go:735-736`), so they
  emit no per-source series and appear in neither table — not dead, not pruned, not dropped from
  config, and the next cycle may fetch them fine.
  A label VALUE with no series reads EMPTY, not 0, and `owner` is where that bites: a
  deployment with no managed entry loaded — a fresh `./config` before the crawler's first
  `private.yaml` write, or a preprocessor deployed without `tg-sub-crawler` beside it —
  makes `{owner="crawler"}` match nothing, so panel 8 renders "No data" from all four of
  its targets rather than rows of zeros, and panel 21's crawler row goes missing instead of
  reading 0. Stopping the crawler is NOT that case: `private.yaml` stays on disk and every
  entry in it keeps reporting `owner="crawler"`, so the managed side reads stale, not empty.
  The measured case was the second instance: 52 hand-curated sources, no `private.yaml` and
  no crawler writing into its directory, panel 8 "No data" on all four targets for its whole
  life (retired 2026-08-26).
  And never divide the two columns into a survival rate: `IP passed` is counted per source
  BEFORE `Merge` and double-counts a node two sources both yield, whereas `Published` is
  post-attribution. Panel 21 (`Source ownership`) sits full-width after the feed table and
  before the two per-name tables. It renders as a table because its five numeric columns
  spanned 45 to 263500 at that instant and a shared axis would flatten `Published` to zero.
  It quotes no digits of its own, aggregates `sum by (owner)` over one target per column
  (`count by (owner)` for sources), and uses the same four stage labels as panels 8, 22 and 20.
- `flake.nix` output `nixosModules.monitoring` (`deploy/monitoring.nix`) adds
  the `sub-preprocessor` Prometheus scrape job and the Grafana dashboard
  provider (`deploy/grafana/sub-preprocessor.json`). It assumes the host
  already owns Prometheus, Grafana, and the datasource they use; the dashboard
  itself picks that datasource through a template variable, so no fixed uid is
  needed here. `nixosModules.default` is the separate systemd-service module —
  leave it.
- **Every IP-stage drop reason is emitted every cycle, so a zero is an answer on four of the
  seven.** `writeSources` builds a FIXED seven-entry table per source, never reading `filters:`
  (`internal/metrics/metrics.go:412-428`, reason names at :364): `dns` (nothing resolved), `ipv6`
  (a non-IPv4 literal, unlooked-up), `geo` (country policy), `asn` (ASN deny-patterns), `cidr`
  (outside the allow-list), `geoblock` (host in the geoblock store), `unsupported`. A zero on the
  middle three is ambiguous — no filter, nothing to exclude, or broken — and each gate differs:
  `geo` a `country` entry with non-empty `exclude_*` (`internal/preprocess/filters.go:44-47`
  no-ops on the worker's full allow set) or an `asn` entry whose ASN-resolved country the policy
  rejects, `asn` that same asn entry's `deny_patterns` (`internal/config/config.go:282`, copied
  only under `case FilterASN` at :385-390), `cidr` a `cidr` entry (`:391-395`). The other four
  ignore `filters:` —
  `geoblock` the separate `geoblock:` block (`internal/preprocess/processor.go:822-824`), `ipv6`
  and `dns` to `resolveNode` in `processNode` (`:829`, `:833`), `unsupported` the parser — so
  their zero is real. Seven holds for the current build only: `ipv6` joined the table in `1638523`
  (2026-07-29) and `cidr` in `82e8ef3` (2026-08-09), so a range reaching back past either plots
  fewer series, and an absence there is not a zero. Worker cycles only, and now that is everything the
  IP-stage chain runs for: every `stable_source_*` series comes out of the cycle report
  (`internal/metrics/metrics.go:144`), so a cycle that never completes — cancelled at shutdown,
  or still in flight — contributes no sample at all, not a zero.
- **The through-node drops panel (panel 7, `Filter drops & trust`) has three
  states, not two — and the batch breaker is a fourth that the drop series cannot show: it
  reads on its own family, `stable_filter_trusted{filter}`, which panel 7 draws per gate as
  a "verdict trusted" line.** `apiFilter.apply` and `bandwidthFilter.apply` each
  assign a full `Dropped` map on the completing path: `{blocked, unreachable}` for
  API gates, plus `unverified` for strict DeepL; bandwidth uses `{slow, unreachable}`.
  Every key is present even at zero. DeepL's tripped breaker preserves actual drops;
  `trusted=0` there means persistence is suppressed, not that nodes were accepted.
  Disabled or cancelled non-strict checks keep an empty drop map. `writeFilters`
  iterates only present keys, so an inert gate writes no
  drop series though its `filter_in`/`filter_kept` still land. Third: a gate dropped from
  `filters:` adds nothing, yet its old rows stop rather than vanish, so a long range still draws
  lines ending at that sample. The bottom legend uses `lastNotNull`, so it retains the last
  available sample in the selected range; inspect the line ending rather than treating that
  legend value as a current reading. Missing samples remain gaps, not zeros.
  The breaker state is carried separately by `FilterReport.State`: `FilterRan`
  renders `stable_filter_trusted{filter="..."}=1`, `FilterTripped` renders 0,
  and an absent gate has no trust sample. Non-strict gates spare a tripped batch
  and emit present zero drops. DeepL still drops failed entries; its zero trust
  means host-store persistence was suppressed, not that all entries passed.
  Panel 7 draws trust on the right axis. Logs report strict drops separately
  from the non-strict "keeping all survivors" warning. Cancelled or empty final
  cycles do not publish, so neither their new drop counts nor trust replace
  the previous published-cycle samples. Coverage is a third
  axis, on panel 6 (`Filter coverage`): `stable_filter_{verified,unverified}_nodes` renders one line per gate beside
  in/kept, so a gate that ran and verified nothing reads `verified 0` while an absent/cancelled
  gate and the bandwidth filter draw no coverage line at all. What IS
  distinguishable on the drop series themselves: a gate that genuinely ran (drop series
  present, in/kept landing) against one that never reached the chain (no report at all — no
  filter configured, zero survivors entering egress, or the no-retention prober's `ParseProxies`
  skip), because the never-ran case also has no `filter_in`/`filter_kept` sample to anchor a
  reading.
- **The dead cache turns one condemnation into several cycles of missing funnel.** A node
  answering no round folds to `Successes: 0`, and `recordDead` blocks exactly that — a
  zero-success RESULT-MAP entry, whether every URL-test round failed through the tunnel or
  the reachability pre-check condemned the endpoint: both are liveness verdicts
  (`internal/stable/checker.go:845-851`, the write loop at :876-911) — keyed by the
  endpoint's `server:port` AND the address the IP stage resolved for it that cycle
  (a hostname re-pointed to a new address is a new server, not the old one's corpse;
  `deadKey`, `internal/stable/deadset.go:16-19`); `filterDead` skips it for the TTL
  (`checker.go:828-836`). A probed entry the result map never names is blocked ONLY when
  the cycle's prober carries no refusal account: the absence-means-death rule survives
  exactly there, and deliberately — nothing obliges a Prober implementation to name every
  label (`recordDead`'s doc, `checker.go:863-866`;
  `TestCheckerDeadCacheRecordsZeroSuccessAndAbsent`, `checker_test.go:393`). Under the
  account the same miss is an attributed refusal (the next bullet) and is never written:
  no URL-test round was spent on it, so caching it saves nothing, it carries no liveness
  signal, a `server:port` entry would shadow a working sibling `Merge` admits on the same
  key for the whole jittered TTL — the ssr-relabel regression's exact shape,
  `scheme_contract_test.go` — and a mihomo bump that adds the scheme case or cipher would
  find the line skipped past the bump. Re-judged every cycle instead, the class stays
  attributable until the moment mihomo can dial it (`checker.go:852-861`). The write is
  withheld for exactly one reason: `PrecheckState == PrecheckTripped`, i.e. the pre-check
  discarded its OWN verdict, which is the "our egress is down, not their servers" case
  (`checker.go:887-893`). It is deliberately NOT guarded by a share of the nodes that
  failed. That guard shipped on 2026-09-05 and misfired on all 39 cycles that followed:
  this corpus is structurally 96-99.7% zero-success even on a provably healthy egress
  (234-963 nodes of ~66k pass any round), while `precheckBreakerPercent`'s 95% line was
  measured against the ENDPOINT-level TCP-refusal share (~58.9% healthy). Because the
  DeadSet is in-memory, the deploy restart emptied it and the misfire kept it empty, so
  `stable_dead_skipped_nodes` read 0 for two days and the probe phase carried the whole
  ~66k pool instead of ~15k. The two quantities are not interchangeable, and this is what
  that cost. The shipped example sets
  `deadcache.ttl: 3h` against a 1h `subscriptions.interval` (`config/config-example.yaml:173` and
  `:231`; the retired second instance shipped that same pair), and `jitteredTTL` stretches
  it by a uniform [1, 1.5)
  so the graveyard does not expire as one batch (`internal/stable/deadset.go:69-74`): [3h, 4.5h),
  three to four cycles. Stages (`internal/stable/select.go:22-52`): `passed` = a round answered,
  `connect` = no tunnel, `fetch` = tunnel up, GET failed, `condemned` = the pre-check refused the
  server. `unknown` no longer absorbs converter and adapter refusals: `probeStages` walks
  the PROBED ENTRIES against the result map (`checker.go:458-477`) and, when the refusal
  account is present, SKIPS every miss the account claims — such a label never indexes as
  a stage at all, it indexes in the next bullet's family. A nonzero `stage="unknown"`
  survives in exactly two shapes: a prober WITHOUT the account leaves each unnamed label
  reading as the zero `ProbeStage` (`select.go:20-22`), and a named result whose folded
  stage is the zero value — a rounds-0 fold of a live proxy — still lands there
  (`prober_test.go:652-656`). The pre-check runs BEFORE that parse, so a line it condemns
  is never parsed and reads `condemned` even when mihomo would also have refused it — the
  verdict is about the endpoint, which the raw mapping carries in full, and that ordering
  is all the two classes share: the condemned line is a liveness verdict and is
  dead-cached, the refused mapping is neither.
- **The probed nodes no URL test could be built for are their own family, absent-gated on
  the trace's pattern.** `stable_probe_refused_nodes{reason="unconvertible"|"unparsable"}`
  (`writeRefusals`, `internal/metrics/metrics.go:298-305`) counts precisely the result-map
  misses the stage family above refuses to index. `unconvertible` = the node's line never
  became a mapping: mihomo's `convert.ConvertsV2Ray` has no case for its scheme —
  `wireguard`/`wg` 32 lines, `ssh` 10, `amneziawg` and `vmvless` 1 each in the measured
  corpus — or its shape failed the decode; `unparsable` = the converter DID emit a mapping
  and `adapter.ParseProxy` refused it: an unknown ss cipher, an invalid UUID, a structure
  field out of range (`RefusalReport`'s doc, `internal/stable/report.go:238-264`). The
  split is recorded, not guessed: `parseLive` files each refused mapping's label under the
  same mapping-name derivation the result map would have folded under
  (`internal/stable/prober.go:432-452`, `recordParseRefusal` at :455-462), and the checker
  attributes every miss by whether the set holds it (`attributeRefusals`,
  `checker.go:432-452`). Rendering is gated like the trace's: only a cycle whose probe
  ACCOUNTED its parse renders the family — production's `Probe` does on every successful
  cycle — and then BOTH reasons render, zeros included, because "the converter mapped
  every probed node" is an answer (`writeRefusals`'s doc, `metrics.go:286-292`;
  `TestMetricsRefusalStatesRenderApart`, `internal/metrics/metrics_test.go:500`). Stage
  counts plus refusal counts then sum to `stable_probed_nodes` (`report.go:19-25`;
  `metrics.go:280-288`). No sample at all means the prober has no account or its `Probe`
  failed before the parse ran, and those cycles' misses index as `stage="unknown"`
  instead: absent is NOT "nothing was refused" (`report.go:222-228`). What an operator
  should conclude from each reason: neither is a probe outcome and neither is a death
  sentence — no URL round was spent, a parse-refused node that passed the TCP pre-check
  had its endpoint judged ALIVE, and both classes are VERSION-SENSITIVE, so read a spike
  against a mihomo bump (the same line becomes a probed node the cycle the converter
  learns its scheme or cipher) and a steady value as the corpus's standing share of lines
  this worker's mihomo cannot dial — all four claims are in the `RefusalReport` doc cited
  above and in the family's HELP text (`metrics.go:302-303`). The family has drawn on panel 34
  (`Probe refusals`, the Probe row) since 2026-09-14; before that it was read by
  query alone. Its neighbours split the same probed set: panel 18 (`Probe outcomes`)
  reads `stable_probe_outcome_nodes` and panel 5 (`Pipeline funnel`) draws
  `stable_dead_skipped_nodes`, so stages plus refusals closing on `stable_probed_nodes` is
  something the two panels can now be read against each other for.
- **The breaker trips on a share of what the pre-check JUDGED, over a floor — and a total
  refusal trips at any sample size.** `filterReachable` (`internal/stable/prober.go:647`) dials
  each distinct `server:port` the payload NAMES — parsable or not, since the parse comes
  after — and a position whose adapter would reach its server over UDP — hysteria2, tuic, mieru,
  vless xhttp-over-QUIC — is not dialled at all (`dialsServerOverTCP`, `prober.go:588`), which
  is why these counts are endpoints (see above). The percentage arm needs both halves to hold:
  at least 100 judged endpoints, at least 95% of them refused (`precheckBreakerMin` at :528,
  `precheckBreakerPercent` at :524, the decided call at :701); the total-refusal arm fires on
  one refused endpoint as surely as on ten thousand (`breakerTrips`, :539-542, shared with
  the through-node gates; the dead-cache write does NOT use it — see the dead-cache bullet
  above for why a node-level share cannot carry this line). Judged is dialled minus
  unresolved: an unresolvable name is judged by nobody, so no resolver outage can fire the
  breaker, and every verdict but `verdictRefused` falls through to `live` (the loop at
  :716-724).
- **Two counters render BEFORE the cycle report exists, and they are all a no-data page has.**
  `writeMetrics` emits `stable_cycles_total` and `stable_cycle_failures_total`
  (`internal/metrics/metrics.go:109`, :110) BEFORE returning on a nil `m.last` (:112), so a worker
  yet to publish exports those two alone — the cold-start twin of the abort case above, and every
  other panel's no-data state. `stable_last_success_timestamp_seconds` (:135) reads `m.lastAt`,
  which only `Observe` sets (:76; `ObserveError` moves the counters alone, :82-87), so a no-data
  publish-age tile means restart-before-first-publish, dead scrape or dead worker — only cycles/h
  parts them. `CyclePhases` (`internal/stable/report.go:67`) fixes the phase contents: the
  per-node IP stage (DNS, geo/asn/cidr) inside `fetch`, the through-node filters and the
  cdn-cgi/trace measurement inside `egress`, and payload build, the moved recount, the swap,
  snapshot write and log inside `publish`. That recount re-runs the chain over traced nodes alone
  (`movedCount`, `internal/stable/checker.go:452`), so `stable_trace_moved_nodes` counts how often the GEO tag
  WOULD have been wrong: the trace CORRECTS the chain, it rejects nobody. Two lead-tag rules
  govern the geo bookkeeping beside it. `writeTrace` renders the trace families only for a cycle
  whose egress stage actually ran (`TraceReport.State`, set solely in `applyTrace`,
  `checker.go:658-676`): a gap reads "no trace ran", not the old byte-identical "trace ran and
  nobody answered". And the country gauges are booked by the FIRST rendered `[GEO:xx]` tag:
  `stable_geo_unknown_nodes` counts published nodes whose lead tag is `[GEO:??]`, and a later GEO
  entry resolving the node does not clear it — such a node is absent from
  `stable_kept_country_nodes` as well, because `Annotate` returns the lead tag's country and
  `BuildPayload` writes that into `Survivor.Country` (annotator.go's `tookLead`;
  `internal/stable/select.go:99-131`).
- **Missing data is not a numeric health verdict.** Stat tiles explicitly map null to neutral
  `No data` in the theme's text colour, with `noValue` carrying the same short text. Their
  existing numeric thresholds remain unchanged: zero is still a real measured value and
  is not mapped to missing. Panel 12 retains the `continuous-BlPu` country-count palette;
  its colours encode relative counts, not health.
- **The speed ladder is fixed, and only its average survives a cycle that measured nothing.**
  `speedBuckets` is nine bounds, 5 to 500 Mbps (`internal/metrics/metrics.go:30`), so a quantile
  at the top bound means faster than 500, not a plateau. One of them, 15, exists because the
  shipped `min_mbps` is 15 since 2026-09-18 (30 carried that role from 2026-09-14 and stays a
  bound): a gate has to be a bucket EDGE or the panel interpolates across the
  one boundary an operator asks about, and `TestSpeedBucketsCoverShippedGates` fails the build
  when a config moves the floor off the ladder — the same contract `latencyBuckets` carries for
  `check.max_avg_ms`. `keptSpeeds` skips a zero Mbps
  (`internal/stable/checker.go:371`), so an unmeasured cycle passes an empty slice and
  `writeHistogram` still emits a zero `_sum` and `_count` (`internal/metrics/metrics.go:139`,
  :482-483): the avg target's `clamp_min(...,1)` evaluates 0/1 into a FLAT ZERO, while p50/p90 go
  NaN over all-zero buckets and the guarded max (:142) vanishes. `stable_kept_speed_min_mbps` is
  exported (:141) and since the 2026-09 round has its own tile — panel 26, `Minimum speed` —
  whose no-data means nothing was measured that cycle, exactly like the max line;
  the raw `stable_kept_speed_mbps_bucket{le="5"}` histogram line itself stays unplotted, the tile
  answering the floor question directly. `keptLatencies` keeps every survivor
  (`internal/stable/checker.go:384`), so `stable_kept_latency_ms_count` always equals
  `stable_kept_nodes` and that panel has no such trap; its min twin sits in panel 27,
  `Minimum latency`, where no-data means no published nodes yet rather than a missing
  measurement.
- **A source you cannot find in a top-25 table is under the cutoff, and a feed's `IP passed` is an
  upper bound.** On the 2026-08-18 +0300 reading above (110 buckets, 25 drawn), 85 buckets went
  undrawn. Skew, not fan-out, decides placement — individually small URLs place no per-URL row
  yet rank high summed. Summing `IP passed` over a feed's own URLs double-counts every node several
  carry: the inflation above applies WITHIN a feed too. `Published` does not, `Merge`
  giving each node exactly one `<source>-NNN` label (`internal/stable/merge.go:88-97`) and
  `countSourceStages` crediting one source per published node (`internal/stable/checker.go:625`),
  so `sum(stable_source_published_nodes)` equals `stable_kept_nodes` unless `countSourceStages`
  logged unattributed survivors (`checker.go:651-654`) — the one way it can undercount. `Published` 0
  beside a large `IP passed` says only that nothing reached the payload under that name: dedupe,
  dead-cache skip, probe failure and a gate read alike.
- **One deployment, one scrape JOB — a second DEPLOYMENT gets its OWN job, never a second target
  in the first; the crawler sidecar is the one sanctioned second target.** `deploy/monitoring.nix`
  scrapes `sub-preprocessor` at `127.0.0.1:9091` under that `job_name` and adds the crawler's own
  listener as a second target, `127.0.0.1:9092` (`CRAWL_HTTP`, published by `docker-compose.yaml`);
  the second instance's job was removed with it on 2026-08-26. The crawler target is safe BECAUSE
  it shares the job: its surface renders a disjoint family (`stable_crawl_*` only — no
  `stable_cycles_total` of its own), so nothing double-counts and it could never be selected under
  a job of its own. The mechanism outlives the count, because the dashboard's Instance picker is
  `label_values(stable_cycles_total, job)` and every panel expression is scoped `{job="$job"}`
  — two targets sharing a job are unselectable AND silently summed into one funnel, which is
  exactly why a second deployment may never share the first's job. So the picker stays (it
  enumerates one value today, which is valid) and two consequences still bind any dashboard edit:
  a panel added later MUST carry that selector, and a panel description MUST NOT name a config
  file as the authority for what ran — which filters exist depends on which deployment `$job`
  selects.
- **The topic phase's five counters are label-less lifetime int64s with no dashboard panel, and
  they are readable where nothing scrapes.** Rendered by `internal/metrics`' exposition helpers
  and served by the CRAWLER process — not the preprocessor listener described above — at
  `GET /metrics` on the optional `CRAWL_HTTP` trigger listener; a deployment without `CRAWL_HTTP`
  reads the same five numbers off the per-cycle structured log line that every cycle which crawls
  emits (`reportTopics`). The topic family is drawn by panels 35 and 36
  (row `Crawler: Telegram`, added 2026-09-14): 35 stacks pages/live/discovered per hour, 36 the
  two empty-read counters, which are pure cost. Semantics:
  `stable_crawl_topic_pages_total` counts successful topic embed fetches (the denominator);
  `stable_crawl_topic_live_total` those yielding at least one live subscription (the numerator);
  `stable_crawl_topic_empty_total` embed pages that answered with a reachable body but zero
  message wraps — a gone/private topic or an embed markup change;
  `stable_crawl_topic_discovered_total` same-group carve-out edges admitted into the crawl queue;
  `stable_crawl_group_empty_total` bare discovered groups whose `/s/` listing was reached and
  empty with no topic hint available — the counted dead end, which since the topic ladder is
  also where a sweep is triggered rather than the end of the story. Read the first three with
  that in mind: a ladder sweep adds up to 40 fetches to `pages` and, for a group whose window
  holds nothing, up to 40 to `empty` in ONE cycle, so the empty/pages ratio is no longer a
  pure embed-markup health signal on cycles that swept. The sweeps themselves are visible only
  in the log (`topic ladder swept a group with no listing`, with `probed`/`alive`/`seeded`, at
  warn when it seeded nothing); no counter separates ladder probes from ordinary topic reads,
  which is the family's known gap.
- **One automated alarm and one operator check ship with the topic counters; both are fleet-shaped,
  never per-topic.** (1) The empty ratio pinned near 1 while fetches keep rising ⇒ the embed markup
  changed and every topic read is coming back silently empty — fired as a warn from the same per-cycle
  log line once at least five topic pages were fetched in a cycle with zero live yields, the same
  fleet-shaped warn `reportCursors` uses for lost listing cursors. (2) `stable_crawl_topic_discovered_total`
  stuck near zero over days ⇒ the same-group carve-out is misfiring and intra-forum recursion is
  effectively dead — operator guidance rather than an automated alarm: nothing fires on it, so check
  that before concluding the forums themselves dried up.
- **The GitHub discovery phase's nine counters plus the shared withdrawal counter share the topic family's label-less lifetime shape,
  and they sit in the `Crawler: GitHub` row (row panel 28, retitled 2026-09-14 when the Telegram
  row joined it) holding panels 29-33, every target an `increase(...,[1h])` over the lifetime counter,
  because a raw cumulative read would only climb.** Rendered by the same `writeCrawl`
  (`internal/metrics/crawl.go`) on the same `GET /metrics`, they answer only where that endpoint is
  scraped under the selected `$job`. The shipped compose provides both halves: `tg-sub-crawler`
  runs with `CRAWL_HTTP=:9092` and `docker-compose.yaml` publishes that listener loopback-only
  (`127.0.0.1:9092:9092`); `deploy/monitoring.nix` scrapes it as a second target of the
  `sub-preprocessor` job (disjoint family — see the scrape-job bullet above), so the Crawler
  row reads data on that deployment. A deployment that omits either half — no `CRAWL_HTTP`,
  or a scrape job without the crawler target — shows No data on these tiles while the counters
  move regardless. Semantics, down the pipeline: `stable_crawl_github_searches_total` counts
  search API calls the phase spent, code and repo grids alike — the spend the per-cycle
  `GITHUB_SEARCH_*` caps bound; `stable_crawl_github_repos_total` counts the repositories those
  searches admitted and treed, `stable_crawl_github_skipped_total` the ones the
  freshness/archived/fork gates refused before any tree call, so `repos/(repos+skipped)` is the
  admission share of the searched population and a skipped-heavy pair means the queries surface
  stale or archived repositories, not that discovery failed (panel 31);
  `stable_crawl_github_probed_total` candidate file bodies fetched, `stable_crawl_github_live_files_total`
  the subset that carried nodes and `stable_crawl_github_accepted_total` the subset that cleared the
  marginality gate and reached the mint — `live_files/probed` is candidate-filter precision,
  `accepted/live_files` is marginality, and the probed-to-accepted taper is what panel 29 draws
  (accepted pinned at zero under a climbing live_files means the novelty floor sits above what the
  files add); `stable_crawl_github_novel_endpoints_total` counts distinct endpoints the accepted
  files added beyond the census — the phase's yield, `novel_endpoints/accepted` the mean novelty per
  accepted file (panel 30). The last two are the health pair (panel 32):
  `stable_crawl_github_rate_sleeps_total` counts rate-limit sleeps — the signal that the per-cycle
  caps sit above the token's limits, so a rise means lowering
  `GITHUB_SEARCH_CODE`/`GITHUB_SEARCH_REPO`, not that the phase is broken — and
  `stable_crawl_github_errors_total` counts every failure inside the phase — search/metadata/tree
  API errors, transport errors, and per-candidate probe failures alike: a
  `raw.githubusercontent.com` 404 for a file that vanished between the tree listing and the fetch,
  or a body over the subscription size cap (10 MiB), raises it with no token or network fault.
  Read it as a rate: a low steady value is candidate churn, a step change is the token, the
  network, or a GitHub outage. The last is the withdrawal counter (panel 33):
  `stable_crawl_sources_withdrawn_total` remains the historical committed probation-withdrawal
  counter. It is not renamed or reinterpreted as the current reserve population. Panel 33
  keeps its rate query; use the lifecycle gauges below for present state. Old exclusive
  published-node attribution is not evidence that a source contributes no useful connections.

## Source reserve and shared evidence

The **Source reserve and shared evidence** dashboard section separates crawler durability
from worker evaluation. Select the crawler's scrape job with **Crawler**; the existing
**Instance** selector still controls worker panels. Keep both metrics listeners private.

- `stable_crawl_source_lifecycle_sources{state="active|reserved|trial"}` counts managed
  URL sources from one atomic snapshot of durably loaded or committed lifecycle state.
  `stable_crawl_source_transitions_pending` overlaps those states: a pending transition
  does not create a fourth source. Proposals in dirty memory and failed loads publish
  nothing; they do not replace the last durable snapshot with zeros.
- `stable_crawl_source_state_timestamp_seconds` records when that durable state was
  observed. Panel 42 plots its age, so a retained snapshot does not look freshly observed.
  These gauges contain no source identity, URL, HWID or generation labels. Before any
  durable observation they are absent, not zero. Replaying a snapshot replaces the same
  counts; observation does not increment the historical withdrawal counter.
- `stable_source_shared_useful_nodes{source,feed,owner}` gives each source credit for
  useful connections it supplied, including shared connections. **Do not sum this as unique
  output nodes.** Panel 44 shows individual source series. The existing exclusive
  `Fetched / IP passed / Probe passed / Published` funnels and their queries are unchanged.
- `stable_source_evidence_complete{source,feed,owner}` is 1 only when all descriptors
  represented by the label tuple have complete evidence. A useful source can still have
  completeness 0. `stable_source_outcome_state{source,feed,owner,state="unknown|useful|zero"}`
  exports three one-hot rows per tuple; panel 46 draws only the row equal to 1. Unknown
  must not be read as zero usefulness. Label-tuple collisions aggregate usefulness,
  require completeness from every descriptor and prefer useful over unknown over zero.
- `stable_source_outcome_completed_timestamp_seconds` dates the worker evaluation, not
  the crawler observation or the last published payload. Panel 43 shows its age;
  `stable_last_success_timestamp_seconds` retains its existing meaning. All worker outcome
  gauges are absent while the outcome holder is invalid or uninitialized.

The new panels leave missing data as **No data**, never fill it with zero, and do not
connect gaps. Read state and completeness alongside evaluation age; an old useful result
is not evidence of a fresh evaluation.

## Visual conventions

- Panel descriptions explain last-published-cycle context, missing values, retained legend
  samples and rolling-hour crawler counts. Table headers name the four stages; table
  descriptions explain ranking. Short titles avoid clipping on mobile.
- Source tables use full-width rows, medium-height cells, wrapped headers, pagination and
  110px numeric columns. Source/feed identifiers remain verbatim in flexible, wrapped,
  inspectable text columns. On narrow screens, scroll horizontally to reach all columns;
  do not shrink six columns into the viewport. The default sort is descending `IP passed`.
- Dense filter charts have full-width, taller panels and wrapping list legends below plots.
  Their legends show the last non-null sample in the selected range, not necessarily now.
  In `Filter coverage`, each configured filter's in/kept pair shares one fixed colour,
  with dashed input and solid kept lines; verified/unverified lines do not share these
  overrides. New filter names need matching display overrides, not new targets. The
  colours taken so far: bandwidth `#E0B400`, chatgpt `#73BF69`, claude `#FF9830`,
  deepl `#F2495C`, gemini `#5794F2`, tidal `#B877D9`.
- Time-series strokes are 2px, with light fill on unstacked line charts. Composition
  stacks and all units, queries, numeric thresholds and stat reductions are unchanged.
  Stat labels use 16px text and values 32px; missing values use neutral `No data`.

**Editing the dashboard** — source of truth is `deploy/grafana/sub-preprocessor.json`
(provisioned `editable: false`; validate with `jq`, ideally render against a throwaway
Grafana+Prometheus first):

```bash
# here:
$EDITOR deploy/grafana/sub-preprocessor.json && git commit -am '...' && git push
# in the nixos repo (server imports inputs.sub-preprocessor.nixosModules.monitoring):
nix flake update sub-preprocessor && make switch
```
