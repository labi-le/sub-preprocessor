package crawl

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestLifecycleEmptyCorpusRequiresExplainedRemoval(t *testing.T) {
	src := source{Name: "fixture", URL: "https://example.com/sub", Managed: true}
	id := sourceIdentity(src)
	for _, lifecycle := range []sourceLifecycle{sourceActive, sourceTrial, sourceReserved} {
		st := state{SchemaVersion: lifecycleSchemaVersion, Sources: map[string]reserveRecord{id: {Descriptor: src, SourceID: id, Lifecycle: lifecycle}}}
		if got := unexplainedEmptyCorpus(privateFile{}, &st); got != (lifecycle != sourceReserved) {
			t.Fatalf("empty corpus accepted without explaining %s", lifecycle)
		}
		r := st.Sources[id]
		r.Pending = &transitionIntent{WantPresent: false, Expected: src, Desired: src}
		st.Sources[id] = r
		if unexplainedEmptyCorpus(privateFile{}, &st) {
			t.Fatal("durable removal cannot replay over empty corpus")
		}
	}
}

func TestLifecycleEmptyCorpusSupersededOwnership(t *testing.T) {
	src := source{Name: "fixture", URL: "https://example.com/sub", Managed: true, HWID: "original"}
	id := sourceIdentity(src)
	for _, lifecycle := range []sourceLifecycle{sourceActive, sourceTrial} {
		for _, claim := range []string{"manual-name", "manual-url", "curated-name", "curated-url", "unrelated", "absent"} {
			t.Run(string(lifecycle)+"/"+claim, func(t *testing.T) {
				st := state{SchemaVersion: lifecycleSchemaVersion, Sources: map[string]reserveRecord{id: {Descriptor: src, SourceID: id, Lifecycle: lifecycle}}}
				own := ownershipSnapshot{CuratedNames: map[string]bool{}, CuratedURLs: map[string]struct{}{}}
				switch claim {
				case "manual-name":
					own.Private.Subscriptions.Sources = []source{{Name: src.Name, URL: "https://example.com/replacement"}}
				case "manual-url":
					own.Private.Subscriptions.Sources = []source{{Name: "replacement", URL: src.URL, HWID: "replacement"}}
				case "curated-name":
					own.CuratedNames[src.Name] = true
				case "curated-url":
					own.CuratedURLs[src.URL] = struct{}{}
				case "unrelated":
					own.Private.Subscriptions.Sources = []source{{Name: "unrelated", URL: "https://example.com/unrelated"}}
				}
				wantRefusal := claim == "unrelated" || claim == "absent"
				if unexplainedEmptyOwnedCorpus(own, &st) != wantRefusal {
					t.Fatal("empty guard confused supersession with unexplained disappearance")
				}
				if st.Sources[id].Descriptor != src || st.Sources[id].Lifecycle != lifecycle {
					t.Fatal("read-only guard changed durable lifecycle")
				}
			})
		}
	}
}

func TestLifecycleStateRoundTrip(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	src := source{Name: "synthetic", URL: "https://example.invalid/sub", Feed: "fixture", Managed: true, HWID: "synthetic-device"}
	id := sourceIdentity(src)
	want := state{
		SchemaVersion:  lifecycleSchemaVersion,
		NextTransition: 19,
		Sources: map[string]reserveRecord{id: {
			Descriptor: src, Lifecycle: sourceTrial, SourceID: id,
			ConfigGeneration: "fixture:policy:2", LastGeneration: "fixture:3",
			LastCompletedAt: now, ZeroStreak: 2, LastUsefulAt: now.Add(-time.Hour),
			NextTrialAt: now.Add(24 * time.Hour), AdmittedAt: now,
			LeaseDeadline: now.Add(3 * time.Hour), LastRediscoveredAt: now,
			Provenance: "synthetic recovery evidence",
			Pending: &transitionIntent{
				ID: 19, Expected: src, Desired: src, From: sourceTrial, To: sourceReserved,
				WantPresent: false, Reason: "lease-expired", RecordedAt: now,
				LeaseDeadline: now.Add(3 * time.Hour), ExpectedDeadExpiry: now.Add(30 * 24 * time.Hour),
			},
		}},
	}
	encoded, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	var got state
	if operationErr := json.Unmarshal(encoded, &got); operationErr != nil {
		t.Fatal(operationErr)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatal("lifecycle persistence lost descriptor, evidence or pending operation")
	}
}

// TestProductivePoolIsOneLRUAcrossKinds pins that '<slug>/<topic>' keys share
// the single most-recently-productive pool with channel keys: a forum yielding
// in many topics outcompetes stale channels for slots, and that exposure is a
// recorded decision (forum-agreement item 7 note), not an accident this test
// would silently bless — it fails if the sharing ever becomes per-kind.
func TestProductivePoolIsOneLRUAcrossKinds(t *testing.T) {
	t.Parallel()

	now := time.Now()
	st := state{Productive: map[string]channelState{}}
	for i := range maxProductive {
		st.record(fmt.Sprintf("chan%03d", i), now.Add(-time.Hour))
	}
	for i := range 41 {
		st.record(fmt.Sprintf("bigforum/%d", 100+i), now)
	}
	if len(st.Productive) != maxProductive+41 {
		t.Fatalf("seeded %d entries, want %d", len(st.Productive), maxProductive+41)
	}

	st.prune(now.Add(-2 * time.Hour))

	if len(st.Productive) != maxProductive {
		t.Errorf("prune kept %d entries, want the %d cap", len(st.Productive), maxProductive)
	}
	var topics, channels int
	for ch := range st.Productive {
		if strings.HasPrefix(ch, "bigforum/") {
			topics++
		} else {
			channels++
		}
	}
	if topics != 41 || channels != maxProductive-41 {
		t.Errorf("pool after prune = %d topics + %d channels; freshest topic keys must evict stale channel keys under one shared cap", topics, channels)
	}
}
