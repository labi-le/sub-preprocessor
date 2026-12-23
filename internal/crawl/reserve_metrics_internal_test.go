package crawl

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"domains.lst/sub-preprocessor/internal/metrics"
)

func TestReserveMetricsDurableObservation(t *testing.T) {
	read := func() string {
		r := httptest.NewRecorder()
		metrics.CrawlHandler().ServeHTTP(r, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		return r.Body.String()
	}
	now := time.Unix(1700000000, 0)
	src := source{Name: "private-name", URL: "https://example.com/sub?token=synthetic", HWID: "synthetic-hwid", Managed: true}
	s := state{SchemaVersion: lifecycleSchemaVersion, Sources: map[string]reserveRecord{
		"private-identity": {Descriptor: src, SourceID: "private-identity", Lifecycle: sourceReserved, Pending: &transitionIntent{Expected: src, Desired: src}},
	}}
	s.observeReserve(now)
	before := read()
	for _, expected := range []string{
		"stable_crawl_source_lifecycle_sources{state=\"reserved\"} 1\n",
		"stable_crawl_source_transitions_pending 1\n",
	} {
		if !strings.Contains(before, expected) {
			t.Fatalf("missing durable gauge %q", expected)
		}
	}
	foundTimestamp := false
	for line := range strings.SplitSeq(before, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 || fields[0] != "stable_crawl_source_state_timestamp_seconds" {
			continue
		}
		value, err := strconv.ParseFloat(fields[1], 64)
		if err != nil || value != float64(now.Unix()) {
			t.Fatalf("invalid durable timestamp: %q", line)
		}
		foundTimestamp = true
	}
	if !foundTimestamp {
		t.Fatal("missing durable timestamp")
	}
	for _, private := range []string{src.Name, src.URL, src.HWID, "private-identity", "token=", "generation="} {
		if strings.Contains(before, private) {
			t.Fatalf("private descriptor leaked: %q", private)
		}
	}
	for _, invalid := range []state{
		{SchemaVersion: lifecycleSchemaVersion, loadFailed: true},
		{SchemaVersion: lifecycleSchemaVersion, dirty: true},
		{SchemaVersion: 0},
	} {
		invalid.observeReserve(now.Add(time.Hour))
		if got := read(); got != before {
			t.Fatal("unreadable or uncommitted state replaced durable metrics")
		}
	}
	s.observeReserve(now)
	if got := read(); got != before {
		t.Fatal("replay changed lifecycle metrics or historical counters")
	}
}
