package stable

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"strconv"
	"time"

	"gopkg.in/yaml.v3"

	"domains.lst/sub-preprocessor/internal/config"
	"domains.lst/sub-preprocessor/internal/filter"
)

func newOutcomeEpoch() (string, error) {
	var epoch [16]byte
	if _, err := io.ReadFull(rand.Reader, epoch[:]); err != nil {
		return "", fmt.Errorf("allocate outcome epoch: %w", err)
	}
	return hex.EncodeToString(epoch[:]), nil
}

func policyKey(cfg config.Config, resolvedGeminiKey string) string {
	nodes := cfg.NodeFilterSpecs()
	ip := cfg.IPFilterSpecs()
	denied := cfg.DeniedCountries()
	for i := range nodes {
		if nodes[i].Type == config.FilterGemini {
			nodes[i].Gemini.APIKey = resolvedGeminiKey
			nodes[i].Gemini.KeyFile = ""
			nodes[i].Gemini.KeyVar = ""
		}
	}
	// Raw filter declarations include ignored overrides; compare only builder inputs.
	cfg.Filters = nil
	cfg.Groups = nil
	cfg.GeoBlock.Gemini = config.GeminiConfig{}
	cfg.GeoBlock.Claude = config.ClaudeConfig{}
	cfg.GeoBlock.ChatGPT = config.ChatGPTConfig{}
	cfg.GeoBlock.Tidal = config.TidalConfig{}
	cfg.GeoBlock.Deepl = config.DeeplConfig{}
	cfg.Log = config.LogConfig{}
	cfg.Server.Listen = ""
	cfg.Server.MetricsListen = ""
	cfg.Subscriptions.Sources = nil
	cfg.Subscriptions.Interval = 0
	cfg.Subscriptions.SnapshotPath = ""
	encoded, err := yaml.Marshal(struct {
		Config config.Config           `yaml:"config"`
		IP     []config.IPFilterSpec   `yaml:"ip"`
		Nodes  []config.NodeFilterSpec `yaml:"nodes"`
		Denied filter.CountrySet       `yaml:"denied"`
	}{Config: cfg, IP: ip, Nodes: nodes, Denied: denied})
	if err != nil {
		panic("encode outcome policy: unsupported config field")
	}
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:])
}

func (c *Checker) beginEvaluation() (*CheckerSpec, time.Time, string) {
	c.outcomeMu.Lock()
	defer c.outcomeMu.Unlock()
	c.evaluationSequence++
	return c.spec.Load(), time.Now().UTC(), c.epoch + ":" + strconv.FormatUint(c.evaluationSequence, 10)
}

func (c *Checker) nextPolicyGeneration() string {
	c.policyRevision++
	return c.epoch + ":" + strconv.FormatUint(c.policyRevision, 10)
}

func (c *Checker) invalidateOutcomes() {
	if reporter, ok := c.reporter.(OutcomeReporter); ok {
		reporter.InvalidateOutcomes()
	}
}
