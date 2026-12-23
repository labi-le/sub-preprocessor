package stable //nolint:testpackage // drives the Controller's published generation directly

import (
	"context"
	"crypto/rand"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"domains.lst/sub-preprocessor/internal/sourceoutcome"

	"github.com/rs/zerolog"

	"domains.lst/sub-preprocessor/internal/config"
	"domains.lst/sub-preprocessor/internal/geofeed"
	"domains.lst/sub-preprocessor/internal/preprocess"
	"domains.lst/sub-preprocessor/internal/reload"
)

// generationLookup preloads every Processor with a country table, so no test
// here touches the geofeed source.
type generationLookup struct{}

func (generationLookup) LookupCountry(netip.Addr) geofeed.CountryCode {
	return geofeed.CountryCode{'N', 'L'}
}

// taggedFilterer stands for one processor generation and never fetches, so the
// worker's background cycle is inert. Its tag is how the test tells WHICH
// processor a published spec carries.
type taggedFilterer struct{ tag string }

func (t taggedFilterer) FilterNodes(
	context.Context, preprocess.FilterRequest,
) ([]preprocess.NodeResult, preprocess.Stats, error) {
	return nil, preprocess.Stats{}, errors.New("tagged filterer: no fetch in tests")
}

//nolint:ireturn // implements Filterer; handing out the interface is the point
func (t taggedFilterer) Annotator() preprocess.Annotator { return nil }

const generationGeoYAML = "geo:\n" +
	"  geofeed:\n" +
	"    sources:\n" +
	"      - url: https://127.0.0.1:1/geofeed\n" +
	"        type: raw\n"

const generationSourcesYAML = generationGeoYAML +
	"subscriptions:\n" +
	"  sources:\n" +
	"    - name: alpha\n" +
	"      url: https://alpha.example/sub\n"

type generationObserver struct {
	frame   atomic.Pointer[sourceoutcome.Snapshot]
	entered chan struct{}
	release chan struct{}
}

func (*generationObserver) Observe(CycleReport) {}
func (*generationObserver) ObserveError()       {}
func (r *generationObserver) ObserveOutcomes(s *sourceoutcome.Snapshot) {
	if r.entered != nil {
		close(r.entered)
		<-r.release
	}
	r.frame.Store(s)
}
func (r *generationObserver) InvalidateOutcomes() { r.frame.Store(nil) }

func generationChecker(r Reporter) *Checker {
	return newCheckerWithEpoch(CheckerSpec{PolicyKey: "policy", Sources: []config.SubscriptionSource{{Name: "a", Body: ""}}}, nil, nil, nil, NewHolder(), "", zerolog.Nop(), r, "0123456789abcdef0123456789abcdef")
}

func completeGeneration(c *Checker) error {
	spec, started, gen := c.beginEvaluation()
	return c.finishEvaluation(context.Background(), spec, started, gen, MergeResult{Sources: []preprocess.SourceEvidence{{Decoded: true, Complete: true, Empty: true}}}, nil)
}

func TestOutcomeProcessorReloadInvalidates(t *testing.T) {
	r := &generationObserver{}
	c := generationChecker(r)
	if err := completeGeneration(c); err != nil {
		t.Fatal(err)
	}
	before := c.spec.Load().ConfigGeneration
	c.UseFilterer(taggedFilterer{tag: "next"}, "next-policy")
	if r.frame.Load() != nil || c.spec.Load().ConfigGeneration == before {
		t.Fatal("processor swap retained frame or policy")
	}
}

func TestOutcomeReloadPublicationRace(t *testing.T) {
	for _, processor := range []bool{false, true} {
		t.Run(strconv.FormatBool(processor), func(t *testing.T) {
			checkReloadPublicationRace(t, processor)
		})
	}
}

func checkReloadPublicationRace(t *testing.T, processor bool) {
	t.Helper()
	r := &generationObserver{entered: make(chan struct{}), release: make(chan struct{})}
	c := generationChecker(r)
	old, started, gen := c.beginEvaluation()
	finished := make(chan error, 1)
	go func() {
		finished <- c.finishEvaluation(t.Context(), old, started, gen, MergeResult{Sources: []preprocess.SourceEvidence{{Decoded: true, Complete: true, Empty: true}}}, nil)
	}()
	<-r.entered // publication owns the same lock that the reload must acquire
	reloaded := make(chan struct{})
	go func() {
		if processor {
			c.UseFilterer(taggedFilterer{tag: "next"}, "next-policy")
		} else {
			next := *old
			next.Sources = []config.SubscriptionSource{{Name: "b"}}
			c.Reconfigure(next, nil)
		}
		close(reloaded)
	}()
	close(r.release)
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	<-reloaded
	if r.frame.Load() != nil {
		t.Fatal("reload failed to invalidate publication")
	}
	if !processor && c.spec.Load().ConfigGeneration != old.ConfigGeneration {
		t.Fatal("source-only reload changed policy revision")
	}
	// The other ordering: work captured before reload reaches the final gate after it.
	if err := c.finishEvaluation(t.Context(), old, started, gen, MergeResult{Sources: []preprocess.SourceEvidence{{Decoded: true, Complete: true, Empty: true}}}, nil); err != nil {
		t.Fatal(err)
	}
	if r.frame.Load() != nil {
		t.Fatal("superseded work restored outcome frame")
	}
}

func TestOutcomeFailedReloadKeepsAcceptedPolicy(t *testing.T) {
	r := &generationObserver{}
	c := generationChecker(r)
	if err := completeGeneration(c); err != nil {
		t.Fatal(err)
	}
	old, frame := c.spec.Load(), r.frame.Load()
	ctl := NewController(t.Context(), NewHolder(), func() Filterer { return taggedFilterer{} }, nil, nil, "", zerolog.Nop(), r)
	ctl.checker = c
	cfg := config.Config{}
	cfg.Subscriptions.Sources = []config.SubscriptionSource{{Name: "b"}}
	cfg.Filters = []config.FilterConfig{{Type: config.FilterGemini, KeyFile: filepath.Join(t.TempDir(), "missing"), KeyVar: "KEY"}}
	if ok, err := ctl.Apply(cfg); ok || err == nil {
		t.Fatal("expected key resolution failure")
	}
	if c.spec.Load() != old || r.frame.Load() != frame {
		t.Fatal("failed Apply changed accepted generation")
	}
	cfg.Subscriptions.Sources = nil
	if ok, err := ctl.Apply(cfg); ok || err != nil {
		t.Fatal("expected source refusal")
	}
	if c.spec.Load() != old || r.frame.Load() != frame {
		t.Fatal("refused Apply invalidated frame")
	}
}

type failedOutcomeEntropy struct{}

func (failedOutcomeEntropy) Read([]byte) (int, error) { return 0, errors.New("entropy unavailable") }

func TestOutcomeEpochFailure(t *testing.T) {
	original := rand.Reader
	rand.Reader = failedOutcomeEntropy{}         //nolint:reassign // Exercise both public constructors' fail-closed entropy path in this serial test.
	t.Cleanup(func() { rand.Reader = original }) //nolint:reassign // Restore the process entropy source before any parallel test starts.
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(generationSourcesYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, loadErr := config.Load(path)
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	ctl := NewController(t.Context(), NewHolder(), func() Filterer { return taggedFilterer{} }, nil, nil, "", zerolog.Nop(), nil)
	if ok, err := ctl.Apply(cfg); ok || err == nil {
		t.Fatal("startup accepted unavailable entropy")
	}
	if ctl.checker != nil || ctl.cancel != nil || ctl.done != nil {
		t.Fatal("failed startup installed worker")
	}
	defer func() {
		if recover() == nil {
			t.Error("direct constructor did not fail closed")
		}
	}()
	NewChecker(CheckerSpec{}, nil, nil, nil, NewHolder(), "", zerolog.Nop(), nil)
}

func TestOutcomeSourceReloadPreservesPolicy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(generationSourcesYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, loadErr := config.Load(path)
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	r := &generationObserver{}
	c := generationChecker(r)
	initial := *c.spec.Load()
	initial.PolicyKey = policyKey(cfg, "")
	c.Reconfigure(initial, nil)
	if err := completeGeneration(c); err != nil {
		t.Fatal(err)
	}
	before := c.spec.Load()
	ctl := NewController(t.Context(), NewHolder(), func() Filterer { return taggedFilterer{} }, nil, nil, "", zerolog.Nop(), r)
	ctl.checker = c
	cfg.Subscriptions.Sources = []config.SubscriptionSource{{Name: "changed", URL: "https://example.com/sub"}}
	if ok, err := ctl.Apply(cfg); !ok || err != nil {
		t.Fatalf("source reload: %v %v", ok, err)
	}
	after := c.spec.Load()
	if after == before || after.ConfigGeneration != before.ConfigGeneration || r.frame.Load() != nil {
		t.Fatal("source-only reload failed generation contract")
	}
}

func TestOutcomeGenerationRestartUnique(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(generationSourcesYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, loadErr := config.Load(path)
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	var previousEpoch string
	for range 2 {
		ctl := NewController(t.Context(), NewHolder(), func() Filterer { return taggedFilterer{} }, nil, nil, "", zerolog.Nop(), nil)
		if ok, err := ctl.Apply(cfg); !ok || err != nil {
			t.Fatalf("startup: %v %v", ok, err)
		}
		epoch := ctl.checker.epoch
		if len(epoch) != 32 || epoch == previousEpoch {
			t.Fatal("restart reused epoch")
		}
		previousEpoch = epoch
		_, _, first := ctl.checker.beginEvaluation()
		_, _, second := ctl.checker.beginEvaluation()
		if first == second {
			t.Fatal("evaluation sequence reused")
		}
		ctl.Stop()
	}
}

func outcomeReloader(t *testing.T) (*reload.Reloader, *Controller, *generationObserver, string) {
	t.Helper()
	previous := zerolog.GlobalLevel()
	t.Cleanup(func() { zerolog.SetGlobalLevel(previous) })
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(generationSourcesYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, loadErr := config.Load(path)
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	proc := generationProcessor(t, cfg)
	holder := reload.NewHolder(proc)
	observer := &generationObserver{}
	ctl := NewController(t.Context(), NewHolder(), func() Filterer { return holder.Load() }, nil, nil, "", zerolog.Nop(), observer)
	ctl.checker = newCheckerWithEpoch(CheckerSpec{PolicyKey: policyKey(cfg, ""), Sources: cfg.Subscriptions.Sources, Filterer: proc}, nil, nil, nil, NewHolder(), "", zerolog.Nop(), observer, "0123456789abcdef0123456789abcdef")
	return reload.NewReloader(path, holder, zerolog.Nop(), cfg, proc, ctl, nil), ctl, observer, path
}

func TestOutcomeReloaderFailurePreservesAcceptedFrame(t *testing.T) {
	r, ctl, observer, path := outcomeReloader(t)
	if err := completeGeneration(ctl.checker); err != nil {
		t.Fatal(err)
	}
	spec, frame := ctl.checker.spec.Load(), observer.frame.Load()
	body := generationSourcesYAML + "filters:\n  - type: gemini\n    key_file: " + filepath.Join(t.TempDir(), "missing") + "\n    key_var: KEY\nresolver:\n  timeout: 10s\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := config.Load(path); err != nil {
		t.Fatalf("fixture must reach Apply: %v", err)
	}
	r.Reload(t.Context())
	if ctl.checker.spec.Load() != spec || observer.frame.Load() != frame {
		t.Fatal("failed production reload changed accepted worker generation")
	}
	r.Reload(t.Context())
	if ctl.checker.spec.Load() != spec || observer.frame.Load() != frame {
		t.Fatal("failed retry changed accepted worker generation")
	}
}

func TestOutcomeReloaderProcessorPolicyTransitions(t *testing.T) {
	for _, restore := range []bool{false, true} {
		t.Run(strconv.FormatBool(restore), func(t *testing.T) {
			checkProcessorPolicyTransition(t, restore)
		})
	}
}

func checkProcessorPolicyTransition(t *testing.T, restore bool) {
	t.Helper()
	r, ctl, observer, path := outcomeReloader(t)
	original := ctl.checker.spec.Load().ConfigGeneration
	b := generationSourcesYAML + "resolver:\n  timeout: 10s\n"
	writeGenerationFile(t, path, b)
	r.Reload(t.Context())
	afterB := ctl.checker.spec.Load()
	if afterB.ConfigGeneration == original {
		t.Fatal("processor-only reload did not advance policy")
	}
	requireCompleteGeneration(t, ctl.checker)
	next := generationSourcesYAML
	if !restore {
		next = b
	}
	next = strings.Replace(next, "https://alpha.example/sub", "https://example.com/changed", 1)
	writeGenerationFile(t, path, next)
	r.Reload(t.Context())
	after := ctl.checker.spec.Load()
	if after == afterB || observer.frame.Load() != nil {
		t.Fatal("source reload did not invalidate old frame")
	}
	if restore && after.ConfigGeneration == afterB.ConfigGeneration {
		t.Fatal("restoring processor policy retained B revision")
	}
	if !restore && after.ConfigGeneration != afterB.ConfigGeneration {
		t.Fatal("source-only edit spuriously changed B revision")
	}
}

func writeGenerationFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func requireCompleteGeneration(t *testing.T, checker *Checker) {
	t.Helper()
	if err := completeGeneration(checker); err != nil {
		t.Fatal(err)
	}
}

type emptyReloadCase struct {
	name, body                         string
	curated, inline, missing, accepted bool
}

func TestOutcomeReloaderExplicitEmptyQuiesces(t *testing.T) {
	cases := []emptyReloadCase{
		{name: "explicit", body: "subscriptions: {sources: []}\n", accepted: true},
		{name: "missing", missing: true},
		{name: "null", body: "subscriptions: {sources: null}\n"},
		{name: "blank", body: ""},
		{name: "truncated", body: "subscriptions: {sources: ["},
		{name: "trailing", body: "subscriptions: {sources: []}\n---\n{}\n"},
		{name: "duplicate", body: "subscriptions: {sources: [], sources: []}\n"},
		{name: "unknown", body: "subscriptions: {sources: [], extra: true}\n"},
		{name: "curated loss", body: "subscriptions: {sources: []}\n", curated: true},
		{name: "inline loss", body: "subscriptions: {sources: []}\n", inline: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			checkEmptyReload(t, tc)
		})
	}
}

func checkEmptyReload(t *testing.T, tc emptyReloadCase) {
	t.Helper()
	previous := zerolog.GlobalLevel()
	t.Cleanup(func() { zerolog.SetGlobalLevel(previous) })
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	private := filepath.Join(dir, "private.yaml")
	writeGenerationFile(t, path, generationGeoYAML)
	initial := "subscriptions:\n  sources:\n    - name: source\n      url: https://example.com/sub\n      managed: true\n"
	if tc.curated {
		initial = strings.Replace(initial, "managed: true", "managed: false", 1)
	}
	if tc.inline {
		initial = "subscriptions:\n  sources:\n    - name: source\n      body: example\n      managed: true\n"
	}
	writeGenerationFile(t, private, initial)
	cfg, loadErr := config.Load(path)
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	proc := generationProcessor(t, cfg)
	holder := reload.NewHolder(proc)
	observer := &generationObserver{}
	ctl := NewController(t.Context(), NewHolder(), func() Filterer { return holder.Load() }, nil, nil, "", zerolog.Nop(), observer)
	ctl.checker = newCheckerWithEpoch(CheckerSpec{PolicyKey: policyKey(cfg, ""), Sources: cfg.Subscriptions.Sources, Filterer: proc}, nil, nil, nil, NewHolder(), "", zerolog.Nop(), observer, "0123456789abcdef0123456789abcdef")
	r := reload.NewReloader(path, holder, zerolog.Nop(), cfg, proc, ctl, nil)
	requireCompleteGeneration(t, ctl.checker)
	before, frame := ctl.checker.spec.Load(), observer.frame.Load()
	if tc.missing {
		if removeErr := os.Remove(private); removeErr != nil {
			t.Fatal(removeErr)
		}
	} else {
		writeGenerationFile(t, private, tc.body)
	}
	r.Reload(t.Context())
	after := ctl.checker.spec.Load()
	if !tc.accepted {
		if after != before || observer.frame.Load() != frame {
			t.Fatal("unsafe empty reload changed accepted worker")
		}
		return
	}
	checkQuiescentReadmission(t, ctl, observer, r, before, after, private, initial)
}

func checkQuiescentReadmission(t *testing.T, ctl *Controller, observer *generationObserver, r *reload.Reloader, before, after *CheckerSpec, private, initial string) {
	t.Helper()
	if after == before || len(after.Sources) != 0 || observer.frame.Load() != nil {
		t.Fatal("explicit all-reserved reload did not quiesce")
	}
	if after.ConfigGeneration != before.ConfigGeneration {
		t.Fatal("empty source set changed policy revision")
	}
	fetched := 0
	ctl.checker.fetchSources(t.Context(), after, &outcomeFilterer{visit: func(context.Context) { fetched++ }})
	if err := ctl.checker.RunOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if fetched != 0 {
		t.Fatal("quiescent cycle fetched reserved sources")
	}
	writeGenerationFile(t, private, initial)
	r.Reload(t.Context())
	if len(ctl.checker.spec.Load().Sources) != 1 || observer.frame.Load() != nil {
		t.Fatal("trial readmission did not restore sources and invalidate empty frame")
	}
}

func generationProcessor(t *testing.T, cfg config.Config) *preprocess.Processor {
	t.Helper()

	opts := reload.OptionsFromConfig(cfg)
	opts.PreloadedGeofeed = preprocess.GeoState{Lookup: generationLookup{}, LoadedAt: time.Now().Add(-time.Hour)}
	p, err := preprocess.NewProcessor(t.Context(), zerolog.Nop(), opts)
	if err != nil {
		t.Fatalf("build processor: %v", err)
	}

	return p
}

// TestReloadRefusedConfigKeepsPublishedGeneration is the A -> refused B ->
// unrelated C regression: a config with no sources is refused, so the worker
// keeps A's sources, policy AND processor. C differs from B only in a
// processor-owned setting; if the refusal were committed as the applied config,
// C would look like a processor-only reload and publish B/C's processor against
// A's policy -- the mixed generation this contract forbids.
func TestReloadRefusedConfigKeepsPublishedGeneration(t *testing.T) {
	// The reloader applies the config's log level GLOBALLY, and zerolog gates
	// even a per-logger level by the global one: a reload left at the default
	// info level would hide the debug events the trace tests below count. Run
	// sequentially (parallel tests are paused until every sequential test
	// returns) and restore the level.
	prevLevel := zerolog.GlobalLevel()
	t.Cleanup(func() { zerolog.SetGlobalLevel(prevLevel) })

	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}
	}
	write(generationSourcesYAML)

	cfgA, err := config.Load(path)
	if err != nil {
		t.Fatalf("load config A: %v", err)
	}
	procA := generationProcessor(t, cfgA)
	tags := map[*preprocess.Processor]string{procA: "A"}
	holder := reload.NewHolder(procA)

	ctl := NewController(t.Context(), NewHolder(), func() Filterer {
		return taggedFilterer{tag: tags[holder.Load()]}
	}, nil, nil, "", zerolog.Nop(), nil)
	defer ctl.Stop()

	if applied, applyErr := ctl.Apply(cfgA); applyErr != nil || !applied {
		t.Fatalf("Apply(A): applied=%v err=%v", applied, applyErr)
	}
	spec := ctl.checker.spec.Load()
	if spec.Filterer != (taggedFilterer{tag: "A"}) || len(spec.Sources) != 1 {
		t.Fatalf("startup generation: filterer=%v sources=%d, want A/1", spec.Filterer, len(spec.Sources))
	}

	r := reload.NewReloader(path, holder, zerolog.Nop(), cfgA, procA, ctl, nil)

	write(generationGeoYAML) // B: no sources, refused
	r.Reload(t.Context())
	if spec = ctl.checker.spec.Load(); spec.Filterer != (taggedFilterer{tag: "A"}) || len(spec.Sources) != 1 {
		t.Fatalf("after the refusal: filterer=%v sources=%d, want A/1", spec.Filterer, len(spec.Sources))
	}

	write(generationGeoYAML + "resolver:\n  timeout: 10s\n") // C: differs from B only in the resolver
	r.Reload(t.Context())
	spec = ctl.checker.spec.Load()
	if spec.Filterer != (taggedFilterer{tag: "A"}) || len(spec.Sources) != 1 {
		t.Fatalf("refused configuration's processor published with old A sources/policy after unrelated reload: filterer=%v sources=%d",
			spec.Filterer, len(spec.Sources))
	}
}
