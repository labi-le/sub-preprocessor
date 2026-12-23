package stable

import (
	"context"
	"testing"

	mihomo "github.com/metacubex/mihomo/constant"
	"github.com/rs/zerolog"
)

func evidenceForSurvivors(survivors []Survivor) *gateEvidence {
	entries := make([]Entry, len(survivors))
	for i := range survivors {
		entries[i] = survivors[i].Entry
	}
	e := newGateEvidence(entries)
	e.expectFilters(1)
	for _, s := range survivors {
		e.record(s.Label, ConnectionPassed)
	}
	return e
}

func TestFilterEvidenceExpectedGates(t *testing.T) {
	e := newGateEvidence([]Entry{{Label: "node"}})
	e.record("node", ConnectionPassed)
	assertGateVerdicts(t, e, ConnectionPassed)
	e.expectFilters(2)
	e.record("node", ConnectionPassed)
	assertGateVerdicts(t, e, ConnectionUnknown)
	e.record("node", ConnectionPassed)
	assertGateVerdicts(t, e, ConnectionPassed)

	filters := buildNodeFilters([]string{"claude", "claude"}, oneNodeProber{}, nil, zerolog.Nop())
	if len(filters) != 2 {
		t.Fatalf("duplicate requested gates collapsed: %d", len(filters))
	}
}

func filterEvidenceFixture(labels ...string) ([]Survivor, map[string][]mihomo.Proxy, *gateEvidence) {
	entries := make([]Entry, len(labels))
	survivors := make([]Survivor, len(labels))
	proxies := make(map[string][]mihomo.Proxy, len(labels))
	for i, label := range labels {
		entries[i] = Entry{Label: label}
		survivors[i] = Survivor{Entry: entries[i]}
		proxies[label] = []mihomo.Proxy{&labelProxy{name: label}}
	}
	e := newGateEvidence(entries)
	e.expectFilters(1)
	for _, label := range labels {
		e.record(label, ConnectionPassed)
	}
	return survivors, proxies, e
}

func assertGateVerdicts(t *testing.T, e *gateEvidence, want ...ConnectionVerdict) {
	t.Helper()
	got := e.finish()
	if len(got) != len(want) {
		t.Fatalf("verdict count = %d, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("verdict[%d] = %v, want %v", i, got[i], want[i])
		}
	}
}

func TestFilterEvidenceTrustedFailureAfterUnknown(t *testing.T) {
	e := newGateEvidence([]Entry{{Label: "failed"}, {Label: "unknown"}, {Label: "unvisited"}, {Label: "pass"}})
	e.expectFilters(1)
	e.record("failed", ConnectionUnknown)
	e.record("failed", ConnectionFailed)
	e.record("failed", ConnectionPassed)
	e.record("unknown", ConnectionUnknown)
	e.record("unknown", ConnectionPassed)
	e.record("pass", ConnectionPassed)
	assertGateVerdicts(t, e, ConnectionFailed, ConnectionUnknown, ConnectionUnknown, ConnectionUnknown)
	e.record("pass", ConnectionPassed)
	assertGateVerdicts(t, e, ConnectionFailed, ConnectionUnknown, ConnectionUnknown, ConnectionPassed)
}

func TestFilterEvidenceUnverifiedDisabledAndMissingCapability(t *testing.T) {
	for _, name := range []string{"unverified", "disabled", "gemini", "claude", "chatgpt", "tidal", "deepl", "bandwidth"} {
		t.Run(name, func(t *testing.T) {
			s, p, e := filterEvidenceFixture("node")
			var f NodeFilter
			switch name {
			case "unverified":
				f = &apiFilter{check: func(context.Context, []mihomo.Proxy) map[string]APIOutcome {
					return map[string]APIOutcome{"node": {Reachable: true}}
				}, logger: zerolog.Nop()}
			case "disabled":
				f = &apiFilter{enabled: func() bool { return false }, logger: zerolog.Nop()}
			default:
				fs := buildNodeFilters([]string{name}, oneNodeProber{}, nil, zerolog.Nop())
				if len(fs) != 1 {
					t.Fatalf("requested gate disappeared: %d", len(fs))
				}
				f = fs[0]
			}
			kept, _ := f.apply(context.Background(), s, p, e)
			if len(kept) != 1 {
				t.Fatal("publication survivor lost")
			}
			assertGateVerdicts(t, e, ConnectionUnknown)
		})
	}
}

func TestFilterEvidenceMissingAdapterAndOutcome(t *testing.T) {
	s, p, e := filterEvidenceFixture("pass", "adapter", "absent", "refused", "unreachable")
	delete(p, "adapter")
	f := &apiFilter{logger: zerolog.Nop(), check: func(context.Context, []mihomo.Proxy) map[string]APIOutcome {
		return map[string]APIOutcome{"pass": {Reachable: true, Verified: true}, "adapter": {Reachable: true, Verified: true}, "refused": {Reachable: true, Verified: true, Blocked: true}, "unreachable": {}}
	}}
	kept, _ := f.apply(context.Background(), s, p, e)
	if len(kept) != 2 {
		t.Fatalf("publication kept %d, want 2", len(kept))
	}
	assertGateVerdicts(t, e, ConnectionPassed, ConnectionUnknown, ConnectionUnknown, ConnectionFailed, ConnectionFailed)
}

func TestFilterEvidenceStrictAndNonStrictBreaker(t *testing.T) {
	for _, strict := range []bool{false, true} {
		s, p, e := filterEvidenceFixture("a", "b", "c")
		f := &apiFilter{requireVerified: strict, logger: zerolog.Nop(), check: func(context.Context, []mihomo.Proxy) map[string]APIOutcome {
			return map[string]APIOutcome{"a": {Blocked: true, Verified: true}, "b": {}, "c": {}}
		}}
		kept, rep := f.apply(context.Background(), s, p, e)
		want := 3
		if strict {
			want = 0
		}
		if len(kept) != want || rep.State != FilterTripped {
			t.Fatalf("strict=%v kept=%d report=%+v", strict, len(kept), rep)
		}
		assertGateVerdicts(t, e, ConnectionUnknown, ConnectionUnknown, ConnectionUnknown)
	}
	// A strict unverified drop is unknown even in a trusted mixed batch.
	s, p, e := filterEvidenceFixture("pass", "uncertain")
	f := &apiFilter{requireVerified: true, logger: zerolog.Nop(), check: func(context.Context, []mihomo.Proxy) map[string]APIOutcome {
		return map[string]APIOutcome{"pass": {Reachable: true, Verified: true}, "uncertain": {Reachable: true}}
	}}
	kept, _ := f.apply(context.Background(), s, p, e)
	if len(kept) != 1 {
		t.Fatal("strict uncertainty must still drop")
	}
	assertGateVerdicts(t, e, ConnectionPassed, ConnectionUnknown)
}

func TestFilterEvidenceBandwidthThresholdAndMissing(t *testing.T) {
	for _, minimum := range []int{10, 0} {
		s, p, e := filterEvidenceFixture("below", "equal", "above", "failed", "absent")
		f := &bandwidthFilter{minMbps: minimum, logger: zerolog.Nop(), check: func(context.Context, []mihomo.Proxy) map[string]BandwidthOutcome {
			return map[string]BandwidthOutcome{"below": {Reachable: true, Mbps: 9}, "equal": {Reachable: true, Mbps: 10}, "above": {Reachable: true, Mbps: 11}, "failed": {}}
		}}
		kept, _ := f.apply(context.Background(), s, p, e)
		below, count := ConnectionFailed, 2
		if minimum == 0 {
			below, count = ConnectionPassed, 3
		}
		if len(kept) != count {
			t.Fatalf("min=%d kept=%d", minimum, len(kept))
		}
		assertGateVerdicts(t, e, below, ConnectionPassed, ConnectionPassed, ConnectionFailed, ConnectionUnknown)
	}
}

func TestFilterEvidenceCancellationAndBandwidthBreaker(t *testing.T) {
	for _, strict := range []bool{false, true} {
		s, p, e := filterEvidenceFixture("node")
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		f := &apiFilter{requireVerified: strict, logger: zerolog.Nop(), check: func(context.Context, []mihomo.Proxy) map[string]APIOutcome {
			return map[string]APIOutcome{"node": {Verified: true, Blocked: true}}
		}}
		f.apply(ctx, s, p, e)
		assertGateVerdicts(t, e, ConnectionUnknown)
	}
	for _, cancelled := range []bool{false, true} {
		s, p, e := filterEvidenceFixture("a", "b", "c")
		ctx, cancel := context.WithCancel(context.Background())
		if cancelled {
			cancel()
		}
		f := &bandwidthFilter{logger: zerolog.Nop(), check: func(context.Context, []mihomo.Proxy) map[string]BandwidthOutcome {
			return map[string]BandwidthOutcome{"a": {}, "b": {}, "c": {}}
		}}
		kept, _ := f.apply(ctx, s, p, e)
		cancel()
		if len(kept) != 3 {
			t.Fatal("batch publication changed")
		}
		assertGateVerdicts(t, e, ConnectionUnknown, ConnectionUnknown, ConnectionUnknown)
	}
}
