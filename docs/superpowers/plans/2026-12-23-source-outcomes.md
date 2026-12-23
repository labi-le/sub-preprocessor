# Source outcomes implementation plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Report exact shared source usefulness independently of stable-subscription publication, with enough evidence for the crawler to reserve sources safely.

**Architecture:** Preserve endpoint-first merge selection and exclusive publication metrics. Carry decoding and per-node verification evidence through preprocessing, exact-connection membership and every enabled worker gate, then publish one immutable versioned snapshot on the metrics listener. The reserve implementation consumes `internal/sourceoutcome`, never exclusive publication counts.

**Tech Stack:** Go, existing subscription parsers, standard-library JSON and HTTP, existing worker and metrics infrastructure. No new dependency.

**Spec:** `docs/superpowers/specs/2026-12-23-source-reserve-design.md` (approved agreement; its status heading has not been updated).

## Global constraints

- Plan only until the user approves both implementation plans. No product edits, gates, formatters, deployment or Git mutations during planning.
- The parent owns review, verification, compile gates, measurements and deployment. Implementation workers write their assigned code/tests and hand off; they do not run gates or commit.
- Keep endpoint-level first-source-wins output selection, one probe per selected connection and one emitted node. Do not increase probes to test endpoint competitors.
- Missing evidence never advances a failure streak. Published does not mean verified. A trusted refusal can finish a negative verdict without later checks; usefulness requires every enabled gate to pass.
- Preserve existing exclusive published-node metrics and last-success timestamp. Shared counts need not sum to output size.
- Preserve hand-added, curated and inline ownership. This producer reports them but never moves or deletes a source.
- Keep definitive URL deaths separate from reserve. No reserve transition writes a dead stamp.
- No credential-bearing URI, body, connection identity or policy material in metric labels or new logs.
- Use targeted package/caller tests and the project compile gate through `nix-shell`. Mutations run only in a temporary archive export, never in the live worktree.
- No filter relaxation, fabricated passes, blanket dead-cache clearing or promise to recover a historical node count.

## Review focus

1. A non-strict filter publishes an unverified response, or a missing capability skips a configured gate: source remains Unknown, not Useful. Owned by task 6, `TestFilterEvidenceUnverifiedDisabledAndMissingCapability`.
2. Two exact raw connections resolve to different selected IPs, or one source's ASN lookup failed before an otherwise passing node: no verdict transfers across that uncertainty. Owned by tasks 3 and 4, `TestPreprocessEvidenceSelectedIPVerification` and `TestMergeMembershipDifferentResolvedIP`.
3. Xray conversion retains a valid node while dropping unsupported/truncated input, or plain input mixes links with junk: a pass may establish Useful, but all-fail cannot establish Zero. Owned by tasks 2 and 7, `TestDecodeEvidencePartialAndTruncated` and `TestSourceOutcomePositiveDominatesUnknown`.
4. A reload happens between cycle completion and snapshot storage, or a processor-only reload leaves the prior policy report available: no current endpoint may expose the superseded report. Owned by task 8, `TestOutcomeReloadPublicationRace` and `TestOutcomeProcessorReloadInvalidates`.
5. A reserve trial restores the same descriptor while an earlier evaluation is finishing: completion time alone must not authorize its transition. Owned by tasks 1 and 7, `TestSnapshotRequiresStartedAt` and `TestOutcomeTimesBracketCapturedSpec`; the reserve plan owns the admission-fence consumer test.

---

## Canonical interfaces and semantics

### Shared JSON contract

Create `internal/sourceoutcome/sourceoutcome.go`, `decode.go` and `identity.go`. The shared package may import `internal/config` for the descriptor but must not import stable, metrics or crawl.

```go
const SchemaVersion = 1
const MaxSnapshotBytes = 16 << 20

type State string
const (
    Unknown State = "unknown"
    Useful State = "useful"
    Zero State = "zero"
)
type SourceOutcome struct {
    SourceID string `json:"source_id"`
    Name string `json:"name"`
    Feed string `json:"feed"`
    Managed bool `json:"managed"`
    UsefulNodes int `json:"useful_nodes"`
    Complete bool `json:"complete"`
    State State `json:"state"`
}
type Snapshot struct {
    SchemaVersion int `json:"schema_version"`
    Generation string `json:"generation"`
    ConfigGeneration string `json:"config_generation"`
    StartedAt time.Time `json:"started_at"`
    CompletedAt time.Time `json:"completed_at"`
    Complete bool `json:"complete"`
    SourceCount int `json:"source_count"`
    Sources []SourceOutcome `json:"sources"`
}
func SourceID(src config.SubscriptionSource) string
func Validate(s *Snapshot) error
func Decode(r io.Reader) (*Snapshot, error)
```

`SourceID` is lowercase hexadecimal SHA-256 over domain `source-outcome/source/v1`, then length-prefixed UTF-8 Name, URL, Body, Feed and HWID in that order, then one byte for Managed. Prefix each string with its unsigned 64-bit big-endian byte length. Include both URL and Body even when one is unused. Do not trim, case-fold or canonicalize descriptor values. This is an opaque equality identifier, not an authorization token.

Every JSON field above is required, even empty feed or false booleans. `Decode` enforces a 16 MiB total document ceiling, rejects duplicate keys at every object level, unknown fields, null fields, absent fields, invalid field types, trailing documents and truncated input. Presence checking occurs at the wire boundary before conversion to the value types; ordinary zero-valued booleans cannot establish field presence. `Validate` checks version 1, nonempty generations, nonzero UTC-normalizable timestamps with StartedAt <= CompletedAt, snapshot Complete=true, nonnegative SourceCount equal to len(Sources), non-null source array, unique 64-character lowercase hex SourceIDs, nonempty names and nonnegative counts. Useful requires UsefulNodes>0; Zero requires UsefulNodes=0 and Complete=true; Unknown requires UsefulNodes=0 and Complete=false. Useful may have Complete=false because another node is unknown. Duplicate complete descriptors are coalesced into one row; SourceCount counts distinct descriptor identities, not redundant config entries.

Snapshot Complete means the evaluation reached its completion boundary and contains every distinct configured source, including failures. It does not assert every source is conclusive. Row Complete means decoding and all relevant node verdicts are conclusive. No missing row is ever implied Zero.

Generation is `<process-epoch>:<evaluation-sequence>`, with a 128-bit random process epoch encoded as lowercase hex and a positive decimal monotonically increasing evaluation sequence. ConfigGeneration is `<process-epoch>:<policy-revision>` with its own positive sequence. Both are opaque strings to consumers; do not sort them lexically or infer time from them. Controller obtains entropy before constructing the worker and returns startup errors through Apply; direct NewChecker callers use the same internal allocator and fail closed with a panic on unavailable operating-system entropy, never a constant fallback. Restart never restores outcomes from the public subscription snapshot.

`StartedAt` is captured when RunOnce acquires its immutable spec; `CompletedAt` is captured after all evidence is folded and the final cancellation gate passes. Trial consumers require StartedAt >= the persisted YAML-admission-applied timestamp. They also check exact SourceID, freshness, policy generation and previously consumed Generation. Those transition rules belong to the reserve plan.

### Subscription and preprocessing evidence

Add in `internal/subscription/evidence.go`:

```go
type DecodeState uint8
const (
    DecodeInvalid DecodeState = iota
    DecodeComplete
    DecodeEmpty
    DecodeIncomplete
)
type DecodeEvidence struct { State DecodeState; Unknown int }
func NormalizeWithEvidence(body []byte) ([]byte, DecodeEvidence)
func LoadWithEvidence(ctx context.Context, rawURL fetch.SubscriptionURL, hwid string) ([]byte, DecodeEvidence, error)
func AppendConnectionIdentity(dst []byte, n Node) ([]byte, bool)
```

Existing `Normalize` and `Load` remain supported public operations used outside this worker. Route them through the same normalization core, discarding evidence only for their existing callers; do not add a second decoder or change their established normalized outputs. `LoadWithEvidence` must obtain evidence from the original fetched bytes, not from `Load`'s already-normalized output. Keep the existing request size cap, fetch settings and HWID propagation.

Explicit successful-empty inputs: raw empty/whitespace body; valid base64 that decodes to empty/whitespace; JSON `[]`; recognized Xray config with an explicit empty outbounds array; recognized Xray configs whose outbounds are exclusively explicit non-proxy `direct`, `freedom`, `block` or `blackhole` entries. JSON `{}`, HTML, arbitrary text, corrupt base64/JSON and unsupported-only proxy configurations are Invalid or Incomplete, never Empty. URI lists with nonempty non-URI lines are incomplete, even if some nodes parse. Unsupported or failed outbound conversion and hitting maxJSONOutbounds increment Unknown. Unknown is a lower bound sufficient to prevent Zero, not a new user-visible counter of parser internals.

Add `SourceEvidence` to `internal/preprocess/evidence.go`:

```go
type SourceEvidence struct {
    Decoded bool
    Complete bool
    Empty bool
    ConclusiveRejected int
    Unknown int
}
```

Extend existing `preprocess.Stats` with `Evidence SourceEvidence`; preserve `FilterNodes(ctx, req) ([]NodeResult, Stats, error)` and every legacy metric field. Extend `NodeResult` with `Verified bool`: the selected IP passed every enabled preprocessing filter with complete evidence. This avoids a broad signature migration and lets existing publication callers ignore evidence legitimately. Zero-value evidence is unknown, never an inferred success. Worker test fakes used for positive outcome tests must set evidence explicitly.

`PipelineContext` gains `Evidence *SourceEvidence` and node-local `UnverifiedIPs map[netip.Addr]struct{}` allocated lazily only on uncertainty. Reset that map per node using clear. ASN lookup errors mark that IP unverified even if the legacy filter keeps it. Geolocation with no country for a restrictive country filter marks the IP unverified; a full allow/no-deny no-op needs no lookup. A trusted later rejection may conclude failure despite earlier uncertainty. A surviving node is verified only if its chosen IP is not marked unverified. A source can therefore have one verified useful node while other selected IPs are unknown. DNS failures, host-cache skips and unsupported resolution remain Unknown. Deterministic IPv6 exclusion by configured support policy and completed CIDR/ASN/country rejection are conclusive only when all eliminated addresses were actually judged; a missing lookup cannot be promoted to a trusted rejection. Existing output and Stats drop accounting remain unchanged.

### Exact connection identity and membership

`AppendConnectionIdentity` appends a domain/scheme prefix and unambiguous length-delimited payload fields to dst and returns false without retaining a partial identity on unsupported input. Extract before relabeling. Never emit identity bytes to logs or metrics.

| Parser path | Identity decision |
| --- | --- |
| Existing authority-form vless, trojan, hysteria, hysteria2, hy2, tuic, anytls, http, https, socks5 | Normalized parsed scheme plus the full URI suffix before Node.FragmentIdx. Preserve userinfo, authority, path, raw ordered/repeated query values, unknown options and escaping. Remove only the display fragment for these demonstrated forms. |
| SS SIP002 and legacy SS | Validate via the existing SS parser; retain the full pre-fragment URI payload, including credentials and plugin. Legacy and SIP002 representations may remain unequal. |
| VMess AEAD | Use existing vmessBody/splitVmessAEAD branch and complete authority/path/query before its display fragment; a distinct domain separates it from JSON VMess. |
| VMess base64 JSON | Reuse decodeVmessPayload and existing JSON token helpers. Validate the whole object; append ordered length-delimited key/value token pairs, excluding every top-level decoded key `ps`. Preserve nested ps, duplicate connection keys and all unknown fields. Representation differences may remain unequal. |
| SSR | Reuse decodeSSR/queryList. Include the full six-field head and every ordered key/value pair except all remarks and group pairs. Preserve obfsparam, protoparam, password and unknown options. The existing decoder, not generic fragment removal, defines the naming boundary. |
| mierus | Validated authority path with the entire ordered query, including every port/protocol pair and range. Node.Port is not an identity. |
| Xray/encoded input | Use the emitted normalized link's path above; decoding omissions remain independent source uncertainty. |
| Other syntactically accepted schemes | Return false. Parser acceptance alone does not establish converter support or display-name semantics. No endpoint fallback. |

Aliases, case/escaping variations and query reorderings may conservatively remain distinct. Identity is equality of retained effective parameters, not a heuristic attempt to prove every representation equivalent. Unknown identity cannot receive even its selected entry's useful verdict.

Change `Merge` to `func Merge(bodies []SourceBody) MergeResult`. Add SourceIndex int and Evidence preprocess.SourceEvidence to SourceBody. Add Verified bool to Entry, copied from the selected NodeResult. Define in `internal/stable/membership.go`:

```go
type MembershipEdge struct { EntryIndex, SourceIndex int; Verified bool }
type Membership struct { Edges []MembershipEdge }
type MergeResult struct {
    Entries []Entry
    Membership Membership
    Sources []preprocess.SourceEvidence
}
```

Bodies are retained in configuration order with SourceIndex equal to the original config position, including failed/empty rows. Sources has len(bodies) entries. Keep endpoint lookup as the current lowercased server:port map, but store selected entry index. Retain exact identity once per selected entry in a byte arena and compare subsequent identities using reused scratch; do not allocate identity strings per membership edge. Build edges source-contiguously. Each selected entry remembers last source index and edge index, so duplicate copies in one source combine Verified with OR and count once without a source-wide map. Exact identity AND selected IP must match to add an edge. A differing competitor, unsupported identity, parser loss, placeholder or relabel refusal marks that source incomplete/unknown. Preserve the selected entry and legacy output where identity alone is unsupported. A preprocessing-unknown occurrence must not become verified just because another source has its bytes.

Clear source raw-body references and temporary identity storage before long probes; retain only selected entries, indexed edges and source evidence. The existing checker retention contract still applies. Fold is O(nodes + edges), never a probe or converter call per membership edge.

### Per-gate evidence

Create `internal/stable/evidence.go`:

```go
type ConnectionVerdict uint8
const (
    ConnectionUnknown ConnectionVerdict = iota
    ConnectionPassed
    ConnectionFailed
)
type gateEvidence struct {
    byLabel map[string]int
    verdicts []ConnectionVerdict
    uncertain []bool
}
func newGateEvidence(entries []Entry) *gateEvidence
func (e *gateEvidence) record(label string, verdict ConnectionVerdict)
func (e *gateEvidence) finish() []ConnectionVerdict
```

`record(Unknown)` marks uncertainty; Passed preserves any earlier uncertainty; Failed is terminal and overrides uncertainty because one trusted failed required gate is enough. `finish` yields Passed only for entries with successful probe and every configured filter explicitly recorded Passed, with no uncertainty. Initialize unvisited entries Unknown and track the expected gate count internally; the exact storage can be indexed counters rather than another map. Trace/annotation is not a gate.

Change `NodeFilter.apply` to accept final `evidence *gateEvidence`, keeping its existing two return values. Record before slices narrow. Missing map entry, adapter, capability, disabled configured gate, cancellation, unverified response, parse failure and disbelieved breaker batch record Unknown. A gate omitted from configuration imposes no requirement. `buildNodeFilters` must retain an evidence-only unavailable filter object for a requested but unsupported capability; its apply preserves publication survivors and records Unknown rather than silently losing the requirement. Keep existing warning/report conventions.

For API filters, a present trusted `Verified && Reachable && !Blocked` result is Passed; a present trusted `Verified && Blocked` result is Failed. A present completed unreachable result in a trusted completing batch is Failed; missing results are Unknown. For strict DeepL, unverified drops remain Unknown even though the node was removed. A tripped breaker makes all affected gate evidence Unknown, including strict DeepL's dropped nodes; preserve its existing publication behavior. For bandwidth, a present completed reachable result at or above the configured threshold is Passed; a present completed trusted unreachable/sub-threshold result is Failed. minMbps=0 still requires successful measurement. Existing per-label multi-port folding remains the gate semantics; identity includes the full configured port list. Do not invent an unobserved common successful port across different gates.

Probe evidence comes from present results on a successful, noncancelled probe call. Require a known ProbeStage and attributable binding; Unbound or hostname fallback without boundProber is Unknown (literal IP can be attributed directly). StageUnknown, converter refusal and absent result are Unknown even if legacy SelectSurvivors treats them as drops. Apply the existing Rounds/MaxFail/MaxAvgMs thresholds to conclusive results. PrecheckTripped suppresses publication of the whole outcome snapshot as infrastructure suspicion. Existing negative cache hits remain Unknown because endpoint/IP cache keys do not establish exact-connection/current-policy failure.

### Generation and transport

Add `PolicyKey string` and `ConfigGeneration string` to CheckerSpec. `policyKey(cfg config.Config, resolvedGeminiKey string) string` in `internal/stable/outcome_policy.go` hashes a canonical encoding of effective check parameters, ordered resolved filter specs, effective geoblock/bandwidth settings, denied countries, preprocessing DNS/geo/ASN/CIDR and annotation lookup settings plus resolved key material. Use a copied config with subscription sources, publication-only listener/log/output fields and scheduling interval removed, plus the resolved key. No policy digest input is logged. Include source timeout and fetch timeout. A source-set-only change with the same processor policy retains ConfigGeneration. Every UseFilterer processor swap increments policy revision conservatively; failed controller construction leaves both spec and outcomes untouched. A changed resolved key increments it even when key_file path is unchanged.

Checker owns process epoch, cycle sequence, policy revision and `outcomeMu sync.Mutex`. Reconfigure/UseFilterer and final outcome publication share this mutex. Every accepted spec swap invalidates the currently exposed outcome snapshot, even when only sources changed. Finish checks the captured spec pointer still equals the current pointer while holding outcomeMu; superseded in-flight work may still publish the legacy subscription under existing rules, but must not restore outcomes. Its unused generation is harmless. Source-only updates must not cause a new policy revision merely because Controller reconstructs the prober.

Use a separate optional reporter capability, not the legacy CycleReport:

```go
type OutcomeReporter interface {
    ObserveOutcomes(s *sourceoutcome.Snapshot)
    InvalidateOutcomes()
}
```

Metrics implements it alongside Reporter. Store an immutable outcome frame with the snapshot and its pre-encoded JSON behind one atomic pointer. ObserveOutcomes validates/encodes once before storing; its input and nested slices are transferred immutable, never modified afterward. InvalidateOutcomes clears the pointer. The handler loads one frame once; concurrent reload cannot mix rows or change Content-Length mid-response. A request already holding an old frame may finish; freshness/config/admission checks remain mandatory at the consumer.

`func (m *Metrics) OutcomesHandler() http.Handler` serves only GET `/source-outcomes`, registered by app.startMetrics. Return 503 with no snapshot during warmup/invalidation, 405 with Allow: GET for other methods, otherwise 200 application/json and the complete frame. Set Cache-Control: no-store and exact Content-Length. Reject encoding over MaxSnapshotBytes before publication, leave endpoint unavailable and log only a bounded non-secret error. Use the existing private metrics listener; do not add a public subscription route.

New gauges from the same frame, even before m.last exists:

- `stable_source_shared_useful_nodes{source,feed,owner}`.
- `stable_source_evidence_complete{source,feed,owner}` as 0/1.
- `stable_source_outcome_state{source,feed,owner,state="unknown|useful|zero"}` as three one-hot rows.
- `stable_source_outcome_completed_timestamp_seconds`.

Use existing source/feed/owner label encoding. Do not add generation or source-ID labels. If different full descriptors collide on the same existing label tuple, aggregate useful counts and require all corresponding rows complete; aggregate state is Useful if any useful, Zero only if all zero, otherwise Unknown. JSON rows remain exact-descriptor rows. On invalidation omit all four new families rather than exposing a false zero. Leave old metrics and ObserveError behavior unchanged.

## Execution units and ownership

Every unit below has at most five explicit target files, including tests. No worker may expand its write set without parent approval. Write tests first, then implement through static work without interleaved checks. The parent runs green checks only after a coherent integration phase is complete, as defined below; task-local gate lists contribute to that phase, not permission to check an unfinished unit. Isolated mutation tests after integration prove that the tests reject the specified faults; no parent red run is required between ongoing edits. Never check or commit an intermediate incompatible unit. If a unit needs a library API not already used in these files, its implementer reads current docs before coding.

### Task 1: shared wire contract (contract owner, serial first)

Files: create `internal/sourceoutcome/sourceoutcome.go`, `internal/sourceoutcome/decode.go`, `internal/sourceoutcome/identity.go`, `internal/sourceoutcome/sourceoutcome_test.go`, `internal/sourceoutcome/decode_test.go`.

Produces: exact canonical types, SourceID, Validate and Decode above. Reserve consumer work waits for this task's reviewed interface.

- [ ] Add `TestSourceIdentityFullDescriptor`: independently vary each of Name/URL/Body/Feed/Managed/HWID; every ID changes; identical descriptor stays equal; ambiguous concatenations differ.
- [ ] Add `TestSnapshotDecodeStrict`: absent/null completeness, wrong schema, duplicate keys/IDs, count mismatch, negative counts, invalid states, truncated/trailing JSON and >16 MiB each fail; Useful with Complete=false succeeds.
- [ ] Add `TestSnapshotRequiresStartedAt`: absent/zero StartedAt and StartedAt>CompletedAt fail.
- [ ] Implement the shared contract and exact field encoding. No stable/crawl imports.
- [ ] Parent gate: `nix-shell --run "go test ./internal/sourceoutcome -run '^Test(SourceIdentityFullDescriptor|SnapshotDecodeStrict|SnapshotRequiresStartedAt)$' -count=1"` must PASS.

### Task 2a: decoding evidence (subscription owner, after task 1; parallel with 2b)

Files: create `internal/subscription/evidence.go`, `internal/subscription/evidence_test.go`; modify `internal/subscription/subscription.go`, `internal/subscription/xray.go`, `internal/subscription/load_internal_test.go`.

Produces: NormalizeWithEvidence and LoadWithEvidence; same normalization core for established callers.

- [ ] Add `TestDecodeEvidenceEmptyVsInvalid` using every accepted-empty and invalid form listed above, including fetched 200 empty versus fetch error.
- [ ] Add `TestDecodeEvidencePartialAndTruncated`: valid+unsupported Xray outbounds, unsupported-only, non-URI junk alongside a valid URI and maxJSONOutbounds+1 all prevent complete negative evidence.
- [ ] Add `TestLoadEvidencePreservesHWIDAndFetchError`: original bytes reach evidence decoder, request HWID is unchanged and fetch error cannot yield Empty.
- [ ] Implement decoding evidence without altering accepted legacy output bytes or adding a second network call.
- [ ] Parent gate: targeted tests above plus existing TestNormalize/TestLoad tests in `./internal/subscription`.

### Task 2b: exact identity (identity owner, parallel with 2a)

Files: create `internal/subscription/identity.go`, `internal/subscription/identity_test.go`.

Consumes: existing Node, parser and payload helpers. Produces: AppendConnectionIdentity.

- [ ] Add `TestConnectionIdentityDisplayOnly` covering every supported row in the identity table; only display/provenance changes compare equal.
- [ ] Add `TestConnectionIdentityCredentialsTransportAndUnknownFields`: same endpoint with changed credential, TLS/SNI/path/query/plugin or unknown option compares unequal.
- [ ] Add `TestConnectionIdentityVMessDuplicateAndNestedPS`, `TestConnectionIdentitySSRRepeatedParameters`, `TestConnectionIdentityMieruOrderedPorts` and `TestConnectionIdentityUnsupportedScheme`; pin all special cases in the table.
- [ ] Implement conservative extraction with reusable destination buffers and no downstream adapter construction.
- [ ] Parent gate: `./internal/subscription -run '^TestConnectionIdentity'`; existing stable scheme-contract tests run after caller migration.

### Task 3: preprocessing evidence (preprocess owner, after 2a)

Files: create `internal/preprocess/evidence.go`, `internal/preprocess/evidence_test.go`; modify `internal/preprocess/processor.go`, `internal/preprocess/filters.go`, `internal/preprocess/processor_internal_test.go`.

Consumes: decoding evidence. Produces: Stats.Evidence and NodeResult.Verified, retaining FilterNodes signature.

- [ ] Add `TestPreprocessEvidenceEmptyFetchAndJunk`: Empty returns zero nodes with Decoded/Complete/Empty true and no DNS/probe work; fetch errors and invalid bodies return Unknown evidence.
- [ ] Add `TestPreprocessEvidenceSelectedIPVerification`: ASN error on selected IP prevents Verified; uncertainty on an unselected IP does not erase a verified selected IP; a trusted later rejection can still be conclusive.
- [ ] Add `TestPreprocessEvidenceDNSCacheAndPolicyDrops`: DNS failure/host cache are unknown; completed deterministic policy rejection is conclusive; mixed valid+invalid input preserves partial nodes but not completeness.
- [ ] Change the test loader seam to LoadWithEvidence's signature, migrate the existing internal loader fakes in this file and preserve Stats on errors. Keep legacy stats assertions separate from evidence assertions.
- [ ] Implement evidence collection at the original-byte decoder and each processNode/filter exit. Never infer completeness from Total==0.
- [ ] Parent gate: `./internal/preprocess -run '^Test(PreprocessEvidence|FilterNodes)'` after task 3b.

### Task 3b: preprocessing caller migration (caller owner, serial after 3)

Files: modify `internal/preprocess/pipeline_bench_test.go`; no other target.

- [ ] Migrate its existing loadSubscription fake to the reviewed evidence-returning seam without changing its fixture workload.
- [ ] Parent includes its compile in the task 3 gate. Do not run its full benchmark here.

### Task 4: membership merge (membership owner, after 2b and 3)

Files: modify `internal/stable/merge.go`, `internal/stable/merge_test.go`; create `internal/stable/membership.go`, `internal/stable/membership_test.go`, `internal/stable/membership_bench_test.go`.

Produces: MergeResult and indexed membership contract above. Checker integration waits for task 7.

- [ ] Add `TestMergeMembershipMirrorsReverseOrder`: A/B exact mirrors produce one entry, two verified edges and the same usefulness eligibility when reversed; selected output label still follows source order.
- [ ] Add `TestMergeMembershipRepeatedNode`: repeated exact connection in A yields one edge, not multiplied UsefulNodes.
- [ ] Add `TestMergeMembershipDifferentResolvedIP` and `TestMergeMembershipEndpointCompetitor`: mismatch gets no selected verdict and sets source uncertainty; selected output/probe volume is unchanged.
- [ ] Add `TestMergeMembershipUnsupportedAndRelabelLoss`: no dropped candidate disappears from evidence completeness.
- [ ] Implement indexed endpoint lookup, selected identity arena and source-local edge dedupe. Update all existing merge assertions in merge_test.go to inspect Entries.
- [ ] Add `BenchmarkMergeMembershipMirrored` (32 sources x 64 repeated nodes) and `BenchmarkMergeMembershipDisjoint` (8 x 64 distinct nodes), no network. Parent records ns/op, B/op and allocs/op and compares with equivalent existing merge fixture baselines.
- [ ] Parent phase 3 gate after 4, 5, 6, 6b, 7 and 8: targeted `TestMergeMembership` plus existing `TestMerge` cases.

### Task 5: remaining merge callers (caller owner, after 4; before phase 3's green gate)

Files: modify `internal/stable/label_test.go`, `internal/stable/scheme_contract_test.go`, `internal/stable/hotpath_bench_test.go`.

- [ ] Migrate every Merge return use to Entries without changing selection assertions. Existing source bodies gain explicit source indices where a test asserts membership.
- [ ] Parent includes existing `TestSchemeContract` and impacted label tests in the phase 3 gate; compile the small selected benchmarks only. No compatibility alias or duplicate merge implementation.

### Task 6: verified filter evidence (filter owner, after 3; parallel with 4)

Files: create `internal/stable/evidence.go`, `internal/stable/evidence_test.go`; modify `internal/stable/nodefilter.go`, `internal/stable/nodefilter_test.go`.

Produces: gateEvidence and updated NodeFilter.apply. Checker caller change belongs to task 7; integrate this unit with tasks 4, 5, 6b, 7 and 8 before the combined phase 3 green gate.

- [ ] Add `TestFilterEvidenceUnverifiedDisabledAndMissingCapability`, `TestFilterEvidenceMissingAdapterAndOutcome` and `TestFilterEvidenceStrictAndNonStrictBreaker`; each preserves old output behavior but cannot claim a pass or zero from incomplete work.
- [ ] Add `TestFilterEvidenceTrustedFailureAfterUnknown`: trusted later refusal is terminal failure; a later pass never repairs an earlier unknown required gate.
- [ ] Add `TestFilterEvidenceBandwidthThresholdAndMissing` for below/equal/above threshold, min=0 failure and absent map entries.
- [ ] Implement per-label recording before survivor compaction, unavailable-capability gate objects and configured expected-gate accounting. Migrate existing direct apply callers in nodefilter_test.go; no test must infer verification from kept length.
- [ ] Parent phase 3 gate after all signature changes and caller migrations: `./internal/stable -run '^TestFilterEvidence'` plus existing api/bandwidth filter tests selected by their names.

### Task 6b: direct filter caller migration (caller owner, after 6)

Files: modify `internal/stable/prober_deepl_test.go`.

- [ ] Pass a real gateEvidence accumulator to each direct apply call, preserving existing DeepL publication/drop assertions. A nil evidence argument must not become a production compatibility path.
- [ ] Parent runs the existing affected DeepL tests alongside task 6's targeted tests in the phase 3 gate, after task 8 and every caller migration are complete.

### Task 7: complete evaluation and source fold (checker owner, after 1, 3, 4 and 6)

Files: modify `internal/stable/checker.go`, `internal/stable/checker_test.go`; create `internal/stable/outcomes.go`, `internal/stable/outcomes_test.go`; modify `internal/stable/checker_retention_test.go`.

Produces: OutcomeReporter and `finishEvaluation(ctx context.Context, spec *CheckerSpec, started time.Time, generation string, merged MergeResult, verdicts []ConnectionVerdict) error` as a Checker method. Generation fields/mutex are completed by task 8 before the green gate.

- [ ] Add `TestSourceOutcomeSharedAndRepeated`, `TestSourceOutcomePositiveDominatesUnknown`, `TestSourceOutcomeCompetitorUnknown` and `TestSourceOutcomeAllEmptyNoProbe` with exact state/count assertions.
- [ ] Add `TestSourceOutcomeNoSurvivorsRetainsPublication`: all trusted failures publish Zero while old Holder bytes and last-success report remain untouched.
- [ ] Add `TestSourceOutcomeFetchTimeoutAndCacheUnknown` and `TestSourceOutcomeMissingUnboundAndRefusedProbe`: every configured source retains a row; none of these omissions becomes Zero.
- [ ] Add `TestSourceOutcomeCancelledOrInfrastructureFailure`: cancellation before/during/after filters, hard probe error and PrecheckTripped publish no negative snapshot. Keep previous outcome generation rather than inventing a completed one; consumer age prevents indefinite use.
- [ ] Add `TestOutcomeTimesBracketCapturedSpec` and extend retention tests so membership cannot pin original fetched bodies across probes.
- [ ] Keep a result slot for every configured source in fetchSources, carrying Stats.Evidence even on error. Preserve existing SourcesOK and exclusive reports by counting only successful fetch/preprocess results, rather than using new len(bodies).
- [ ] Integrate probe and filter evidence, without changing SelectSurvivors or recordDead semantics. Every normal early exit (empty merge, all dead-cache hits, zero survivors) reaches finishEvaluation after the cancellation gate. Annotation cancellation still prevents outcome publication.
- [ ] Fold verified edges once: useful count is distinct fully passing selected connections for that source; any useful wins state; Zero requires decoded complete input and no unknown relevant occurrence/edge. Unknown preprocessing may be overridden only by a trusted terminal connection failure, not by a pass elsewhere. Coalesce duplicate full descriptor rows.
- [ ] Parent phase 3 gate after 8 and all caller migrations: targeted tests above plus existing checker cancellation, publication and retention tests.

### Task 8: policy/reload invalidation (generation owner, serial after 7)

Files: modify `internal/stable/checker.go`, `internal/stable/controller.go`, `internal/stable/reload_generation_test.go`; create `internal/stable/outcome_policy.go`, `internal/stable/outcome_policy_test.go`.

Consumes: OutcomeReporter and finishEvaluation. Produces: generation allocation, PolicyKey and serialized invalidation contract.

- [ ] Add `TestOutcomeGenerationRestartUnique`: two controller epochs cannot collide even with equal sequence and completion timestamps.
- [ ] Add `TestOutcomePolicyRelevantChanges`: resolved secret contents, filter order/threshold, timeouts, DNS/geo/ASN/CIDR changes increment policy generation; source-only edits do not; full SourceID changes for descriptor edits.
- [ ] Add `TestOutcomeProcessorReloadInvalidates`, `TestOutcomeReloadPublicationRace` and `TestOutcomeFailedReloadKeepsAcceptedPolicy`: use deterministic barriers rather than sleeps.
- [ ] Implement canonical effective-policy comparison and lock final publication against both Reconfigure and UseFilterer. Source-only reload invalidates exposed rows but preserves policy revision. Failed Apply must neither invalidate nor advance revision.
- [ ] Define `newOutcomeEpoch() (string, error)` and private `newCheckerWithEpoch(spec CheckerSpec, filterer func() Filterer, store Blocklist, dead DeadCache, holder *Holder, snapshotPath string, logger zerolog.Logger, reporter Reporter, epoch string) *Checker`. Controller.Apply obtains epoch once before starting its first checker and propagates the error. Existing NewChecker wraps this constructor with a fresh epoch and panics on entropy failure; normal callers and their signatures remain unchanged. Package-internal deterministic tests call newCheckerWithEpoch, never install a constant production epoch.
- [ ] Parent combined phase 3 gate: targeted outcome/reload tests with and without `-race`, together with the checks listed in tasks 4, 5, 6, 6b and 7, only after all phase edits are complete.

### Task 9: atomic transport and metrics (transport owner, after reviewed shared contract and reporter signatures)

Files: modify `internal/metrics/metrics.go`; create `internal/metrics/outcomes.go`, `internal/metrics/outcomes_test.go`; modify `internal/app/app.go`, `internal/app/app_internal_test.go`.

Consumes: task 1's reviewed shared contract and the canonical ObserveOutcomes/InvalidateOutcomes method signatures above; generation implementation from task 8 is not a prerequisite for transport work. May run alongside reserve work once this contract exists. Produces: immutable frame storage, observer capability, OutcomesHandler and registered route; its integrated green gate follows phase 3.

- [ ] Add `TestOutcomeHandlerWarmupMethodAndAtomicRows`: 503 before first report/after invalidation, 405 on POST, all rows from exactly one frame under concurrent swaps; parse every 200 response with sourceoutcome.Decode.
- [ ] Add `TestOutcomeHandlerSizeAndSecrets`: oversized frame is unavailable; URL/body/HWID/raw identities never appear in response or metric labels; invalid frames cannot replace a valid one silently.
- [ ] Add `TestMetricsOutcomesBeforePublication`: report useful/zero/unknown before first successful public publication; all new gauges exist, legacy counters/timestamp unchanged.
- [ ] Add `TestMetricsOutcomeLabelCollision` and `TestMetricsOutcomeInvalidation`: aggregate only gauge tuples as specified and omit invalidated families.
- [ ] Add `TestMetricsListenerSourceOutcomeRoute` using the existing app listener test pattern with loopback ephemeral port, not a live deployment.
- [ ] Implement one encode per completed evaluation and one atomic frame load per request/scrape. Render new families before writeMetrics' m.last early return.
- [ ] Parent gate: `./internal/metrics ./internal/app -run '^Test(OutcomeHandler|MetricsOutcome|MetricsListenerSourceOutcomeRoute)'`, then repeat atomic-handler tests with `CGO_ENABLED=1 go test -race` through nix-shell.

## Dependency order and integration

1. Parent requests user approval of this plan and the reserve plan. No implementation starts before approval.
2. **Green phase 1 — shared contract plus independent decoder/identity:** task 1 fixes the reviewed contract; tasks 2a and 2b can proceed in parallel. Complete these static edits before the parent runs their targeted gates. Reserve work consumes the reviewed contract, and transport work may start once that contract and the reporter method signatures are fixed.
3. **Green phase 2 — preprocessing plus caller migration:** task 3 follows 2a, then task 3b migrates its remaining caller. Parent runs their combined gate only after both are complete.
4. **Green phase 3 — merge/filter/checker/generation plus all callers:** task 4 follows 2b+3; task 6 may run alongside 4. Task 5 follows 4 and task 6b follows 6. Task 7 integrates these seams; task 8 serially owns shared checker.go afterward. Do not run tasks 7 and 8 concurrently. Tasks 4, 5, 6, 6b, 7 and 8 form one coherent gate: Merge and NodeFilter.apply signature changes otherwise break callers, and checker outcome publication requires the generation fields/mutex. Complete every edit and caller migration before running any of their listed checks or committing this phase.
5. **Green phase 4 — transport:** integrate task 9 and run its transport/metrics/app gates after phase 3. Its static implementation may run in parallel with reserve work after the shared contract exists; it needs contract/reporter method signatures, not task 8's generation implementation. Reserve owns crawler metrics in `internal/metrics/crawl.go`, Grafana and operator documentation. Its documentation names this endpoint and these gauges; it must not modify producer-owned files concurrently.
6. Parent conducts separate correctness/architecture and performance reviews, runs final targeted gates and compile, then deploys worker reporting before enabling reserve consumption.

Each worker reads the current implementation and approved spec, writes tests first, implements its stated unit and returns file/check notes. Keep static work uninterrupted within each coherent phase, then run parent-only green checks and isolated mutation tests. Do not check or commit an intermediate incompatible unit, and do not create compatibility stubs just to make a half-integrated branch build.

## Parent verification, mutation and performance gates

These commands are future instructions, not executed planning results.

- Targeted integration: `nix-shell --run "go test ./internal/sourceoutcome ./internal/subscription ./internal/preprocess ./internal/stable ./internal/metrics ./internal/app -run '^Test(SourceIdentity|Snapshot|DecodeEvidence|LoadEvidence|ConnectionIdentity|PreprocessEvidence|MergeMembership|FilterEvidence|SourceOutcome|Outcome|MetricsOutcome|MetricsListenerSourceOutcomeRoute|SchemeContract)' -count=1"`.
- Also run the impacted existing merge, FilterNodes, checker retention/cancellation, reload and filter tests named in their owning units. Parent selects exact existing names from those files rather than running the entire suite.
- Race: `nix-shell --run "CGO_ENABLED=1 go test -race ./internal/stable ./internal/metrics -run '^Test(OutcomeReloadPublicationRace|OutcomeProcessorReloadInvalidates|OutcomeHandlerWarmupMethodAndAtomicRows)' -count=1"`.
- Compile: `nix-shell --run "go build ./..."`. Never bare make; it starts the live service.
- Benchmark: `nix-shell --run "go test ./internal/stable -run '^$' -bench '^BenchmarkMergeMembership(Mirrored|Disjoint)$' -benchmem -benchtime=100ms -count=3"`. Parent compares equivalent bounded fixtures before/after, reports membership storage overhead and verifies allocations do not grow by one credential string per edge. No network benchmark and no whole benchmark suite.
- In a temporary archive export, independently remove mirror membership credit (SharedAndRepeated must fail), turn Unknown into Zero (FetchTimeoutAndCacheUnknown must fail), equate endpoint competitors (CompetitorUnknown must fail), count a published unverified node as passed (UnverifiedDisabledAndMissingCapability must fail), suppress zero-survivor outcomes (NoSurvivorsRetainsPublication must fail), retain policy generation on processor reload (ProcessorReloadInvalidates must fail) and drop the StartedAt wire requirement (SnapshotRequiresStartedAt must fail). Restore/discard each export mutation; none touches the live worktree.
- Architecture review checks producer/consumer import direction, no outcome coupling to legacy publication observer, all early exits, field presence and ownership boundaries. Performance review checks identity allocation, retained body lifetime, source/edge scaling and one-frame encode/render costs independently of correctness review.

## Numbered agreement coverage and handoff

| Spec requirement | Producer coverage | Reserve-plan responsibility |
| --- | --- | --- |
| 1: one connection test/shared credit/output | Tasks 2b, 4, 5 and 7 | Consume shared rows, never exclusive metrics |
| 2: positive/zero/unknown | Tasks 1, 2a, 3, 6 and 7 | Idempotent fold, unknown pauses streak, stale/missing/incompatible rejected |
| 3: decoded empty, failures unknown | Tasks 2a, 3 and 7 | Empty Zero may advance active/trial state once per generation |
| 4: persistent reserve, no dead stamp | Exact identity in task 1 and rows in task 7 | Active/reserved/trial state, persistence before YAML removal, rollout cap |
| 5: bounded normal-pipeline trials | StartedAt and task 7 cover genuine post-admission worker evidence | Budgets, leases, oldest-due-first, reactivation and stalled trials |
| 6: preserve source ownership | Full Managed/Feed/Body/HWID descriptor ID, report without mutation | Exclude manual/curated/inline from automatic transitions/reconciliation |
| 7: definitive URL deaths separate | No change to URL death logic | Keep liveness cleanup and distinct removal provenance |
| 8: provenance-only historical recovery | No invented historical rows | Private backups, proven withdrawal import, retain ambiguous dead entries |
| 9: safe rollout | Tasks 1, 8 and 9; unavailable/old reports cannot masquerade as Zero | Pause old probation, deploy producer first, reject absent contract before enabling fold |
| 10: verification/recovery/admission/performance | Named tests, races, mutations, bounded benchmarks and architecture review above | Persistence-boundary failure tests, restart recovery, admission fairness/cap mutations and deployed surface checks |

Reserve plan owns live pause/backup/recovery, deployment defaults based on measured cycle/source/fetch limits, state/YAML reconciliation, dashboard/documentation and deployment verification. Neither plan may claim those are fulfilled by producer unit tests. Parent should present both plans for approval together.
