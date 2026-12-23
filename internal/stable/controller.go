package stable

import (
	"context"
	"fmt"

	"github.com/rs/zerolog"

	"domains.lst/sub-preprocessor/internal/config"
	"domains.lst/sub-preprocessor/internal/preprocess"
)

// Controller owns the background subscription checker: it starts one on the
// first enabling config and reconfigures it on every later one. Only shutdown
// stops it.
//
// checker/cancel/done are mutated without locking because callers are
// serialized: app.Run performs the first Apply before starting the config
// watcher, every later Apply and UseProcessor comes from that single watcher
// goroutine, and the deferred Stop is registered so LIFO joins the watcher
// first. Calling them from a second goroutine would race and could leave two
// workers running.
type Controller struct {
	baseCtx  context.Context
	holder   *Holder
	filterer func() Filterer
	store    Blocklist
	dead     DeadCache
	// snapshotPath is handed to the checker when one is first started. It is
	// startup-only for the same reason store and dead are: config.StoresChanged
	// warns on an edit instead of a reload re-applying it.
	snapshotPath string
	logger       zerolog.Logger
	reporter     Reporter

	checker           *Checker
	resolvedGeminiKey string
	cancel            context.CancelFunc
	done              chan struct{}
}

func NewController(
	ctx context.Context,
	holder *Holder,
	filterer func() Filterer,
	store Blocklist,
	dead DeadCache,
	snapshotPath string,
	logger zerolog.Logger,
	reporter Reporter,
) *Controller {
	return &Controller{
		baseCtx: ctx, holder: holder, filterer: filterer, store: store, dead: dead,
		snapshotPath: snapshotPath, logger: logger, reporter: reporter,
	}
}

// Apply hands cfg to the running checker, or starts one when none is running,
// and reports whether the worker's policy now comes from cfg. The prober and
// node filters are built first, so a failed construction leaves the previous
// configuration in place and returns false with the error. A reload NEVER
// restarts a live worker: it swaps the spec the next cycle reads, letting the
// cycle in flight run to publication instead of being cancelled and losing its
// whole probe pass. The processor the filterer getter resolves at this point
// becomes part of that spec, so the policy and the processor built from the
// same config are published as one generation.
//
// Empty reloads need explicit private-overlay authorization and may retire only
// managed URL sources: missing files must not erase curated or inline sources.
//
// A refusal is reported as false with a nil error, never as an error: the
// caller must not commit the config, and must not publish this config's
// processor either, or the worker would pair it with the older policy.
func (c *Controller) Apply(cfg config.Config) (bool, error) {
	if !cfg.SubscriptionsEnabled() && !c.acceptEmptySources(cfg) {
		if c.checker != nil {
			c.logger.Warn().Msg("reloaded config has no subscription sources; keeping the running worker on its previous sources (check the sources.yaml/private.yaml overlays)")
		}

		return false, nil
	}

	subs := cfg.Subscriptions
	denied := cfg.DeniedCountries()

	nodeSpecs := cfg.NodeFilterSpecs()
	geo := cfg.GeoBlock
	names, bandwidth, geminiArmed := foldNodeSpecs(nodeSpecs, &geo)

	// A configured gemini gate with no usable key must fail, not boot silently
	// off (see resolveGeminiKey); the unarmed base is left unread.
	geminiKey, err := resolveGeminiKey(geo.Gemini, geminiArmed)
	if err != nil {
		return false, err
	}
	prober, err := NewMihomoProber(subs.Check, bandwidth, geo, cfg.Geo.Cloudflare, geminiKey, c.logger)
	if err != nil {
		return false, fmt.Errorf("create prober: %w", err)
	}
	filters := buildNodeFilters(names, prober, c.store, c.logger)

	spec := CheckerSpec{
		PolicyKey:     policyKey(cfg, geminiKey),
		Sources:       subs.Sources,
		Denied:        denied,
		Interval:      subs.Interval,
		Rounds:        subs.Check.Rounds,
		MaxFail:       subs.Check.MaxFail,
		MaxAvgMs:      subs.Check.MaxAvgMs,
		SourceTimeout: subs.Check.SourceTimeout,
		Prober:        prober,
		Filters:       filters,
		Trace:         cfg.AnnotateUsesProvider(config.ProviderCloudflare),
	}

	if c.checker != nil {
		c.checker.Reconfigure(spec, c.filterer())
		c.resolvedGeminiKey = geminiKey
		c.logger.Info().Int("sources", len(subs.Sources)).Dur("interval", subs.Interval).
			Msg("subscription checker reconfigured; the new settings apply from its next scheduled cycle")

		return true, nil
	}

	epoch, err := newOutcomeEpoch()
	if err != nil {
		return false, err
	}
	checker := newCheckerWithEpoch(spec, c.filterer, c.store, c.dead, c.holder, c.snapshotPath, c.logger, c.reporter, epoch)
	ctx, cancel := context.WithCancel(c.baseCtx)
	done := make(chan struct{})
	c.checker = checker
	c.resolvedGeminiKey = geminiKey
	c.cancel = cancel
	c.done = done
	go func() {
		defer close(done)
		checker.Run(ctx)
	}()
	c.logger.Info().Int("sources", len(subs.Sources)).Dur("interval", subs.Interval).Msg("subscription checker started")

	return true, nil
}

func (c *Controller) acceptEmptySources(cfg config.Config) bool {
	if c.checker == nil || !cfg.ExplicitEmptyPrivateSources() {
		return false
	}
	for _, src := range c.checker.spec.Load().Sources {
		if !src.Managed || src.URL == "" || src.Body != "" {
			return false
		}
	}
	return true
}

// UseProcessor takes the full config to compare subsequent source-only updates.
func (c *Controller) UseProcessor(p *preprocess.Processor, cfg config.Config) error {
	if c.checker == nil {
		return nil
	}
	geo := cfg.GeoBlock
	_, _, armed := foldNodeSpecs(cfg.NodeFilterSpecs(), &geo)
	key, err := resolveGeminiKey(geo.Gemini, armed)
	if err != nil {
		return err
	}
	// A rotated file secret also requires rebuilding the prober that holds it.
	if key != c.resolvedGeminiKey {
		_, err = c.Apply(cfg)
		return err
	}
	c.checker.UseFilterer(p, policyKey(cfg, key))
	return nil
}

// foldNodeSpecs folds each through-node spec's per-entry overrides back into
// the geoblock copy the prober is built from, and reports the filter names in
// config order, whether the keyed gemini gate is armed, and the bandwidth
// params (which come entirely from their filter entry).
//
// The gemini/claude/chatgpt/tidal/deepl params default to the
// geoblock block and are overridden per-entry by the merged NodeFilterSpec.
func foldNodeSpecs(specs []config.NodeFilterSpec, geo *config.GeoBlockConfig) ([]string, config.BandwidthConfig, bool) {
	names := make([]string, 0, len(specs))
	var bandwidth config.BandwidthConfig
	geminiArmed := false
	for _, spec := range specs {
		names = append(names, spec.Type)
		switch spec.Type {
		case config.FilterGemini:
			geo.Gemini = spec.Gemini
			geminiArmed = true
		case config.FilterClaude:
			geo.Claude = spec.Claude
		case config.FilterChatGPT:
			geo.ChatGPT = spec.ChatGPT
		case config.FilterTidal:
			geo.Tidal = spec.Tidal
		case config.FilterDeepl:
			geo.Deepl = spec.Deepl
		case config.FilterBandwidth:
			bandwidth = spec.Bandwidth
		}
	}

	return names, bandwidth, geminiArmed
}

// resolveGeminiKey returns the key an ARMED gemini gate will check with, or an
// error when it cannot be resolved: the check is the only gate reading a
// location verdict, and a disabled one keeps every geo-blocked node while its
// metrics read "disabled". config validation already refuses an armed entry
// that declares no key material; this is the second half, where the declared
// key_file is actually read -- a missing mount or missing var refuses boot and
// fails the reload instead of degrading the gate. An unarmed base resolves to
// no key and is not read at all: no filter entry, no key needed, no file I/O
// on every reload.
func resolveGeminiKey(g config.GeminiConfig, armed bool) (string, error) {
	if !armed {
		return "", nil
	}
	key, err := g.APIKeyResolved()
	switch {
	case err != nil:
		return "", fmt.Errorf("gemini gate is configured but its key cannot be resolved: %w", err)
	case key == "":
		return "", fmt.Errorf("gemini gate is configured but resolves no key: set api_key, or a key_file (%q) holding key_var %s, on the filter entry or geoblock.gemini", g.KeyFile, g.KeyVar)
	}
	return key, nil
}

// Stop cancels the running checker, if any, and waits for it to exit. This is
// the shutdown-only hard path; a config reload goes through Apply, which
// reconfigures instead of cancelling.
func (c *Controller) Stop() {
	if c.cancel == nil {
		return
	}
	c.cancel()
	<-c.done
	c.cancel = nil
	c.done = nil
	c.checker = nil
}
