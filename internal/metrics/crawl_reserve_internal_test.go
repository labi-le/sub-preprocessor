package metrics

import (
	"maps"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func reserveExposition() string {
	r := httptest.NewRecorder()
	CrawlHandler().ServeHTTP(r, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	var lines []string
	for line := range strings.SplitSeq(r.Body.String(), "\n") {
		if strings.HasPrefix(line, "stable_crawl_source_") {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n")
}

func TestReserveMetricsAtomicSnapshot(t *testing.T) {
	previous := reserveSnapshot.Swap(nil)
	t.Cleanup(func() { reserveSnapshot.Store(previous) })
	if got := reserveExposition(); got != "" {
		t.Fatalf("uninitialized state fabricated gauges: %s", got)
	}
	a := ReserveStats{Active: 4, Reserved: 3, Trial: 2, Pending: 1, ObservedAt: time.Unix(1700000000, 0)}
	ObserveReserve(a)
	parse := func(body string) map[string]float64 { return parseReserveSamples(t, body) }
	wantA := map[string]float64{
		`stable_crawl_source_lifecycle_sources{state="active"}`:   4,
		`stable_crawl_source_lifecycle_sources{state="reserved"}`: 3,
		`stable_crawl_source_lifecycle_sources{state="trial"}`:    2,
		"stable_crawl_source_transitions_pending":                 1,
		"stable_crawl_source_state_timestamp_seconds":             1700000000,
	}
	if got := parse(reserveExposition()); !maps.Equal(got, wantA) {
		t.Fatalf("snapshot = %v, want %v", got, wantA)
	}
	b := ReserveStats{Active: 40, Reserved: 30, Trial: 20, Pending: 10, ObservedAt: time.Unix(1700000010, 0)}
	ObserveReserve(b)
	wantB := map[string]float64{
		`stable_crawl_source_lifecycle_sources{state="active"}`:   40,
		`stable_crawl_source_lifecycle_sources{state="reserved"}`: 30,
		`stable_crawl_source_lifecycle_sources{state="trial"}`:    20,
		"stable_crawl_source_transitions_pending":                 10,
		"stable_crawl_source_state_timestamp_seconds":             1700000010,
	}
	withdrawn := Crawl.SourcesWithdrawn.Load()
	var wg sync.WaitGroup
	wg.Go(func() {
		for range 500 {
			ObserveReserve(a)
			ObserveReserve(b)
		}
	})
	for range 500 {
		if got := parse(reserveExposition()); !maps.Equal(got, wantA) && !maps.Equal(got, wantB) {
			t.Errorf("mixed snapshot: %v", got)
			break
		}
	}
	wg.Wait()
	ObserveReserve(a)
	ObserveReserve(a)
	if got := parse(reserveExposition()); !maps.Equal(got, wantA) || Crawl.SourcesWithdrawn.Load() != withdrawn {
		t.Fatalf("replay changed counts or historical counter: %v", got)
	}
}

func parseReserveSamples(t *testing.T, body string) map[string]float64 {
	t.Helper()
	values := make(map[string]float64)
	for line := range strings.SplitSeq(body, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			t.Fatalf("invalid sample: %q", line)
		}
		value, err := strconv.ParseFloat(fields[1], 64)
		if err != nil {
			t.Fatalf("invalid sample value: %v", err)
		}
		if _, exists := values[fields[0]]; exists {
			t.Fatalf("duplicate sample: %q", line)
		}
		values[fields[0]] = value
	}
	return values
}

func TestReserveMetricsNoPrivateIdentifiers(t *testing.T) {
	previous := reserveSnapshot.Load()
	t.Cleanup(func() { reserveSnapshot.Store(previous) })
	ObserveReserve(ReserveStats{Active: 1, ObservedAt: time.Unix(1700000000, 0)})
	for line := range strings.SplitSeq(reserveExposition(), "\n") {
		metric := strings.Fields(line)[0]
		if strings.Contains(metric, "{") && metric != "stable_crawl_source_lifecycle_sources{state=\"active\"}" && metric != "stable_crawl_source_lifecycle_sources{state=\"reserved\"}" && metric != "stable_crawl_source_lifecycle_sources{state=\"trial\"}" {
			t.Fatalf("unexpected label cardinality: %s", line)
		}
	}
}
