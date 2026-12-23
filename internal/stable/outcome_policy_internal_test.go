package stable

import (
	"testing"
	"time"

	"github.com/rs/zerolog"

	"domains.lst/sub-preprocessor/internal/config"
	"domains.lst/sub-preprocessor/internal/sourceoutcome"
)

func TestOutcomePolicyRelevantChanges(t *testing.T) {
	base := config.Config{}
	base.Filters = []config.FilterConfig{{Type: config.FilterBandwidth, MinMbps: new(10)}, {Type: config.FilterGemini}, {Type: config.FilterCIDR, URLs: []string{"https://example.org/list"}}}
	key := policyKey(base, "secret-a")
	if policyKey(base, "secret-a") != key {
		t.Fatal("identical effective policy produced a different key")
	}
	cases := map[string]func(*config.Config){
		"probe timeout":  func(c *config.Config) { c.Subscriptions.Check.Timeout = time.Second },
		"source timeout": func(c *config.Config) { c.Subscriptions.Check.SourceTimeout = time.Second },
		"fetch timeout":  func(c *config.Config) { c.Fetch.Timeout = time.Second },
		"DNS":            func(c *config.Config) { c.Resolver.Address = "127.0.0.1:53" },
		"geo":            func(c *config.Config) { c.Geo.DBIP.URL = "https://example.org/db" },
		"ASN":            func(c *config.Config) { c.Geo.ASN.Timeout = time.Second },
		"CIDR":           func(c *config.Config) { c.Filters[2].URLs = []string{"https://example.org/other"} },
		"threshold":      func(c *config.Config) { c.Filters[0].MinMbps = new(20) },
		"order":          func(c *config.Config) { c.Filters[0], c.Filters[1] = c.Filters[1], c.Filters[0] },
		"annotation": func(c *config.Config) {
			c.Annotate = []config.AnnotateSpec{{Tag: "GEO", Providers: []string{config.ProviderDBIP}}}
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			next := base
			next.Filters = append([]config.FilterConfig(nil), base.Filters...)
			change(&next)
			nextKey := policyKey(next, "secret-a")
			if nextKey == key {
				t.Fatal("effective policy change retained key")
			}
			c := newCheckerWithEpoch(CheckerSpec{PolicyKey: key}, nil, nil, nil, NewHolder(), "", zerolog.Nop(), nil, "test")
			before := c.spec.Load().ConfigGeneration
			c.Reconfigure(CheckerSpec{PolicyKey: nextKey}, nil)
			if c.spec.Load().ConfigGeneration == before {
				t.Fatal("policy revision unchanged")
			}
		})
	}
	if policyKey(base, "secret-b") == key {
		t.Fatal("resolved secret omitted")
	}
	c := newCheckerWithEpoch(CheckerSpec{PolicyKey: key}, nil, nil, nil, NewHolder(), "", zerolog.Nop(), nil, "test")
	before := c.spec.Load().ConfigGeneration
	c.Reconfigure(CheckerSpec{PolicyKey: policyKey(base, "secret-b")}, nil)
	if c.spec.Load().ConfigGeneration == before {
		t.Fatal("secret rotation retained policy revision")
	}
	next := base
	next.Subscriptions.Sources = []config.SubscriptionSource{{Name: "a", URL: "https://a.example"}}
	next.Subscriptions.Interval = time.Hour
	next.Subscriptions.SnapshotPath = "other"
	next.Server.Listen = ":1234"
	next.Log.Level = "debug"
	if policyKey(next, "secret-a") != key {
		t.Fatal("publication/source settings changed policy")
	}
	a := next.Subscriptions.Sources[0]
	b := a
	b.HWID = "different"
	if sourceoutcome.SourceID(a) == sourceoutcome.SourceID(b) {
		t.Fatal("descriptor identity unchanged")
	}
	ignored := base
	ignored.Filters = append([]config.FilterConfig(nil), base.Filters...)
	ignored.Filters[0].Marker = "ignored"
	if policyKey(ignored, "secret-a") != key {
		t.Fatal("ignored override changed effective policy")
	}
	denied := base
	denied.Filters = append(append([]config.FilterConfig(nil), base.Filters...), config.FilterConfig{Type: config.FilterCountry, ExcludeCountries: []string{"RU"}})
	if policyKey(denied, "secret-a") == key {
		t.Fatal("country deny policy omitted")
	}
	// Only the resolved key matters, not how the identical secret was obtained.
	next = base
	next.GeoBlock.Gemini.APIKey = "unused-declaration"
	next.GeoBlock.Gemini.KeyFile = "/different/location"
	if policyKey(next, "secret-a") != key {
		t.Fatal("secret declaration leaked into effective policy")
	}
}
