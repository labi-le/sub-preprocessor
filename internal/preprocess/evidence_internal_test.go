package preprocess

import (
	"context"
	"errors"
	"net/netip"
	"regexp"
	"strings"
	"testing"

	"domains.lst/sub-preprocessor/internal/asn"
	"domains.lst/sub-preprocessor/internal/fetch"
	"domains.lst/sub-preprocessor/internal/filter"
	"domains.lst/sub-preprocessor/internal/geofeed"
	"domains.lst/sub-preprocessor/internal/subscription"
)

func TestPreprocessEvidenceEmptyFetchAndJunk(t *testing.T) {
	original := loadSubscription
	t.Cleanup(func() { loadSubscription = original })
	for _, body := range []string{"", " \n", "W10=", "[]", `{"outbounds":[]}`, `{"outbounds":[{"protocol":"freedom"}]}`} {
		t.Run("empty/"+body, func(t *testing.T) {
			loadSubscription = func(context.Context, fetch.SubscriptionURL, string) ([]byte, subscription.DecodeEvidence, error) {
				out, ev := subscription.NormalizeForParsing([]byte(body))
				return out, ev, nil
			}
			p := newInlineProcessor()
			p.resolver = nil // Successful empty must not acquire a resolver map.
			nodes, stats, err := p.FilterNodes(t.Context(), FilterRequest{SubscriptionURL: "https://example.com/sub", AllowedCountries: filter.All()})
			if err != nil || len(nodes) != 0 || stats.Evidence != (SourceEvidence{Decoded: true, Complete: true, Empty: true}) {
				t.Fatalf("empty: nodes=%v evidence=%+v err=%v", nodes, stats.Evidence, err)
			}
		})
	}
	loadSubscription = func(context.Context, fetch.SubscriptionURL, string) ([]byte, subscription.DecodeEvidence, error) {
		out, ev := subscription.NormalizeForParsing([]byte(`{"outbounds":[{"protocol":"vless","settings":{"vnext":[{"address":"192.0.2.1","port":443,"users":[{"id":"u"}]}]}},{"protocol":"unsupported"}]}`))
		return out, ev, nil
	}
	nodes, partial, partialErr := newInlineProcessor().FilterNodes(t.Context(), FilterRequest{SubscriptionURL: "https://example.com/sub", AllowedCountries: filter.All()})
	if partialErr != nil || len(nodes) != 1 || !nodes[0].Verified || partial.Evidence.Complete || partial.Evidence.Unknown == 0 {
		t.Fatalf("fetched conversion loss: nodes=%v evidence=%+v err=%v", nodes, partial.Evidence, partialErr)
	}
	loadSubscription = func(context.Context, fetch.SubscriptionURL, string) ([]byte, subscription.DecodeEvidence, error) {
		return nil, subscription.DecodeEvidence{}, errors.New("fetch failed")
	}
	_, stats, err := newInlineProcessor().FilterNodes(t.Context(), FilterRequest{SubscriptionURL: "https://example.com/sub", AllowedCountries: filter.All()})
	if err == nil || stats.Evidence.Decoded || stats.Evidence.Complete || stats.Evidence.Empty || stats.Evidence.Unknown == 0 {
		t.Fatalf("fetch failure: %+v, %v", stats.Evidence, err)
	}
	for _, body := range []string{"{}", "<html>no subscription</html>", "garbage", "vmess://broken"} {
		_, bodyStats, bodyErr := newInlineProcessor().FilterNodes(t.Context(), FilterRequest{Body: []byte(body), AllowedCountries: filter.All()})
		if bodyErr == nil || bodyStats.Evidence.Complete || bodyStats.Evidence.Empty || bodyStats.Evidence.Unknown == 0 {
			t.Fatalf("invalid %q: %+v, %v", body, bodyStats.Evidence, bodyErr)
		}
	}
}

type evidenceASNResolver struct{ failed netip.Addr }

func (r evidenceASNResolver) Resolve(_ context.Context, ip netip.Addr) (asn.Result, error) {
	if ip == r.failed {
		return asn.Result{}, errors.New("lookup unavailable")
	}
	return asn.Result{Name: "denied-provider", Country: geofeed.CountryCode{'D', 'E'}}, nil
}

type evidenceBlockedHost struct{}

func (evidenceBlockedHost) Blocked(string) bool { return true }

func evidenceNodeContext(ips ...netip.Addr) *PipelineContext {
	stats := &Stats{Evidence: SourceEvidence{Decoded: true, Complete: true}}
	return &PipelineContext{
		sink: &sliceSink{}, Stats: stats, Evidence: &stats.Evidence, Allowed: filter.All(),
		Resolved: map[string][]netip.Addr{"node.example": ips},
	}
}

func TestPreprocessEvidenceSelectedIPVerification(t *testing.T) {
	t.Parallel()
	a, b := netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("198.51.100.1")
	node := subscription.Node{Raw: "vless://u@node.example:443", Server: "node.example", Port: "443"}
	for _, tc := range []struct {
		name                    string
		ips                     []netip.Addr
		filters                 []Filter
		kept, rejected, unknown int
		verified                bool
	}{
		{"selected uncertainty", []netip.Addr{a, b}, []Filter{&ASNFilter{resolver: evidenceASNResolver{a}}}, 1, 0, 1, false},
		{"unselected uncertainty", []netip.Addr{b, a}, []Filter{&ASNFilter{resolver: evidenceASNResolver{a}}}, 1, 0, 0, true},
		{"later trusted rejection", []netip.Addr{a}, []Filter{&ASNFilter{resolver: evidenceASNResolver{a}}, NewCIDRFilter(staticCIDR(mustCIDRSet(t, "203.0.113.0/24")))}, 0, 1, 0, false},
		{"all addresses judged", []netip.Addr{a, b}, []Filter{&ASNFilter{resolver: evidenceASNResolver{a}, patterns: []*regexp.Regexp{regexp.MustCompile("denied")}}, NewCIDRFilter(staticCIDR(mustCIDRSet(t, "203.0.113.0/24")))}, 0, 1, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pc := evidenceNodeContext(tc.ips...)
			p := &Processor{filters: tc.filters}
			p.processNode(t.Context(), node, pc)
			if len(pc.sink.nodes) != tc.kept || pc.Evidence.ConclusiveRejected != tc.rejected || pc.Evidence.Unknown != tc.unknown || pc.Evidence.Complete != (tc.unknown == 0) {
				t.Fatalf("nodes=%v evidence=%+v", pc.sink.nodes, pc.Evidence)
			}
			if tc.kept > 0 && pc.sink.nodes[0].Verified != tc.verified {
				t.Fatalf("selected verification = %v", pc.sink.nodes[0].Verified)
			}
			// Reusing the context must clear the previous node's IP uncertainty.
			p.filters = nil
			p.processNode(t.Context(), node, pc)
			if !pc.sink.nodes[len(pc.sink.nodes)-1].Verified {
				t.Fatal("uncertainty leaked into the next node")
			}
		})
	}
}

func TestPreprocessEvidenceDeferredURIValidation(t *testing.T) {
	original := loadSubscription
	t.Cleanup(func() { loadSubscription = original })
	const body = "vless://u@192.0.2.1:443\nvmess://broken\nvless://\njunk"
	loadSubscription = func(context.Context, fetch.SubscriptionURL, string) ([]byte, subscription.DecodeEvidence, error) {
		out, ev := subscription.NormalizeForParsing([]byte(body))
		return out, ev, nil
	}
	for _, req := range []FilterRequest{
		{Body: []byte(body), AllowedCountries: filter.All()},
		{SubscriptionURL: "https://example.com/sub", AllowedCountries: filter.All()},
	} {
		nodes, stats, err := newInlineProcessor().FilterNodes(t.Context(), req)
		if err != nil || len(nodes) != 1 || !nodes[0].Verified {
			t.Fatalf("survivors=%v err=%v", nodes, err)
		}
		if stats.Total != 1 || stats.Kept != 1 || stats.Unsupported != 2 {
			t.Fatalf("legacy accounting=%+v", stats)
		}
		if !stats.Evidence.Decoded || stats.Evidence.Complete || stats.Evidence.Empty || stats.Evidence.Unknown != 3 {
			t.Fatalf("deferred rejection evidence=%+v", stats.Evidence)
		}
	}
}

func TestPreprocessEvidenceMissingASNName(t *testing.T) {
	t.Parallel()
	ip := netip.MustParseAddr("192.0.2.1")
	node := subscription.Node{Raw: "vless://u@node.example:443", Server: "node.example", Port: "443"}
	for _, tc := range []struct {
		name     string
		patterns bool
		reject   bool
	}{
		{"required name missing", true, false},
		{"later trusted rejection", true, true},
		{"no name requirement", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			asnFilter := &ASNFilter{resolver: &fakeASNResolver{results: map[netip.Addr]asn.Result{
				ip: {Country: geofeed.CountryCode{'D', 'E'}},
			}}}
			if tc.patterns {
				asnFilter.patterns = []*regexp.Regexp{regexp.MustCompile("denied")}
			}
			p := &Processor{filters: []Filter{asnFilter}}
			if tc.reject {
				p.filters = append(p.filters, NewCIDRFilter(staticCIDR(mustCIDRSet(t, "198.51.100.0/24"))))
			}
			pc := evidenceNodeContext(ip)
			p.processNode(t.Context(), node, pc)
			if tc.reject {
				if len(pc.sink.nodes) != 0 || pc.Evidence.ConclusiveRejected != 1 || pc.Evidence.Unknown != 0 || !pc.Evidence.Complete {
					t.Fatalf("trusted refusal: nodes=%v evidence=%+v", pc.sink.nodes, pc.Evidence)
				}
				return
			}
			if len(pc.sink.nodes) != 1 || pc.sink.nodes[0].Verified == tc.patterns || pc.Evidence.Complete == tc.patterns || (pc.Evidence.Unknown > 0) != tc.patterns {
				t.Fatalf("missing name: nodes=%v evidence=%+v", pc.sink.nodes, pc.Evidence)
			}
		})
	}
}

func TestPreprocessEvidenceDNSCacheAndPolicyDrops(t *testing.T) {
	t.Parallel()
	a := netip.MustParseAddr("192.0.2.1")
	node := subscription.Node{Raw: "vless://u@node.example:443", Server: "node.example", Port: "443"}
	for _, tc := range []struct {
		name                    string
		ips                     []netip.Addr
		blocked                 bool
		filters                 []Filter
		allowed, denied         filter.CountrySet
		unknown, rejected, kept int
	}{
		{"DNS failure", nil, false, nil, filter.All(), filter.CountrySet{}, 1, 0, 0},
		{"host cache", []netip.Addr{a}, true, nil, filter.All(), filter.CountrySet{}, 1, 0, 0},
		{"CIDR policy", []netip.Addr{a}, false, []Filter{NewCIDRFilter(staticCIDR(mustCIDRSet(t, "198.51.100.0/24")))}, filter.All(), filter.CountrySet{}, 0, 1, 0},
		{"missing country allow", []netip.Addr{a}, false, []Filter{NewGeofeedFilter()}, filter.ParseAllowed("DE"), filter.CountrySet{}, 1, 0, 0},
		{"missing country deny", []netip.Addr{a}, false, []Filter{NewGeofeedFilter()}, filter.All(), filter.ParseAllowed("DE"), 1, 0, 1},
		{"country no-op", []netip.Addr{a}, false, []Filter{NewGeofeedFilter()}, filter.All(), filter.CountrySet{}, 0, 0, 1},
		{"missing country before trusted drop", []netip.Addr{a}, false, []Filter{NewGeofeedFilter(), NewCIDRFilter(staticCIDR(mustCIDRSet(t, "198.51.100.0/24")))}, filter.All(), filter.ParseAllowed("DE"), 0, 1, 0},
		{"known ASN country rejection", []netip.Addr{a}, false, []Filter{&ASNFilter{resolver: evidenceASNResolver{}}}, filter.ParseAllowed("FI"), filter.CountrySet{}, 0, 1, 0},
		{"known ASN name rejection", []netip.Addr{a}, false, []Filter{&ASNFilter{resolver: evidenceASNResolver{}, patterns: []*regexp.Regexp{regexp.MustCompile("denied")}}}, filter.All(), filter.CountrySet{}, 0, 1, 0},
		{"unjudged removed IP survives later refusal", []netip.Addr{a, netip.MustParseAddr("198.51.100.1")}, false, []Filter{&ASNFilter{resolver: &fakeASNResolver{results: map[netip.Addr]asn.Result{netip.MustParseAddr("198.51.100.1"): {Country: geofeed.CountryCode{'D', 'E'}}}}}, NewCIDRFilter(staticCIDR(mustCIDRSet(t, "203.0.113.0/24")))}, filter.ParseAllowed("DE"), filter.CountrySet{}, 1, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pc := evidenceNodeContext(tc.ips...)
			pc.Allowed, pc.Denied = tc.allowed, tc.denied
			p := &Processor{filters: tc.filters}
			if tc.blocked {
				p.blocklist = evidenceBlockedHost{}
			}
			p.processNode(t.Context(), node, pc)
			if pc.Evidence.Unknown != tc.unknown || pc.Evidence.ConclusiveRejected != tc.rejected || len(pc.sink.nodes) != tc.kept || pc.Evidence.Complete != (tc.unknown == 0) {
				t.Fatalf("nodes=%v evidence=%+v", pc.sink.nodes, pc.Evidence)
			}
		})
	}
	for _, tc := range []struct {
		body                    string
		rejected, unknown, kept int
	}{
		{"vless://u@[2001:db8::1]:443", 1, 0, 0},
		{"vless://u@192.0.2.1:443\njunk", 0, 1, 1},
		{`{"outbounds":[{"protocol":"vless","settings":{"vnext":[{"address":"192.0.2.1","port":443,"users":[{"id":"u"}]}]}},{"protocol":"unknown"}]}`, 0, 1, 1},
	} {
		nodes, stats, err := newInlineProcessor().FilterNodes(t.Context(), FilterRequest{Body: []byte(tc.body), AllowedCountries: filter.All()})
		if err != nil || len(nodes) != tc.kept || stats.Evidence.ConclusiveRejected != tc.rejected || stats.Evidence.Unknown < tc.unknown || stats.Evidence.Complete != (tc.unknown == 0) {
			t.Fatalf("body %q: nodes=%v evidence=%+v err=%v", tc.body, nodes, stats.Evidence, err)
		}
		if len(nodes) > 0 && !nodes[0].Verified {
			t.Fatal("partial decode erased a verified survivor")
		}
	}
}

func TestPreprocessEvidenceInterruptedAndOversized(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, body := range []string{"[]", "vless://u@192.0.2.1:443"} {
		_, stats, err := newInlineProcessor().FilterNodes(ctx, FilterRequest{Body: []byte(body), AllowedCountries: filter.All()})
		if !errors.Is(err, context.Canceled) || stats.Evidence.Complete || stats.Evidence.Unknown == 0 {
			t.Fatalf("cancelled: %+v, %v", stats.Evidence, err)
		}
	}
	_, stats, err := newInlineProcessor().FilterNodes(t.Context(), FilterRequest{Body: []byte(strings.Repeat("vless://u@192.0.2.1:443\n", maxSubscriptionNodes+1)), AllowedCountries: filter.All()})
	if !errors.Is(err, ErrTooManyNodes) || stats.Evidence.Complete || stats.Evidence.Unknown == 0 || stats.Total != 0 {
		t.Fatalf("oversized: %+v, %v", stats, err)
	}
}
