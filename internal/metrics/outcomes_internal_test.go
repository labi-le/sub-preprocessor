package metrics

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"domains.lst/sub-preprocessor/internal/config"
	"domains.lst/sub-preprocessor/internal/sourceoutcome"
)

func outcomeFixture(generation string) *sourceoutcome.Snapshot {
	return &sourceoutcome.Snapshot{
		SchemaVersion: sourceoutcome.SchemaVersion, Generation: generation, ConfigGeneration: "policy",
		StartedAt: time.Unix(1700000000, 0).UTC(), CompletedAt: time.Unix(1700000060, 0).UTC(), Complete: true, SourceCount: 3,
		Sources: []sourceoutcome.SourceOutcome{
			{SourceID: strings.Repeat("a", 64), Name: generation + "-useful", Feed: "feed", Managed: true, UsefulNodes: 2, Complete: false, State: sourceoutcome.Useful},
			{SourceID: strings.Repeat("b", 64), Name: generation + "-zero", Complete: true, State: sourceoutcome.Zero},
			{SourceID: strings.Repeat("c", 64), Name: generation + "-unknown", State: sourceoutcome.Unknown},
		},
	}
}

func outcomeRequest(m *Metrics, method string) *httptest.ResponseRecorder {
	r := httptest.NewRecorder()
	m.OutcomesHandler().ServeHTTP(r, httptest.NewRequest(method, "/source-outcomes", nil))
	return r
}

func decodeOutcomeResponse(t *testing.T, r *httptest.ResponseRecorder) *sourceoutcome.Snapshot {
	t.Helper()
	if r.Code != http.StatusOK || r.Header().Get("Content-Type") != "application/json" || r.Header().Get("Cache-Control") != "no-store" || r.Header().Get("Content-Length") != strconv.Itoa(r.Body.Len()) {
		t.Fatalf("invalid response: status=%d headers=%v", r.Code, r.Header())
	}
	s, err := sourceoutcome.Decode(bytes.NewReader(r.Body.Bytes()))
	if err != nil {
		t.Fatalf("decode response: %v", err)
	}
	return s
}

func TestOutcomeHandlerWarmupMethodAndAtomicRows(t *testing.T) {
	m := New()
	if r := outcomeRequest(m, http.MethodGet); r.Code != http.StatusServiceUnavailable || r.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("warmup: %d %v", r.Code, r.Header())
	}
	for _, method := range []string{http.MethodPost, http.MethodHead, http.MethodPut} {
		if r := outcomeRequest(m, method); r.Code != http.StatusMethodNotAllowed || r.Header().Get("Allow") != http.MethodGet {
			t.Fatalf("method %s: %d %v", method, r.Code, r.Header())
		}
	}
	a, b := outcomeFixture("first"), outcomeFixture("second")
	m.ObserveOutcomes(a)
	var wg sync.WaitGroup
	wg.Go(func() {
		for range 200 {
			m.ObserveOutcomes(b)
			m.InvalidateOutcomes()
			m.ObserveOutcomes(a)
		}
	})
	for range 200 {
		r := outcomeRequest(m, http.MethodGet)
		if r.Code == http.StatusServiceUnavailable {
			continue
		}
		s := decodeOutcomeResponse(t, r)
		for _, row := range s.Sources {
			if !strings.HasPrefix(row.Name, s.Generation+"-") {
				t.Fatalf("mixed generation: %+v", s)
			}
		}
	}
	wg.Wait()
	m.InvalidateOutcomes()
	if r := outcomeRequest(m, http.MethodGet); r.Code != http.StatusServiceUnavailable {
		t.Fatalf("invalidated status = %d", r.Code)
	}
}

type heldOutcomeWriter struct {
	*httptest.ResponseRecorder
	entered chan struct{}
	release chan struct{}
}

func (w *heldOutcomeWriter) Write(p []byte) (int, error) {
	close(w.entered)
	<-w.release
	return w.ResponseRecorder.Write(p)
}

func TestOutcomeHandlerInFlightInvalidation(t *testing.T) {
	m := New()
	m.ObserveOutcomes(outcomeFixture("old"))
	w := &heldOutcomeWriter{ResponseRecorder: httptest.NewRecorder(), entered: make(chan struct{}), release: make(chan struct{})}
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.OutcomesHandler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/source-outcomes", nil))
	}()
	<-w.entered
	m.InvalidateOutcomes()
	m.ObserveOutcomes(outcomeFixture("replacement-longer-generation"))
	close(w.release)
	<-done
	if s := decodeOutcomeResponse(t, w.ResponseRecorder); s.Generation != "old" {
		t.Fatalf("in-flight response switched generation to %q", s.Generation)
	}
	if s := decodeOutcomeResponse(t, outcomeRequest(m, http.MethodGet)); s.Generation != "replacement-longer-generation" {
		t.Fatalf("new response retained generation %q", s.Generation)
	}
}

func TestOutcomeHandlerSizeAndSecrets(t *testing.T) {
	m := New()
	s := outcomeFixture("safe")
	descriptor := config.SubscriptionSource{Name: s.Sources[0].Name, URL: "https://secret.invalid/token", Body: "secret-subscription-body", HWID: "secret-hardware-id"}
	s.Sources[0].SourceID = sourceoutcome.SourceID(descriptor)
	m.ObserveOutcomes(s)
	r := outcomeRequest(m, http.MethodGet)
	decodeOutcomeResponse(t, r)
	var scrape bytes.Buffer
	m.writeMetrics(&scrape)
	for _, secret := range []string{descriptor.URL, descriptor.Body, descriptor.HWID, "raw-connection-password"} {
		if strings.Contains(r.Body.String(), secret) || strings.Contains(scrape.String(), secret) {
			t.Fatalf("secret leaked: %q", secret)
		}
	}
	if strings.Contains(scrape.String(), s.Sources[0].SourceID) {
		t.Fatal("source identity must not become a metric label")
	}
	for _, bad := range []*sourceoutcome.Snapshot{nil, outcomeFixture("invalid"), outcomeFixture("oversized")} {
		if bad != nil {
			if bad.Generation == "invalid" {
				bad.Sources[0].UsefulNodes = -1
			} else {
				bad.Sources[0].Name = strings.Repeat("x", sourceoutcome.MaxSnapshotBytes)
			}
		}
		m.ObserveOutcomes(s)
		m.ObserveOutcomes(bad)
		if got := outcomeRequest(m, http.MethodGet); got.Code != http.StatusServiceUnavailable {
			t.Fatalf("invalid replacement left endpoint available: %d", got.Code)
		}
	}
}

func TestMetricsOutcomesBeforePublication(t *testing.T) {
	m := New()
	m.ObserveOutcomes(outcomeFixture("a"))
	var before bytes.Buffer
	m.writeMetrics(&before)
	if !strings.Contains(before.String(), "stable_cycles_total 0\n") || !strings.Contains(before.String(), "stable_cycle_failures_total 0\n") {
		t.Fatal("outcome observation changed legacy counters")
	}
	m.ObserveError()
	var b bytes.Buffer
	m.writeMetrics(&b)
	text := b.String()
	for _, want := range []string{
		`stable_source_shared_useful_nodes{feed="feed",owner="crawler",source="a-useful"} 2`,
		`stable_source_evidence_complete{feed="feed",owner="crawler",source="a-useful"} 0`,
		`stable_source_evidence_complete{feed="a-zero",owner="curated",source="a-zero"} 1`,
		`stable_source_outcome_state{feed="feed",owner="crawler",source="a-useful",state="useful"} 1`,
		`stable_source_outcome_state{feed="feed",owner="crawler",source="a-useful",state="unknown"} 0`,
		`stable_source_outcome_state{feed="feed",owner="crawler",source="a-useful",state="zero"} 0`,
		`stable_source_outcome_state{feed="a-zero",owner="curated",source="a-zero",state="zero"} 1`,
		`stable_source_outcome_state{feed="a-zero",owner="curated",source="a-zero",state="unknown"} 0`,
		`stable_source_outcome_state{feed="a-zero",owner="curated",source="a-zero",state="useful"} 0`,
		`stable_source_outcome_state{feed="a-unknown",owner="curated",source="a-unknown",state="unknown"} 1`,
		`stable_source_outcome_state{feed="a-unknown",owner="curated",source="a-unknown",state="useful"} 0`,
		`stable_source_outcome_state{feed="a-unknown",owner="curated",source="a-unknown",state="zero"} 0`,
		"stable_source_outcome_completed_timestamp_seconds 1.70000006e+09",
		"stable_cycles_total 1\n", "stable_cycle_failures_total 1\n",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %s in %s", want, text)
		}
	}
	if strings.Contains(text, "stable_last_success_timestamp_seconds") {
		t.Fatal("outcomes must not manufacture a publication timestamp")
	}
	if count := strings.Count(text, "\nstable_source_outcome_state{"); count != 9 {
		t.Fatalf("state sample count = %d, want 9", count)
	}
}

func TestMetricsOutcomeLabelCollision(t *testing.T) {
	for _, tc := range []struct {
		name         string
		states       []sourceoutcome.State
		counts       []int
		complete     []bool
		wantCount    int
		wantComplete int
		wantState    string
	}{
		{"useful", []sourceoutcome.State{sourceoutcome.Useful, sourceoutcome.Useful, sourceoutcome.Unknown}, []int{2, 3, 0}, []bool{true, true, false}, 5, 0, "useful"},
		{"zero", []sourceoutcome.State{sourceoutcome.Zero, sourceoutcome.Zero, sourceoutcome.Zero}, []int{0, 0, 0}, []bool{true, true, true}, 0, 1, "zero"},
		{"unknown", []sourceoutcome.State{sourceoutcome.Zero, sourceoutcome.Unknown, sourceoutcome.Zero}, []int{0, 0, 0}, []bool{true, false, true}, 0, 0, "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := New()
			s := outcomeFixture("collision")
			for i := range s.Sources {
				s.Sources[i].Name = "same\"\n\\"
				s.Sources[i].Feed = ""
				s.Sources[i].Managed = false
				s.Sources[i].State, s.Sources[i].UsefulNodes, s.Sources[i].Complete = tc.states[i], tc.counts[i], tc.complete[i]
			}
			// Explicit and fallback feeds are the same rendered tuple.
			s.Sources[1].Feed = s.Sources[1].Name
			m.ObserveOutcomes(s)
			got := decodeOutcomeResponse(t, outcomeRequest(m, http.MethodGet))
			if len(got.Sources) != 3 || got.Sources[0].SourceID == got.Sources[1].SourceID {
				t.Fatal("JSON descriptors were aggregated")
			}
			var b bytes.Buffer
			m.writeMetrics(&b)
			labels := `feed="same\"\n\\",owner="curated",source="same\"\n\\"`
			for _, want := range []string{
				fmt.Sprintf("stable_source_shared_useful_nodes{%s} %d\n", labels, tc.wantCount),
				fmt.Sprintf("stable_source_evidence_complete{%s} %d\n", labels, tc.wantComplete),
				fmt.Sprintf("stable_source_outcome_state{%s,state=%q} 1\n", labels, tc.wantState),
			} {
				if !strings.Contains(b.String(), want) {
					t.Errorf("missing %q in %s", want, b.String())
				}
			}
			if strings.Count(b.String(), "\nstable_source_outcome_state{") != 3 || strings.Count(b.String(), "\nstable_source_shared_useful_nodes{") != 1 {
				t.Fatal("colliding descriptors emitted duplicate samples")
			}
		})
	}
}

func TestMetricsOutcomeInvalidation(t *testing.T) {
	m := New()
	m.ObserveOutcomes(outcomeFixture("old"))
	m.InvalidateOutcomes()
	var b bytes.Buffer
	m.writeMetrics(&b)
	for _, family := range []string{"stable_source_shared_useful_nodes", "stable_source_evidence_complete", "stable_source_outcome_state", "stable_source_outcome_completed_timestamp_seconds"} {
		if strings.Contains(b.String(), family) {
			t.Fatalf("invalidated family still present: %s", family)
		}
	}
	m.ObserveOutcomes(outcomeFixture("new"))
	if s := decodeOutcomeResponse(t, outcomeRequest(m, http.MethodGet)); s.Generation != "new" {
		t.Fatalf("generation = %q", s.Generation)
	}
}
