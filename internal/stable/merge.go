package stable

import (
	"maps"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"domains.lst/sub-preprocessor/internal/ioutil"
	"domains.lst/sub-preprocessor/internal/preprocess"
	"domains.lst/sub-preprocessor/internal/subscription"
)

// SourceBody is one source's contribution to a cycle: the nodes its preprocess
// pass kept, still unannotated.
type SourceBody struct {
	Name        string
	Nodes       []preprocess.NodeResult
	SourceIndex int
	Evidence    preprocess.SourceEvidence
}

// Entry is a merged node, still unannotated: the tags are built once at
// publication, after every probe and through-node filter has had its say. Raw
// carries the clean <source>-NNN name the prober converts and the publication
// annotates. IP is the address the preprocess IP-filters judged, carried
// forward so the tag can never describe a different address than the filter
// did — the worker never resolves a hostname twice. Country is filled at
// publication only, from the annotation's own verdict.
type Entry struct {
	// Label is a view into Merge's keyArena on the payload-rewriter path (vmess,
	// ssr), an owned string on the fragment path; Addr is always a view. The
	// bytes stay valid either way, but a retained view pins its whole 1 KiB
	// block, so anything outliving the cycle — a DeadCache above all — must copy
	// what it keeps.
	Label    string
	Raw      string
	Addr     string
	IP       netip.Addr
	Country  string
	Verified bool
}

// Merge walks all sources in order, dedupes nodes by lowercased Server:Port
// (hostnames are case-insensitive; first source wins) and relabels each kept
// node to <source>-NNN so probe results map back to entries unambiguously. NNN
// counts kept nodes per source. Entry.Addr carries the lowercased key so
// mixed-case duplicates share one dead-cache entry; Raw keeps the original
// casing.
//
// Subscription sets overwhelmingly republish one another — the 2026-08-15
// production snapshot summed 473,490 valid nodes into 61,801 merged ones — so
// the dedupe map and the entry slice start at the largest single source rather
// than at the summed corpus, and grow only when a later source actually adds
// keys. The growth target projects the nodes still ahead at the novelty rate
// the previous source showed (see growForMerge), which keeps a mirrored corpus
// at one source's worth of storage and a disjoint one near its real size.
//
// A placeholder node is dropped here rather than given a probe slot: a Nil-UUID
// credential authenticates nobody, and a server that names the dialling machine
// reaches no remote however good its credential. The second is worse than a
// dial failure — such a node on this service's own listener port passes the TCP
// precheck and buys a URLTest round against the worker itself. The pool does
// carry them: fetching the 98 configured source URLs with the worker's UA on
// 2026-08-14 yielded 100 nodes on a local address, 24 of them loopback and 4 of
// those on the shipped listener's own port. Dropping before the dedupe key is
// interned leaves a real node on the same server:port still admittable.
func Merge(bodies []SourceBody) MergeResult {
	total, largest, hint := mergeCapacity(bodies)
	seen := make(map[string]int, hint)
	seenHint := hint
	entries := make([]Entry, 0, hint)
	sources := make([]preprocess.SourceEvidence, len(bodies))
	membership := membershipBuilder{
		selected: make([]selectedMembership, 0, largest),
		edges:    make([]MembershipEdge, 0, min(total, mergeReserveBudget)),
	}
	var identity []byte
	var scratch []byte  // reused lowercased server:port key builder
	var labelBuf []byte // reused <source>-NNN label builder
	var keys keyArena
	processed := 0 // nodes walked in earlier sources
	novel := 0     // entries the previous source added
	prevNodes := 0 // nodes the previous source held
	for sourcePosition, src := range bodies {
		sources[sourcePosition] = src.Evidence
		evidence := &sources[sourcePosition]
		before := len(entries)
		kept := 0
		for _, node := range src.Nodes {
			n, nextIdentity, parsed, identified := subscription.ParseConnectionIdentity(identity[:0], node.Raw)
			identity = nextIdentity
			if !parsed || subscription.PlaceholderNode(n.Raw, n.Server) {
				mergeUnknown(evidence)
				continue
			}
			// Dedupe key: lowercased server:port in the reused scratch buffer.
			scratch = lowerServerPort(scratch, n.Server, n.Port)
			// Membership test on the scratch bytes allocates nothing; the real
			// string key is interned only when the node is actually kept.
			if entry, dup := seen[string(scratch)]; dup {
				membership.addDuplicate(entry, src.SourceIndex, node, entries[entry], identity, identified, evidence)
				continue
			}
			labelBuf = labelBuf[:0]
			labelBuf = append(labelBuf, src.Name...)
			labelBuf = append(labelBuf, '-')
			labelBuf = appendPad3(labelBuf, kept+1)
			raw, label, relabeled := relabelNode(n, labelBuf, &keys)
			if !relabeled {
				mergeUnknown(evidence)
				continue
			}
			if want := mergeGrowTarget(entries, total, processed, novel, prevNodes, len(src.Nodes)); want > 0 {
				entries, seen, seenHint = growForMerge(entries, seen, seenHint, want)
			}
			// One arena view serves both the dedupe key and Entry.Addr; scratch
			// is about to be overwritten by the next node.
			key := keys.intern(scratch)
			entry := len(entries)
			seen[key] = entry
			kept++
			entries = append(entries, Entry{Label: label, Raw: raw, Addr: key, IP: node.IP, Verified: node.Verified})
			membership.growSelected(total, processed, novel, prevNodes, len(src.Nodes))
			membership.selectEntry(identity)
			membership.addIdentified(entry, src.SourceIndex, node.Verified, identified, evidence)
		}
		processed += len(src.Nodes)
		novel = len(entries) - before
		prevNodes = len(src.Nodes)
	}
	return MergeResult{Entries: entries, Membership: Membership{Edges: membership.edges}, Sources: sources}
}

func mergeCapacity(bodies []SourceBody) (int, int, int) {
	total, largest := 0, 0
	for _, src := range bodies {
		total += len(src.Nodes)
		largest = max(largest, len(src.Nodes))
	}
	hint := largest
	if total <= mergeReserveBudget {
		hint = total
	}
	return total, largest, hint
}

func (m *membershipBuilder) growSelected(total, processed, novel, prevNodes, sourceNodes int) {
	if want := mergeGrowTarget(m.selected, total, processed, novel, prevNodes, sourceNodes); want > 0 {
		m.reserveSelected(want)
	}
}

func (m *membershipBuilder) addDuplicate(entry, source int, node preprocess.NodeResult, selected Entry, identity []byte, identified bool, evidence *preprocess.SourceEvidence) {
	matched := identified && m.matches(entry, identity) && selected.IP == node.IP
	m.addIdentified(entry, source, node.Verified, matched, evidence)
}

func (m *membershipBuilder) addIdentified(entry, source int, verified, identified bool, evidence *preprocess.SourceEvidence) {
	if identified {
		m.add(entry, source, verified)
	} else {
		mergeUnknown(evidence)
	}
}

// Reserving small corpora avoids growth copies without overallocating large mirrors.
const mergeReserveBudget = 4096

// mergeGrowTarget returns the capacity the entry slice should grow to, or 0
// when it is not full or already covers the corpus. The projection is this
// source's own node count, or the nodes still ahead at the novelty rate the
// previous source showed once a source past the first has finished.
func mergeGrowTarget[T any](entries []T, total, processed, novel, prevNodes, srcNodes int) int {
	if len(entries) != cap(entries) || len(entries) >= total {
		return 0
	}
	want := len(entries) + srcNodes
	if prevNodes > 0 && processed > prevNodes {
		want = max(want, len(entries)+int(int64(total-processed)*int64(novel)/int64(prevNodes)))
	}

	return min(want, total)
}

// growForMerge grows the entry slice and the membership map to want, the size
// the sources seen so far project. A mirrored corpus projects its current size
// and does not grow at all; a disjoint one grows as the novelty it reports
// projects the corpus still ahead. Both containers are grown together because
// every kept node adds one entry and one key.
//
// The map is rebuilt rather than left to grow: a hint of the projected size
// allocates one bucket array, where the doubling growth a fresh insert forces
// would allocate the whole series. The entries slice is grown by slices.Grow,
// which copies the kept entries — the one cost this trades against reserving
// the whole overlapping corpus up front.
func growForMerge(entries []Entry, seen map[string]int, seenHint, want int) ([]Entry, map[string]int, int) {
	if want <= len(entries) {
		return entries, seen, seenHint
	}
	entries = slices.Grow(entries, want-len(entries))
	if want > seenHint {
		grown := make(map[string]int, want)
		maps.Copy(grown, seen)
		seen = grown
		seenHint = want
	}

	return entries, seen, seenHint
}

// keyArena cuts each kept node's dedupe key, and the label a vmess or ssr node
// cannot view out of its own line, from a shared block instead of allocating
// each one: 574 fewer allocations on BenchmarkMerge, measured 2026-08-18.
//
// A full block is retired, never grown, so append can never move bytes an
// outstanding view points at. A retained view pins its whole block, which is
// why DeadCache.Block must copy the key it keeps.
type keyArena struct{ buf []byte }

// keyArenaBlock bounds both sides of the trade: one partly-filled block of
// waste per Merge against one allocation per 1KiB interned rather than one per
// string — ~745 blocks for the keys alone at production's 36342 merged nodes
// (2026-08-15, ~21 B a key), with the labels riding in the same blocks.
// Packing also beats the size class a short key rounds up to, so B/op falls: on
// BenchmarkMerge, medians of -count=5 on 2026-08-18, 203831 B/1338 allocs with
// no arena at all and 202575 B/764 here, against 209745 B/757 at 8KiB where the
// waste has outgrown what it bought.
const keyArenaBlock = 1 << 10

func (a *keyArena) intern(key []byte) string {
	if len(key) > cap(a.buf)-len(a.buf) {
		a.buf = make([]byte, 0, max(keyArenaBlock, len(key)))
	}
	start := len(a.buf)
	a.buf = append(a.buf, key...)

	return ioutil.UnsafeString(a.buf[start:])
}

// parseOne parses the one node line a NodeResult carries. preprocess yields
// exactly the lines it kept, one node each, so the first result is this node's
// and the walk stops there.
func parseOne(line []byte) (subscription.Node, bool) {
	var node subscription.Node
	ok := false
	subscription.Parse(line, func(n subscription.Node) bool {
		node, ok = n, true

		return false
	})

	return node, ok
}

// lowerServerPort appends the lowercased "server:port" dedupe key into dst[:0]
// and returns it. Node servers are virtually always ASCII (bare IPs, punycode
// domains), so the byte-wise fast path handles them zero-alloc; a rare non-ASCII
// server falls back to strings.ToLower for exact parity with the prior key.
func lowerServerPort(dst []byte, server, port string) []byte {
	dst = dst[:0]
	for i := range len(server) {
		c := server[i]
		if c >= utf8.RuneSelf {
			dst = append(dst[:0], strings.ToLower(server)...)
			break
		}
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		dst = append(dst, c)
	}
	dst = append(dst, ':')
	return append(dst, port...)
}

const (
	decimalBase   = 10
	labelPadWidth = 3
)

// appendPad3 appends v as a decimal, zero-padded to a minimum width of
// labelPadWidth (matching the %03d format), without fmt allocations/boxing.
func appendPad3(b []byte, v int) []byte {
	digits := 1
	for n := v; n >= decimalBase; n /= decimalBase {
		digits++
	}
	for ; digits < labelPadWidth; digits++ {
		b = append(b, '0')
	}
	return strconv.AppendInt(b, int64(v), decimalBase)
}

// relabelNode rewrites a node's display name to label so probe results map
// back to entries. vmess and ssr keep their name inside their payloads — the
// base64 "ps"/"remarks" — except the Xray VMessAEAD vmess body, which names
// itself in a URI #fragment like every other scheme (see the SchemeVmess
// arm). Every other scheme uses a URI #fragment.
//
// For ssr the fragment path is not merely unused but corrupting: mihomo
// base64-decodes EVERYTHING after "ssr://", an appended "#label" included
// (convert/converter.go:476-479), so the relabeled link yields no proxy at
// all. A node whose relabel mihomo cannot read never comes back out of the
// probe: it is not selected, and it is counted among the cycle's unconvertible
// refusals (stable_probe_refused_nodes) rather than dead-cached -- recordDead
// excludes the refusal classes precisely because caching them shadowed a
// working sibling on the same server:port for the jittered [3h, 4.5h)
// deadcache.ttl, the shape TestSchemeContractSSRSurvivesRelabelFragmentFree
// documents.
//
// A payload neither rewriter can decode returns false, which drops the node:
// a node that cannot carry the label cannot be mapped back from a probe. The
// vmess pair refuses only what the other arm owns, so nothing parseVmess
// accepted is dropped there.
//
// The returned label is the string the Entry keeps: on the fragment path it is
// a view into the relabeled line's tail, so a kept node pays nothing for it.
// The payload rewriters re-encode the name and leave nothing to view, so their
// label is cut from the keyArena instead: neither rewriter retains what it is
// handed, and a kept Entry already pins a block of that arena through Addr.
// The allocation it saves costs time, so it is a trade: two interleaved
// -count=5 series, 2026-08-18, put BenchmarkMerge at 837 -> 764 allocs/op for
// +1.6% and +2.0% ns/op (209470 here) and BenchmarkMergeSSR at 997 -> 924 for
// +2.5% and +3.1% (151203). Merge runs once per cycle, so the allocations win.
func relabelNode(n subscription.Node, label []byte, keys *keyArena) (raw, lbl string, ok bool) {
	switch n.Scheme { //nolint:exhaustive // ss and mierus name their node in the URI fragment, i.e. the generic path below
	case subscription.SchemeVmess:
		lbl = keys.intern(label)
		// Two share-link bodies parse as vmess: the V2RayN base64 JSON, whose
		// name lives in the "ps" field, and the Xray VMessAEAD authority
		// uuid@host:port?params, whose name lives in the URI fragment.
		// RewriteVmessName refuses the AEAD body (it is not base64), so the
		// counterpart rewrites the fragment; between them the pair renames
		// everything parseVmess accepted, each arm refusing only the other's
		// shapes.
		if raw, ok = subscription.RewriteVmessName(n.Raw, lbl); !ok {
			raw, ok = subscription.RewriteVmessAEADName(n.Raw, lbl)
		}

		return raw, lbl, ok
	case subscription.SchemeSSR:
		lbl = keys.intern(label)
		raw, ok = subscription.RewriteSSRName(n.Raw, lbl)

		return raw, lbl, ok
	}
	uri := n.Raw
	if n.FragmentIdx >= 0 {
		uri = uri[:n.FragmentIdx]
	}
	// Single allocation for the joined "<uri>#<label>" string; the byte buffer
	// is not retained after conversion, so the zero-copy view is safe.
	buf := make([]byte, 0, len(uri)+1+len(label))
	buf = append(buf, uri...)
	buf = append(buf, '#')
	buf = append(buf, label...)
	raw = ioutil.UnsafeString(buf)

	return raw, raw[len(raw)-len(label):], true
}
