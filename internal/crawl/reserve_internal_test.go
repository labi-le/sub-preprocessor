package crawl

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"testing"
	"time"

	"domains.lst/sub-preprocessor/internal/sourceoutcome"
)

func reserveFixture(n int, now time.Time, lifecycle sourceLifecycle) (state, privateFile, []string) {
	st := state{SchemaVersion: lifecycleSchemaVersion, Sources: make(map[string]reserveRecord)}
	var pf privateFile
	ids := make([]string, 0, n)
	for i := range n {
		src := source{Name: fmt.Sprintf("reserve-%03d", i), URL: fmt.Sprintf("https://example.invalid/%03d", i), Managed: true, Feed: "synthetic", HWID: "fixture"}
		id := sourceIdentity(src)
		ids = append(ids, id)
		st.Sources[id] = reserveRecord{Descriptor: src, SourceID: id, Lifecycle: lifecycle, NextTrialAt: now.Add(-time.Hour)}
		if lifecycle != sourceReserved {
			pf.Subscriptions.Sources = append(pf.Subscriptions.Sources, src)
		}
	}
	return st, pf, ids
}

func reserveSnapshot(src source, generation string, when time.Time, verdict sourceoutcome.State) *sourceoutcome.Snapshot {
	row := sourceoutcome.SourceOutcome{SourceID: sourceIdentity(src), Name: src.Name, Feed: src.Feed, Managed: src.Managed, State: verdict}
	if verdict == sourceoutcome.Zero {
		row.Complete = true
	}
	if verdict == sourceoutcome.Useful {
		row.UsefulNodes = 1 // Deliberately partial positive evidence.
	}
	return &sourceoutcome.Snapshot{SchemaVersion: sourceoutcome.SchemaVersion, Generation: generation, ConfigGeneration: "policy-1", StartedAt: when.Add(-time.Minute), CompletedAt: when, Complete: true, SourceCount: 1, Sources: []sourceoutcome.SourceOutcome{row}}
}

func reserveCrawler() *Crawler {
	return &Crawler{opts: Options{StatePath: "synthetic-state", Probation: 6, ReserveInterval: 24 * time.Hour, TrialLease: 3 * time.Hour, TrialBudget: 1, TrialMaxConcurrent: 2}}
}

func TestReserveEvidence(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	t.Run("six observations and partial useful", func(t *testing.T) {
		checkReserveConsecutiveEvidence(t, now)
	})
	t.Run("unknown and absent pause", func(t *testing.T) {
		checkReserveUnknownEvidence(t, now)
	})
	for _, kind := range []string{"repeat", "older", "future", "too old", "partial", "incompatible", "nil"} {
		t.Run(kind, func(t *testing.T) {
			checkReserveRejectedEvidence(t, now, kind)
		})
	}
	t.Run("freshness boundary and policy reset", func(t *testing.T) {
		st, pf, ids := reserveFixture(1, now, sourceActive)
		r := st.Sources[ids[0]]
		r.ZeroStreak = 5
		r.ConfigGeneration = "old-policy"
		st.Sources[ids[0]] = r
		if operationErr := st.foldSourceOutcomes(reserveSnapshot(r.Descriptor, "fresh", now.Add(-outcomesMaxAge), sourceoutcome.Zero), pf.Subscriptions.Sources, now); operationErr != nil {
			t.Fatal(operationErr)
		}
		if st.Sources[ids[0]].ZeroStreak != 1 {
			t.Fatal("policy change did not reset streak or exact freshness boundary rejected")
		}
	})
	for _, field := range []string{"Name", "URL", "Body", "Feed", "Managed", "HWID"} {
		t.Run("replacement "+field, func(t *testing.T) {
			checkReserveReplacementEvidence(t, now, field)
		})
	}
}

func TestReserveTrialPolicyChangeDiscardsUsefulEvidence(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	for _, verdict := range []sourceoutcome.State{sourceoutcome.Unknown, sourceoutcome.Zero} {
		t.Run(string(verdict), func(t *testing.T) {
			st, pf, ids := reserveFixture(1, now, sourceTrial)
			r := st.Sources[ids[0]]
			r.AdmittedAt = now
			r.LeaseDeadline = now.Add(3 * time.Hour)
			st.Sources[ids[0]] = r
			useful := reserveSnapshot(r.Descriptor, "useful-policy-a", now.Add(time.Minute), sourceoutcome.Useful)
			if operationErr := st.foldSourceOutcomes(useful, pf.Subscriptions.Sources, useful.CompletedAt); operationErr != nil {
				t.Fatal(operationErr)
			}
			next := reserveSnapshot(r.Descriptor, "evidence-policy-b", now.Add(2*time.Minute), verdict)
			next.ConfigGeneration = "policy-2"
			if operationErr := st.foldSourceOutcomes(next, pf.Subscriptions.Sources, next.CompletedAt); operationErr != nil {
				t.Fatal(operationErr)
			}
			if !st.Sources[ids[0]].LastUsefulAt.IsZero() {
				t.Fatal("new policy retained obsolete useful evidence")
			}
			if operationErr := reserveCrawler().planSourceTransitions(&st, pf, nil, next.CompletedAt, 0); operationErr != nil {
				t.Fatal(operationErr)
			}
			assertTrialPolicyTransition(t, st.Sources[ids[0]].Pending, verdict)
		})
	}
}

func TestReserveTrialEvidenceFence(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name                  string
		verdict               sourceoutcome.State
		start, complete, plan time.Duration
		reason                string
	}{
		{"pre-admission useful", sourceoutcome.Useful, -time.Second, time.Minute, time.Minute, ""},
		{"pre-admission zero", sourceoutcome.Zero, -time.Second, time.Minute, time.Minute, ""},
		{"useful", sourceoutcome.Useful, 0, time.Minute, time.Minute, "trial-useful"},
		{"zero", sourceoutcome.Zero, 0, time.Minute, time.Minute, "trial-zero"},
		{"unknown", sourceoutcome.Unknown, 0, time.Minute, time.Minute, ""},
		{"unknown expires", sourceoutcome.Unknown, 0, time.Minute, 3 * time.Hour, "lease-expired"},
		{"late useful", sourceoutcome.Useful, 0, 3*time.Hour + time.Second, 3*time.Hour + time.Second, "lease-expired"},
		{"deadline wins", sourceoutcome.Useful, 0, 3 * time.Hour, 3 * time.Hour, "lease-expired"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, pf, ids := reserveFixture(1, now, sourceTrial)
			r := st.Sources[ids[0]]
			r.AdmittedAt = now
			r.LeaseDeadline = now.Add(3 * time.Hour)
			st.Sources[ids[0]] = r
			snap := reserveSnapshot(r.Descriptor, "trial", now.Add(tc.complete), tc.verdict)
			snap.StartedAt = now.Add(tc.start)
			if operationErr := st.foldSourceOutcomes(snap, pf.Subscriptions.Sources, now.Add(tc.complete)); operationErr != nil {
				t.Fatal(operationErr)
			}
			if tc.start < 0 && st.Sources[ids[0]].LastGeneration != "" {
				t.Fatal("pre-admission evaluation consumed")
			}
			roundTripReserveState(t, &st)

			r = st.Sources[ids[0]]
			r.LastRediscoveredAt = now.Add(tc.plan)
			st.Sources[ids[0]] = r
			c := reserveCrawler()
			c.opts.TrialBudget = 0
			if operationErr := c.planSourceTransitions(&st, pf, nil, now.Add(tc.plan), 0); operationErr != nil {
				t.Fatal(operationErr)
			}
			r = st.Sources[ids[0]]
			assertTrialEvidenceFence(t, r, st, now, tc.reason)
		})
	}
}

func TestReserveAdmissionBoundsAndFairness(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	st, pf, ids := reserveFixture(7, now, sourceReserved)
	slices.Sort(ids)
	if got := selectEligibleTrials(st.Sources, nil, now, 1, 2); !slices.Equal(got, ids[:1]) {
		t.Fatalf("budget/tie order: %v", got)
	}
	c := reserveCrawler()
	if operationErr := c.planSourceTransitions(&st, pf, nil, now, 0); operationErr != nil {
		t.Fatal(operationErr)
	}
	if st.Sources[ids[0]].Pending == nil || st.Sources[ids[0]].Pending.To != sourceTrial {
		t.Fatal("oldest trial not planned")
	}
	r := st.Sources[ids[1]]
	r.Lifecycle = sourceTrial
	r.AdmittedAt = now.Add(-4 * time.Hour)
	r.LeaseDeadline = now.Add(-time.Hour)
	st.Sources[ids[1]] = r
	if got := selectEligibleTrials(st.Sources, nil, now, 1, 2); len(got) != 0 {
		t.Fatal("pending admission and expired trial did not fill cap")
	}
	if operationErr := c.planSourceTransitions(&st, pf, nil, now, 0); operationErr != nil {
		t.Fatal(operationErr)
	}
	if st.Sources[ids[1]].Pending == nil || st.Sources[ids[1]].Pending.Reason != "lease-expired" {
		t.Fatal("expired trial not removed")
	}
	if got := selectEligibleTrials(st.Sources, nil, now, 1, 2); len(got) != 0 {
		t.Fatal("unfinalized removal released capacity")
	}
	for _, id := range ids[:2] {
		r = st.Sources[id]
		r.Lifecycle = sourceReserved
		r.Pending = nil
		r.NextTrialAt = now.Add(24 * time.Hour)
		st.Sources[id] = r
	}
	if got := selectEligibleTrials(st.Sources, nil, now, 2, 2); !slices.Equal(got, ids[2:4]) {
		t.Fatal("failed oldest attempts starved next entries")
	}
	for _, id := range ids[2:] {
		r = st.Sources[id]
		r.LastRediscoveredAt = now
		st.Sources[id] = r
	}
	imported, _, importedIDs := reserveFixture(1, now, sourceReserved)
	r = imported.Sources[importedIDs[0]]
	r.Descriptor.Name = "new-import"
	r.SourceID = sourceIdentity(r.Descriptor)
	r.NextTrialAt = now
	st.Sources[r.SourceID] = r
	if got := selectEligibleTrials(st.Sources, nil, now, 1, 2); !slices.Equal(got, ids[2:3]) {
		t.Fatal("rediscovery/import jumped older entries")
	}
	if got := selectEligibleTrials(st.Sources, nil, now, 0, 2); len(got) != 0 {
		t.Fatal("zero budget admitted a trial")
	}
	// Dead is independent from reserve; the planner must not admit a stamped URL.
	st, pf, ids = reserveFixture(1, now, sourceReserved)
	st.Dead = map[string]time.Time{st.Sources[ids[0]].Descriptor.URL: now.Add(time.Hour)}
	if operationErr := c.planSourceTransitions(&st, pf, nil, now, 0); operationErr != nil {
		t.Fatal(operationErr)
	}
	if st.Sources[ids[0]].Pending != nil {
		t.Fatal("dead URL admitted")
	}
}

func TestReserveRemovalCap(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	for _, n := range []int{3, 20} {
		t.Run(strconv.Itoa(n), func(t *testing.T) {
			checkReserveRemovalCap(t, now, n)
		})
	}
	t.Run("stale independent of probation", func(t *testing.T) {
		st, pf, ids := reserveFixture(1, now, sourceActive)
		c := reserveCrawler()
		c.opts.Probation = 0
		if operationErr := c.planSourceTransitions(&st, pf, map[string]bool{pf.Subscriptions.Sources[0].URL: true}, now, 0); operationErr != nil {
			t.Fatal(operationErr)
		}
		if p := st.Sources[ids[0]].Pending; p == nil || p.Reason != "stale-liveness" {
			t.Fatal("stale removal disabled with probation")
		}
	})
}

func TestReservedURLs(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	st, _, ids := reserveFixture(4, now, sourceReserved)
	r := st.Sources[ids[1]]
	r.Pending = &transitionIntent{From: sourceReserved, To: sourceTrial, WantPresent: true}
	st.Sources[ids[1]] = r
	r = st.Sources[ids[2]]
	r.Lifecycle = sourceTrial
	st.Sources[ids[2]] = r
	r = st.Sources[ids[3]]
	r.Lifecycle = sourceActive
	r.Pending = &transitionIntent{From: sourceActive, To: sourceReserved}
	st.Sources[ids[3]] = r
	urls := st.reservedURLs()
	for i, id := range ids {
		_, found := urls[st.Sources[id].Descriptor.URL]
		if found != (i != 2) {
			t.Fatalf("suppression for record %d: %v", i, found)
		}
	}
}

func TestReservePlanningRequiresDurableState(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	for _, mode := range []string{"no path", "failed load", "schema"} {
		t.Run(mode, func(t *testing.T) {
			st, pf, ids := reserveFixture(1, now, sourceReserved)
			c := reserveCrawler()
			switch mode {
			case "no path":
				c.opts.StatePath = ""
			case "failed load":
				st.loadFailed = true
			case "schema":
				st.SchemaVersion++
			}
			if operationErr := c.planSourceTransitions(&st, pf, nil, now, 0); operationErr == nil {
				t.Fatal("unsafe lifecycle state accepted")
			}
			if st.Sources[ids[0]].Pending != nil {
				t.Fatal("unsafe lifecycle state queued admission")
			}
		})
	}
}

func TestReserveTransitionSequenceExhausted(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	st, pf, ids := reserveFixture(1, now, sourceReserved)
	st.NextTransition = ^uint64(0)
	if operationErr := reserveCrawler().planSourceTransitions(&st, pf, nil, now, 0); operationErr == nil {
		t.Fatal("exhausted operation IDs accepted")
	}
	if st.NextTransition != ^uint64(0) || st.Sources[ids[0]].Pending != nil {
		t.Fatal("operation ID wrapped or transition escaped exhaustion")
	}
}

func BenchmarkReserveSelection(b *testing.B) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	for _, n := range []int{80, 800} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			st, _, _ := reserveFixture(n, now, sourceReserved)
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				_ = selectEligibleTrials(st.Sources, nil, now, 1, 2)
			}
		})
	}
}

func checkReserveConsecutiveEvidence(t *testing.T, now time.Time) {
	t.Helper()
	st, pf, ids := reserveFixture(1, now, sourceActive)
	c := reserveCrawler()
	for i := 1; i <= 6; i++ {
		at := now.Add(time.Duration(i) * time.Minute)
		if operationErr := st.foldSourceOutcomes(reserveSnapshot(pf.Subscriptions.Sources[0], strconv.Itoa(i), at, sourceoutcome.Zero), pf.Subscriptions.Sources, at); operationErr != nil {
			t.Fatal(operationErr)
		}
		if operationErr := c.planSourceTransitions(&st, pf, nil, at, 0); operationErr != nil {
			t.Fatal(operationErr)
		}
		r := st.Sources[ids[0]]
		if r.ZeroStreak != i || (r.Pending != nil) != (i == 6) {
			t.Fatalf("observation %d: %+v", i, r)
		}
	}
	if st.Sources[ids[0]].Pending.Reason != "zero-useful" || len(st.Dead) != 0 {
		t.Fatal("zero withdrawal must reserve, not stamp dead")
	}
	st, pf, ids = reserveFixture(1, now, sourceActive)
	r := st.Sources[ids[0]]
	r.ZeroStreak = 5
	st.Sources[ids[0]] = r
	if operationErr := st.foldSourceOutcomes(reserveSnapshot(r.Descriptor, "useful", now, sourceoutcome.Useful), pf.Subscriptions.Sources, now); operationErr != nil {
		t.Fatal(operationErr)
	}
	r = st.Sources[ids[0]]
	if r.ZeroStreak != 0 || !r.LastUsefulAt.Equal(now) {
		t.Fatal("partial positive must clear streak")
	}
}

func checkReserveUnknownEvidence(t *testing.T, now time.Time) {
	t.Helper()
	st, pf, ids := reserveFixture(1, now, sourceActive)
	r := st.Sources[ids[0]]
	r.ZeroStreak = 5
	r.ConfigGeneration = "policy-1"
	st.Sources[ids[0]] = r
	snap := reserveSnapshot(r.Descriptor, "unknown", now, sourceoutcome.Unknown)
	if operationErr := st.foldSourceOutcomes(snap, pf.Subscriptions.Sources, now); operationErr != nil {
		t.Fatal(operationErr)
	}
	r = st.Sources[ids[0]]
	if r.ZeroStreak != 5 || r.LastGeneration != "unknown" {
		t.Fatal("unknown must consume generation without zero")
	}
	snap.Generation = "absent"
	snap.SourceCount = 0
	snap.Sources = []sourceoutcome.SourceOutcome{}
	before := st.Sources[ids[0]]
	if operationErr := st.foldSourceOutcomes(snap, pf.Subscriptions.Sources, now); operationErr != nil {
		t.Fatal(operationErr)
	}
	if !reflect.DeepEqual(before, st.Sources[ids[0]]) {
		t.Fatal("absent row invented evidence")
	}
}

func checkReserveRejectedEvidence(t *testing.T, now time.Time, kind string) {
	t.Helper()
	st, pf, ids := reserveFixture(1, now, sourceActive)
	r := st.Sources[ids[0]]
	r.ZeroStreak = 3
	r.ConfigGeneration = "policy-1"
	r.LastGeneration = "previous"
	r.LastCompletedAt = now.Add(-time.Minute)
	st.Sources[ids[0]] = r
	snap := reserveSnapshot(r.Descriptor, "next", now, sourceoutcome.Zero)
	switch kind {
	case "repeat":
		snap.Generation = "previous"
	case "older":
		snap.CompletedAt = now.Add(-time.Minute)
		snap.StartedAt = snap.CompletedAt
	case "future":
		snap.CompletedAt = now.Add(time.Second)
	case "too old":
		snap.CompletedAt = now.Add(-outcomesMaxAge - time.Nanosecond)
		snap.StartedAt = snap.CompletedAt
	case "partial":
		snap.Complete = false
	case "incompatible":
		snap.SchemaVersion++
	case "nil":
		snap = nil
	}
	_ = st.foldSourceOutcomes(snap, pf.Subscriptions.Sources, now)
	if !reflect.DeepEqual(r, st.Sources[ids[0]]) || st.dirty {
		t.Fatal("rejected snapshot changed state")
	}
}

func checkReserveReplacementEvidence(t *testing.T, now time.Time, field string) {
	t.Helper()
	st, pf, ids := reserveFixture(1, now, sourceActive)
	r := st.Sources[ids[0]]
	r.ZeroStreak = 5
	st.Sources[ids[0]] = r
	changed := r.Descriptor
	v := reflect.ValueOf(&changed).Elem().FieldByName(field)
	if field == "Managed" {
		v.SetBool(false)
	} else {
		v.SetString(v.String() + "changed")
	}
	pf.Subscriptions.Sources[0] = changed
	if sourceIdentity(changed) == ids[0] {
		t.Fatal("identity dropped descriptor field")
	}
	if operationErr := st.foldSourceOutcomes(reserveSnapshot(r.Descriptor, "old-descriptor", now, sourceoutcome.Zero), pf.Subscriptions.Sources, now); operationErr != nil {
		t.Fatal(operationErr)
	}
	if st.Sources[ids[0]].ZeroStreak != 5 {
		t.Fatal("obsolete descriptor consumed evidence")
	}
	if operationErr := reserveCrawler().planSourceTransitions(&st, pf, nil, now, 0); operationErr != nil {
		t.Fatal(operationErr)
	}
	if st.Sources[ids[0]].Pending != nil {
		t.Fatal("obsolete descriptor planned withdrawal")
	}
	if next, ok := st.Sources[sourceIdentity(changed)]; ok && next.ZeroStreak != 0 {
		t.Fatal("replacement inherited evidence")
	}
}

func assertTrialPolicyTransition(t *testing.T, pending *transitionIntent, verdict sourceoutcome.State) {
	t.Helper()
	if verdict == sourceoutcome.Unknown {
		if pending != nil {
			t.Fatal("unknown policy evidence resolved trial")
		}
	} else if pending == nil || pending.To != sourceReserved || pending.Reason != "trial-zero" {
		t.Fatal("new policy zero did not return trial to reserve")
	}
}

func roundTripReserveState(t *testing.T, st *state) {
	t.Helper()
	// A real serialization round trip models restart, without filesystem work.
	data, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	if operationErr := json.Unmarshal(data, st); operationErr != nil {
		t.Fatal(operationErr)
	}
}

func assertTrialEvidenceFence(t *testing.T, r reserveRecord, st state, now time.Time, reason string) {
	t.Helper()
	if !r.LeaseDeadline.Equal(now.Add(3 * time.Hour)) {
		t.Fatal("restart/rediscovery extended deadline")
	}
	if reason == "" {
		if r.Pending != nil {
			t.Fatal("ineligible trial resolved")
		}
		return
	}
	if r.Pending == nil || r.Pending.Reason != reason {
		t.Fatalf("want %s, got %+v", reason, r.Pending)
	}
	if (r.Pending.To == sourceActive) != (reason == "trial-useful") {
		t.Fatal("wrong trial destination")
	}
	if len(st.Dead) != 0 {
		t.Fatal("trial must not stamp dead")
	}
}

func checkReserveRemovalCap(t *testing.T, now time.Time, n int) {
	t.Helper()
	st, pf, ids := reserveFixture(n, now, sourceActive)
	for _, id := range ids {
		r := st.Sources[id]
		r.ZeroStreak = 6
		st.Sources[id] = r
	}
	for i := range 20 {
		pf.Subscriptions.Sources = append(pf.Subscriptions.Sources, source{Name: "manual" + strconv.Itoa(i), URL: "https://example.invalid/manual" + strconv.Itoa(i)})
		pf.Subscriptions.Sources = append(pf.Subscriptions.Sources, source{Name: "inline" + strconv.Itoa(i), URL: "https://example.invalid/inline" + strconv.Itoa(i), Body: "inline", Managed: true})
		src := source{Name: "trial" + strconv.Itoa(i), URL: "https://example.invalid/trial" + strconv.Itoa(i), Managed: true}
		id := sourceIdentity(src)
		pf.Subscriptions.Sources = append(pf.Subscriptions.Sources, src)
		st.Sources[id] = reserveRecord{Descriptor: src, SourceID: id, Lifecycle: sourceTrial, AdmittedAt: now, LeaseDeadline: now.Add(time.Hour)}
	}
	r := st.Sources[ids[0]]
	r.Pending = &transitionIntent{From: sourceActive, To: sourceReserved, Expected: r.Descriptor, Desired: r.Descriptor}
	st.Sources[ids[0]] = r
	if operationErr := reserveCrawler().planSourceTransitions(&st, pf, nil, now, 0); operationErr != nil {
		t.Fatal(operationErr)
	}
	count := pendingActiveRemovals(st)
	if want := max(2, n*25/100); count != want {
		t.Fatalf("removal cap: got %d want %d", count, want)
	}
	if operationErr := reserveCrawler().planSourceTransitions(&st, pf, nil, now, 0); operationErr != nil {
		t.Fatal(operationErr)
	}
	again := pendingActiveRemovals(st)
	if again != count {
		t.Fatal("pending removals failed to occupy cap")
	}
}

func pendingActiveRemovals(st state) int {
	count := 0
	for _, record := range st.Sources {
		if record.Pending != nil && record.Pending.From == sourceActive {
			count++
		}
	}
	return count
}
