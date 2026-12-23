package stable

import (
	"context"
	"errors"
	"net/netip"
	"testing"
	"time"

	"domains.lst/sub-preprocessor/internal/config"
	"domains.lst/sub-preprocessor/internal/preprocess"
	"domains.lst/sub-preprocessor/internal/sourceoutcome"
	mihomo "github.com/metacubex/mihomo/constant"
	"github.com/rs/zerolog"
)

type outcomeObserver struct {
	snapshot  *sourceoutcome.Snapshot
	published int
	failures  int
}

func (r *outcomeObserver) Observe(CycleReport)                       { r.published++ }
func (r *outcomeObserver) ObserveError()                             { r.failures++ }
func (r *outcomeObserver) ObserveOutcomes(s *sourceoutcome.Snapshot) { r.snapshot = s }
func (r *outcomeObserver) InvalidateOutcomes()                       { r.snapshot = nil }

type outcomeInput struct {
	nodes    []preprocess.NodeResult
	evidence preprocess.SourceEvidence
	err      error
}
type outcomeFilterer struct {
	inputs map[string]outcomeInput
	visit  func(context.Context)
	ann    preprocess.Annotator
}

func (f *outcomeFilterer) FilterNodes(ctx context.Context, req preprocess.FilterRequest) ([]preprocess.NodeResult, preprocess.Stats, error) {
	if f.visit != nil {
		f.visit(ctx)
	}
	in := f.inputs[string(req.SubscriptionURL)]
	return in.nodes, preprocess.Stats{Evidence: in.evidence, Total: len(in.nodes), Kept: len(in.nodes)}, in.err
}

//nolint:ireturn // Implements the Filterer interface used by the checker.
func (f *outcomeFilterer) Annotator() preprocess.Annotator { return f.ann }

type outcomeProber struct {
	results  map[string]ProbeResult
	err      error
	calls    int
	hook     func()
	precheck PrecheckReport
}

func (p *outcomeProber) Probe(context.Context, []byte) (map[string]ProbeResult, error) {
	p.calls++
	if p.hook != nil {
		p.hook()
	}
	return p.results, p.err
}
func (p *outcomeProber) ParseProxies([]byte) ([]mihomo.Proxy, error) { return nil, nil }
func (p *outcomeProber) PrecheckReport() PrecheckReport              { return p.precheck }

type outcomeBoundProber struct{ *outcomeProber }

func (p outcomeBoundProber) ProbeBound(ctx context.Context, _ []Entry) (map[string]ProbeResult, error) {
	return p.Probe(ctx, nil)
}

type outcomeDeadCache struct{}

func (outcomeDeadCache) Blocked(string, netip.Addr) bool { return true }
func (outcomeDeadCache) Block(string, netip.Addr) error  { return nil }
func (outcomeDeadCache) Prune() error                    { return nil }

func outcomeNode(raw string, verified bool) preprocess.NodeResult {
	return preprocess.NodeResult{Raw: raw, IP: netip.MustParseAddr("1.2.3.4"), Verified: verified}
}

func completeOutcomeInput(nodes ...preprocess.NodeResult) outcomeInput {
	return outcomeInput{nodes: nodes, evidence: preprocess.SourceEvidence{Decoded: true, Complete: true, Empty: len(nodes) == 0}}
}

func outcomeFixture(inputs []outcomeInput, p Prober, dead DeadCache) (*Checker, *outcomeObserver, *Holder) {
	sources := make([]config.SubscriptionSource, len(inputs))
	f := &outcomeFilterer{inputs: make(map[string]outcomeInput)}
	for i, in := range inputs {
		name := string(rune('a' + i))
		sources[i] = config.SubscriptionSource{Name: name, URL: "https://" + name + ".example/sub"}
		f.inputs[sources[i].URL] = in
	}
	r := &outcomeObserver{}
	h := NewHolder()
	c := NewChecker(CheckerSpec{Sources: sources, Prober: p, Rounds: 1, MaxAvgMs: 100, SourceTimeout: time.Second}, func() Filterer { return f }, nil, dead, h, "", zerolog.Nop(), r)
	return c, r, h
}

func requireOutcome(t *testing.T, r *outcomeObserver, states []sourceoutcome.State, counts []int, complete []bool) {
	t.Helper()
	s := r.snapshot
	if s == nil {
		t.Fatal("missing completed outcome snapshot")
	}
	if err := sourceoutcome.Validate(s); err != nil {
		t.Fatalf("invalid snapshot: %v", err)
	}
	if len(s.Sources) != len(states) {
		t.Fatalf("rows %d want %d", len(s.Sources), len(states))
	}
	for i, row := range s.Sources {
		if row.State != states[i] || row.UsefulNodes != counts[i] || row.Complete != complete[i] {
			t.Errorf("row %d: %+v; want %s count=%d complete=%v", i, row, states[i], counts[i], complete[i])
		}
	}
}

func TestSourceOutcomeSharedAndRepeated(t *testing.T) {
	n := outcomeNode("vless://u@1.2.3.4:443#original", true)
	for _, reverse := range []bool{false, true} {
		t.Run(map[bool]string{false: "forward", true: "reverse"}[reverse], func(t *testing.T) {
			inputs := []outcomeInput{completeOutcomeInput(n, n), completeOutcomeInput(n)}
			if reverse {
				inputs[0], inputs[1] = inputs[1], inputs[0]
			}
			p := &outcomeProber{results: map[string]ProbeResult{"a-001": {Successes: 1, Stage: StagePassed}}}
			c, r, h := outcomeFixture(inputs, p, nil)
			if err := c.RunOnce(context.Background()); err != nil {
				t.Fatal(err)
			}
			requireOutcome(t, r, []sourceoutcome.State{sourceoutcome.Useful, sourceoutcome.Useful}, []int{1, 1}, []bool{true, true})
			if p.calls != 1 || h.Load().Stats.Merged != 1 || h.Load().Stats.Kept != 1 {
				t.Fatal("shared connections changed publication/probe volume")
			}
		})
	}
}

func TestSourceOutcomePositiveDominatesUnknown(t *testing.T) {
	n := outcomeNode("vless://u@1.2.3.4:443", true)
	in := completeOutcomeInput(n)
	in.evidence.Complete = false
	in.evidence.Unknown = 1
	p := &outcomeProber{results: map[string]ProbeResult{"a-001": {Successes: 1, Stage: StagePassed}}}
	c, r, _ := outcomeFixture([]outcomeInput{in}, p, nil)
	if err := c.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	requireOutcome(t, r, []sourceoutcome.State{sourceoutcome.Useful}, []int{1}, []bool{false})
	p.results["a-001"] = ProbeResult{Stage: StageConnect}
	if err := c.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	requireOutcome(t, r, []sourceoutcome.State{sourceoutcome.Unknown}, []int{0}, []bool{false})
}

func TestSourceOutcomeCompetitorUnknown(t *testing.T) {
	for _, pass := range []bool{false, true} {
		t.Run(map[bool]string{false: "failure", true: "pass"}[pass], func(t *testing.T) {
			p := &outcomeProber{results: map[string]ProbeResult{"a-001": {Stage: StageConnect}}}
			first := sourceoutcome.Zero
			count := 0
			if pass {
				p.results["a-001"] = ProbeResult{Successes: 1, Stage: StagePassed}
				first = sourceoutcome.Useful
				count = 1
			}
			c, r, _ := outcomeFixture([]outcomeInput{completeOutcomeInput(outcomeNode("vless://u@1.2.3.4:443", true)), completeOutcomeInput(outcomeNode("vless://other@1.2.3.4:443", true))}, p, nil)
			if err := c.RunOnce(context.Background()); err != nil {
				t.Fatal(err)
			}
			requireOutcome(t, r, []sourceoutcome.State{first, sourceoutcome.Unknown}, []int{count, 0}, []bool{true, false})
		})
	}
}

func TestSourceOutcomeAllEmptyNoProbe(t *testing.T) {
	p := &outcomeProber{}
	c, r, h := outcomeFixture([]outcomeInput{completeOutcomeInput(), completeOutcomeInput()}, p, nil)
	old := &Snapshot{Payload: []byte("old")}
	h.Store(old)
	if err := c.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	requireOutcome(t, r, []sourceoutcome.State{sourceoutcome.Zero, sourceoutcome.Zero}, []int{0, 0}, []bool{true, true})
	if p.calls != 0 || h.Load() != old || r.published != 0 {
		t.Fatal("empty evaluation changed legacy publication")
	}
}

func TestSourceOutcomeNoSurvivorsRetainsPublication(t *testing.T) {
	p := &outcomeProber{results: map[string]ProbeResult{"a-001": {Stage: StageConnect}}}
	c, r, h := outcomeFixture([]outcomeInput{completeOutcomeInput(outcomeNode("vless://u@1.2.3.4:443", true))}, p, nil)
	old := &Snapshot{Payload: []byte("old"), UpdatedAt: time.Now().Add(-time.Hour)}
	h.Store(old)
	if err := c.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	requireOutcome(t, r, []sourceoutcome.State{sourceoutcome.Zero}, []int{0}, []bool{true})
	if h.Load() != old || r.published != 0 {
		t.Fatal("zero outcome replaced previous publication or last success")
	}
}

func TestSourceOutcomeFetchTimeoutAndCacheUnknown(t *testing.T) {
	p := &outcomeProber{}
	failed := outcomeInput{err: context.DeadlineExceeded, evidence: preprocess.SourceEvidence{Decoded: true, Unknown: 2}}
	c, r, _ := outcomeFixture([]outcomeInput{failed, completeOutcomeInput(outcomeNode("vless://u@1.2.3.4:443", true)), completeOutcomeInput()}, p, outcomeDeadCache{})
	bodies, reports := c.fetchSources(context.Background(), c.spec.Load(), c.spec.Load().Filterer)
	if len(bodies) != 3 || bodies[0].SourceIndex != 0 || bodies[0].Evidence != failed.evidence || len(reports) != 2 {
		t.Fatalf("fetch lost failed slot/evidence: %+v reports=%d", bodies, len(reports))
	}
	if err := c.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	requireOutcome(t, r, []sourceoutcome.State{sourceoutcome.Unknown, sourceoutcome.Unknown, sourceoutcome.Zero}, []int{0, 0, 0}, []bool{false, false, true})
	if p.calls != 0 {
		t.Fatal("cache hits probed")
	}
}

func TestSourceOutcomeMissingUnboundAndRefusedProbe(t *testing.T) {
	cases := []struct {
		name, raw string
		result    *ProbeResult
		bound     bool
	}{
		{name: "missing", raw: "vless://u@1.2.3.4:443"},
		{name: "refused", raw: "vless://u@1.2.3.4:443", result: &ProbeResult{Stage: StageUnknown}},
		{name: "invalid stage", raw: "vless://u@1.2.3.4:443", result: &ProbeResult{Stage: ProbeStage(99)}},
		{name: "unbound", raw: "vless://u@1.2.3.4:443", result: &ProbeResult{Stage: StageConnect, Unbound: true}, bound: true},
		{name: "hostname fallback", raw: "vless://u@node.example:443", result: &ProbeResult{Stage: StageConnect}},
		{name: "literal mismatch", raw: "vless://u@4.3.2.1:443", result: &ProbeResult{Stage: StageConnect}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := &outcomeProber{results: map[string]ProbeResult{}}
			if tc.result != nil {
				p.results["a-001"] = *tc.result
			}
			var prober Prober = p
			if tc.bound {
				prober = outcomeBoundProber{p}
			}
			c, r, _ := outcomeFixture([]outcomeInput{completeOutcomeInput(outcomeNode(tc.raw, true))}, prober, nil)
			if err := c.RunOnce(context.Background()); err != nil {
				t.Fatal(err)
			}
			requireOutcome(t, r, []sourceoutcome.State{sourceoutcome.Unknown}, []int{0}, []bool{false})
		})
	}
}

func TestSourceOutcomeUnverifiedTerminalFailure(t *testing.T) {
	for _, independent := range []bool{false, true} {
		for _, pass := range []bool{false, true} {
			for _, duplicate := range []bool{false, true} {
				t.Run(terminalFailureName(independent, pass, duplicate), func(t *testing.T) {
					checkTerminalFailure(t, independent, pass, duplicate)
				})
			}
		}
	}
}

func terminalFailureName(independent, pass, duplicate bool) string {
	name := "failure"
	if pass {
		name = "pass"
	}
	if independent {
		name += "/independent"
	}
	if duplicate {
		name += "/verified-duplicate"
	}
	return name
}

func checkTerminalFailure(t *testing.T, independent, pass, duplicate bool) {
	t.Helper()
	n := outcomeNode("vless://u@192.0.2.1:443", false)
	n.IP = netip.MustParseAddr("192.0.2.1")
	in := completeOutcomeInput(n)
	in.evidence.Complete = false
	in.evidence.Unknown = 1
	if independent {
		in.evidence.Unknown++
	}
	if duplicate {
		n.Verified = true
		in.nodes = append(in.nodes, n)
	}
	p := &outcomeProber{results: map[string]ProbeResult{"a-001": {Stage: StageConnect}}}
	if pass {
		p.results["a-001"] = ProbeResult{Successes: 1, Stage: StagePassed}
	}
	c, r, _ := outcomeFixture([]outcomeInput{in}, p, nil)
	if err := c.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	state, count, complete := sourceoutcome.Zero, 0, !independent
	if pass && !duplicate {
		complete = false
	}
	if pass && duplicate {
		state = sourceoutcome.Useful
		count = 1
	} else if !complete {
		state = sourceoutcome.Unknown
	}
	requireOutcome(t, r, []sourceoutcome.State{state}, []int{count}, []bool{complete})
}

func TestSourceOutcomeCancelledOrInfrastructureFailure(t *testing.T) {
	for _, phase := range []string{"before", "probe", "hard-error", "precheck", "during-filter", "after-filter"} {
		t.Run(phase, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			p := &outcomeProber{results: map[string]ProbeResult{"a-001": {Successes: 1, Stage: StagePassed}}}
			c, r, _ := outcomeFixture([]outcomeInput{completeOutcomeInput(outcomeNode("vless://u@1.2.3.4:443", true))}, p, nil)
			if err := c.RunOnce(context.Background()); err != nil {
				t.Fatal(err)
			}
			previous := r.snapshot
			switch phase {
			case "before":
				cancel()
			case "probe":
				p.hook = cancel
			case "hard-error":
				p.err = errors.New("infrastructure unavailable")
			case "precheck":
				p.precheck = PrecheckReport{State: PrecheckTripped}
			case "during-filter", "after-filter":
				c.spec.Load().Filters = []NodeFilter{outcomeCancelFilter{cancel: cancel, after: phase == "after-filter"}}
			}
			err := c.RunOnce(ctx)
			if phase != "precheck" && err == nil {
				t.Fatal("expected aborted evaluation error")
			}
			if r.snapshot != previous {
				t.Fatal("aborted evaluation replaced prior outcome generation")
			}
		})
	}
}

type outcomeCancelFilter struct {
	cancel context.CancelFunc
	after  bool
}

func (f outcomeCancelFilter) apply(_ context.Context, s []Survivor, _ map[string][]mihomo.Proxy, e *gateEvidence) ([]Survivor, FilterReport) {
	if !f.after {
		f.cancel()
	}
	for _, n := range s {
		e.record(n.Label, ConnectionPassed)
	}
	if f.after {
		f.cancel()
	}
	return s, FilterReport{}
}

func TestOutcomeTimesBracketCapturedSpec(t *testing.T) {
	p := &outcomeProber{}
	c, r, _ := outcomeFixture([]outcomeInput{completeOutcomeInput()}, p, nil)
	admitted := time.Now()
	var fetched time.Time
	c.spec.Load().Filterer.(*outcomeFilterer).visit = func(context.Context) { fetched = time.Now() }
	if err := c.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	completed := time.Now()
	s := r.snapshot
	if s == nil || s.StartedAt.Before(admitted) || s.StartedAt.After(fetched) || s.CompletedAt.Before(fetched) || s.CompletedAt.After(completed) {
		t.Fatalf("timestamps do not bracket captured evaluation: %+v", s)
	}
}

func TestSourceOutcomeSelectedIPAndEdgeVerification(t *testing.T) {
	for _, mode := range []string{"different-ip", "unverified-mirror", "bound-hostname"} {
		t.Run(mode, func(t *testing.T) {
			n := outcomeNode("vless://u@node.example:443", true)
			mirror := n
			if mode == "different-ip" {
				mirror.IP = netip.MustParseAddr("4.3.2.1")
			}
			if mode == "unverified-mirror" {
				mirror.Verified = false
			}
			second := completeOutcomeInput(mirror)
			if !mirror.Verified {
				second.evidence.Complete = false
				second.evidence.Unknown = 1
			}
			p := &outcomeProber{results: map[string]ProbeResult{"a-001": {Successes: 1, Stage: StagePassed}}}
			c, r, _ := outcomeFixture([]outcomeInput{completeOutcomeInput(n), second}, outcomeBoundProber{p}, nil)
			if err := c.RunOnce(context.Background()); err != nil {
				t.Fatal(err)
			}
			state, count, complete := sourceoutcome.Unknown, 0, false
			if mode == "bound-hostname" {
				state, count, complete = sourceoutcome.Useful, 1, true
			}
			requireOutcome(t, r, []sourceoutcome.State{sourceoutcome.Useful, state}, []int{1, count}, []bool{true, complete})
		})
	}
}

func TestSourceOutcomeUnattributedFilterFailureRemainsUnknown(t *testing.T) {
	for _, tc := range []struct {
		name    string
		raw     string
		bound   bool
		unbound bool
	}{
		{"unbound-result", "vless://u@1.2.3.4:443", true, true},
		{"hostname-fallback", "vless://u@node.example:443", false, false},
		{"literal-mismatch", "vless://u@4.3.2.1:443", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &outcomeProber{results: map[string]ProbeResult{"a-001": {Successes: 1, Stage: StagePassed, Unbound: tc.unbound}}}
			var prober Prober = p
			if tc.bound {
				prober = outcomeBoundProber{p}
			}
			c, r, h := outcomeFixture([]outcomeInput{completeOutcomeInput(outcomeNode(tc.raw, true))}, prober, nil)
			c.spec.Load().Filters = []NodeFilter{outcomeVerdictFilter{ConnectionFailed}}
			old := &Snapshot{Payload: []byte("old")}
			h.Store(old)
			if err := c.RunOnce(context.Background()); err != nil {
				t.Fatal(err)
			}
			requireOutcome(t, r, []sourceoutcome.State{sourceoutcome.Unknown}, []int{0}, []bool{false})
			if h.Load() != old || r.published != 0 {
				t.Fatal("filter refusal changed legacy publication")
			}
		})
	}
}

func TestSourceOutcomeRequiredGatesAndTerminalFailure(t *testing.T) {
	for _, tc := range []struct {
		name     string
		verdict  ConnectionVerdict
		want     sourceoutcome.State
		complete bool
	}{
		{"unavailable", ConnectionUnknown, sourceoutcome.Unknown, false},
		{"trusted-refusal", ConnectionFailed, sourceoutcome.Zero, true},
		{"all-pass", ConnectionPassed, sourceoutcome.Useful, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &outcomeProber{results: map[string]ProbeResult{"a-001": {Successes: 1, Stage: StagePassed}}}
			c, r, h := outcomeFixture([]outcomeInput{completeOutcomeInput(outcomeNode("vless://u@1.2.3.4:443", true))}, p, nil)
			c.spec.Load().Filters = []NodeFilter{outcomeVerdictFilter{tc.verdict}, outcomeVerdictFilter{ConnectionPassed}}
			old := &Snapshot{Payload: []byte("old")}
			h.Store(old)
			if err := c.RunOnce(context.Background()); err != nil {
				t.Fatal(err)
			}
			count := 0
			if tc.want == sourceoutcome.Useful {
				count = 1
			}
			requireOutcome(t, r, []sourceoutcome.State{tc.want}, []int{count}, []bool{tc.complete})
			if tc.verdict == ConnectionFailed && (h.Load() != old || r.published != 0) {
				t.Fatal("filter refusal replaced legacy publication")
			}
		})
	}
}

type outcomeVerdictFilter struct{ verdict ConnectionVerdict }

func (f outcomeVerdictFilter) apply(_ context.Context, s []Survivor, _ map[string][]mihomo.Proxy, e *gateEvidence) ([]Survivor, FilterReport) {
	for _, n := range s {
		e.record(n.Label, f.verdict)
	}
	if f.verdict == ConnectionFailed {
		return nil, FilterReport{}
	}
	return s, FilterReport{}
}

func TestSourceOutcomeProbeThresholds(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result ProbeResult
		want   sourceoutcome.State
	}{
		{"pass", ProbeResult{Successes: 2, MeanMs: 100, Stage: StagePassed}, sourceoutcome.Useful},
		{"fail-rounds", ProbeResult{Successes: 1, MeanMs: 10, Stage: StagePassed}, sourceoutcome.Zero},
		{"fail-latency", ProbeResult{Successes: 3, MeanMs: 101, Stage: StagePassed}, sourceoutcome.Zero},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &outcomeProber{results: map[string]ProbeResult{"a-001": tc.result}}
			c, r, _ := outcomeFixture([]outcomeInput{completeOutcomeInput(outcomeNode("vless://u@1.2.3.4:443", true))}, p, nil)
			c.spec.Load().Rounds = 3
			c.spec.Load().MaxFail = 1
			if err := c.RunOnce(context.Background()); err != nil {
				t.Fatal(err)
			}
			count := 0
			if tc.want == sourceoutcome.Useful {
				count = 1
			}
			requireOutcome(t, r, []sourceoutcome.State{tc.want}, []int{count}, []bool{true})
		})
	}
}

func TestSourceOutcomeDuplicateDescriptors(t *testing.T) {
	p := &outcomeProber{results: map[string]ProbeResult{"a-001": {Successes: 1, Stage: StagePassed}}}
	in := completeOutcomeInput(outcomeNode("vless://u@1.2.3.4:443", true))
	c, r, _ := outcomeFixture([]outcomeInput{in, in}, p, nil)
	c.spec.Load().Sources[1] = c.spec.Load().Sources[0]
	if err := c.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	requireOutcome(t, r, []sourceoutcome.State{sourceoutcome.Useful}, []int{1}, []bool{true})
}
