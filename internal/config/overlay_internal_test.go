package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestExplicitEmptyPrivateSources(t *testing.T) {
	cases := map[string]struct {
		body string
		want bool
	}{
		"explicit":  {"subscriptions:\n  sources: []\n", true},
		"flow":      {"{subscriptions: {sources: []}}", true},
		"empty":     {"", false},
		"comment":   {"# empty\n", false},
		"null":      {"subscriptions:\n  sources: null\n", false},
		"omitted":   {"subscriptions: {}\n", false},
		"truncated": {"subscriptions:\n  sources: [", false},
		"unknown":   {"subscriptions: {sources: [], extra: true}", false},
		"duplicate": {"subscriptions: {sources: [], sources: []}", false},
		"trailing":  {"subscriptions: {sources: []}\n---\nsubscriptions: {sources: []}\n", false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := explicitEmptyPrivateSources([]byte(tc.body)); got != tc.want {
				t.Fatalf("authorization=%v want=%v", got, tc.want)
			}
		})
	}
	a, b := Config{}, Config{}
	b.explicitEmptyPrivateSources = true
	if !SubscriptionsChanged(a, b) || Equal(a, b) {
		t.Fatal("authorization change missing from reload comparison")
	}
	encodedA, err := yaml.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	encodedB, err := yaml.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	if string(encodedA) != string(encodedB) {
		t.Fatal("authorization provenance leaked into policy serialization")
	}
}

// TestMergeSourcesOverlayRefusesTheMarkItLoads pins the curated-ownership rule to
// the file rather than to Load's statement order. The list handed in already
// holds a legitimate managed entry -- the shape a curated overlay merged
// AFTER private.yaml would see, where the merged-list pass runs with the mark
// allowed and would let the overlay's own mark through. The refusal must come
// from the merge itself, must name the overlay and the offending entry, must not
// blame the entry that was already there, and must land before the append.
func TestMergeSourcesOverlayRefusesTheMarkItLoads(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	overlay := "subscriptions:\n  sources:\n    - name: curated-one\n      url: https://a.example.com/s\n      managed: true\n"
	if err := os.WriteFile(filepath.Join(dir, sourcesOverlayFile), []byte(overlay), 0o644); err != nil {
		t.Fatal(err)
	}

	var cfg Config
	cfg.Subscriptions.Sources = []SubscriptionSource{
		{Name: "seyedng-3631", URL: "https://b.example.com/s", Managed: true, Feed: "seyedng"},
	}

	err := mergeSourcesOverlay(dir, &cfg)
	if err == nil {
		t.Fatal("the overlay's own mark must be refused wherever the merge happens")
	}
	if !strings.Contains(err.Error(), sourcesOverlayFile) || !strings.Contains(err.Error(), "curated-one") {
		t.Fatalf("error %q names neither the overlay nor the offending entry", err)
	}
	if strings.Contains(err.Error(), "seyedng-3631") {
		t.Fatalf("error %q blames an entry the overlay did not contribute", err)
	}
	if len(cfg.Subscriptions.Sources) != 1 {
		t.Fatalf("a refused overlay must contribute nothing: %+v", cfg.Subscriptions.Sources)
	}
}
