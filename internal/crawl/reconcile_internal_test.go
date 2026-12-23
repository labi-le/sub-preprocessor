package crawl

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"domains.lst/sub-preprocessor/internal/metrics"
	"domains.lst/sub-preprocessor/internal/sourceoutcome"
	"github.com/rs/zerolog"
)

func reconcileFixture(t testing.TB, admission bool) (*Crawler, state, source, time.Time) {
	t.Helper()
	dir := t.TempDir()
	c := &Crawler{opts: Options{PrivatePath: filepath.Join(dir, "private.yaml"), StatePath: filepath.Join(dir, "state.json"), ReserveInterval: 24 * time.Hour}, logger: zerolog.Nop()}
	src := source{Name: "fixture", URL: "https://example.com/sub", Managed: true, Feed: "feed", HWID: "device"}
	now := time.Date(2026, 12, 23, 1, 0, 0, 0, time.UTC)
	from, to := sourceActive, sourceReserved
	pf := privateFile{}
	if admission {
		from, to = sourceReserved, sourceTrial
	} else {
		pf.Subscriptions.Sources = []source{src}
	}
	if operationErr := writePrivate(c.opts.PrivatePath, pf); operationErr != nil {
		t.Fatal(operationErr)
	}
	id := sourceIdentity(src)
	st := state{SchemaVersion: lifecycleSchemaVersion, NextTransition: 1, Sources: map[string]reserveRecord{id: {Descriptor: src, SourceID: id, Lifecycle: from, Pending: &transitionIntent{ID: 1, Expected: src, Desired: src, From: from, To: to, WantPresent: admission, Reason: "zero-useful", RecordedAt: now, LeaseDeadline: now.Add(3 * time.Hour)}}}, dirty: true}
	r := st.Sources[id]
	pending := r.Pending
	r.Pending = nil
	st.Sources[id] = r
	if operationErr := saveState(c.opts.StatePath, st); operationErr != nil {
		t.Fatal(operationErr)
	}
	r.Pending = pending
	st.Sources[id] = r
	return c, st, src, now
}

func TestReserveReconcileCrashBoundaries(t *testing.T) {
	for _, admit := range []bool{false, true} {
		for _, stage := range []string{"before-intent", "after-intent", "state-temp-write", "state-file-sync", "state-rename", "state-directory-sync", "temp-write", "file-sync", "rename", "directory-sync", "before-finalize", "final-state-save"} {
			t.Run(fmt.Sprintf("%t/%s", admit, stage), func(t *testing.T) {
				checkReconcileCrashBoundary(t, admit, stage)
			})
		}
	}
}

func TestReserveReconcileOwnership(t *testing.T) {
	for _, kind := range []string{"manual", "edited", "different-hwid", "curated", "collision", "missing-private", "malformed-private", "missing-curated", "malformed-curated"} {
		t.Run(kind, func(t *testing.T) {
			admission := kind != "edited"
			c, st, src, now := reconcileFixture(t, admission)
			incumbent := reconcileOwnershipFixture(t, c, src, kind)

			before, _ := os.ReadFile(c.opts.PrivatePath)
			_ = c.reconcileSources(context.Background(), &st, now)
			after, _ := os.ReadFile(c.opts.PrivatePath)
			if kind != "collision" && string(before) != string(after) {
				t.Fatal("operator file changed")
			}
			if kind == "collision" {
				assertReconcileCollisionOwnership(t, c.opts.PrivatePath, st, src, incumbent)
			}
		})
	}
}

func assertReconcileCollisionOwnership(t *testing.T, path string, st state, src, incumbent source) {
	t.Helper()
	out, _, err := loadPrivate(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Subscriptions.Sources) != 2 || out.Subscriptions.Sources[0] != incumbent {
		t.Fatal("incumbent overwritten")
	}
	added := out.Subscriptions.Sources[1]
	if added.Name == src.Name || added.HWID != src.HWID || st.Sources[sourceIdentity(added)].Lifecycle != sourceTrial {
		t.Fatal("reminted identity not committed")
	}
}

func TestReserveReconcileNoDurableState(t *testing.T) {
	for _, kind := range []string{"empty", "unsupported", "failed", "unwritable"} {
		t.Run(kind, func(t *testing.T) {
			c, st, _, now := reconcileFixture(t, false)
			switch kind {
			case "empty":
				c.opts.StatePath = ""
			case "unsupported":
				st.SchemaVersion = 99
			case "failed":
				st.loadFailed = true
			case "unwritable":
				c.opts.StatePath = filepath.Join(c.opts.StatePath, "child")
			}
			before, _ := os.ReadFile(c.opts.PrivatePath)
			if operationErr := c.reconcileSources(context.Background(), &st, now); operationErr == nil {
				t.Fatal("unsafe state accepted")
			}
			after, _ := os.ReadFile(c.opts.PrivatePath)
			if string(before) != string(after) {
				t.Fatal("YAML changed")
			}
		})
	}
	t.Run("evidence-rollback", func(t *testing.T) {
		c, st, src, _ := reconcileFixture(t, false)
		id := sourceIdentity(src)
		r := st.Sources[id]
		r.LastGeneration = "uncommitted"
		st.Sources[id] = r
		c.lifecycleFault = func(string) error { return errors.New("save failure") }
		if operationErr := c.persistLifecycle(&st); operationErr == nil {
			t.Fatal("save succeeded")
		}
		if st.Sources[id].LastGeneration != "" {
			t.Fatal("consumed failed evidence")
		}
	})
}

func TestReserveWriterSerialization(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		done <- withSourceWriteLock(context.Background(), path, func() error { close(entered); <-release; return os.WriteFile(path, []byte("first"), 0o600) })
	}()
	<-entered
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if operationErr := withSourceWriteLock(ctx, path, func() error { t.Error("cancelled writer entered"); return nil }); !errors.Is(operationErr, context.Canceled) {
		t.Fatal(operationErr)
	}
	second := make(chan error, 1)
	go func() {
		second <- withSourceWriteLock(context.Background(), path, func() error {
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			return writeFileAtomic(path, append(b, []byte("-second")...), 0o600)
		})
	}()
	close(release)
	if operationErr := <-done; operationErr != nil {
		t.Fatal(operationErr)
	}
	if operationErr := <-second; operationErr != nil {
		t.Fatal(operationErr)
	}
	b, err := os.ReadFile(path)
	if err != nil || string(b) != "first-second" {
		t.Fatalf("lost cooperative write: %s %v", b, err)
	}
	leftovers, err := filepath.Glob(filepath.Join(filepath.Dir(path), ".state.json-*"))
	if err != nil || len(leftovers) != 0 {
		t.Fatal("temporary files leaked")
	}
}

func TestReserveReconcileOccupiedOwnershipTakeover(t *testing.T) {
	for _, life := range []sourceLifecycle{sourceActive, sourceTrial} {
		for _, kind := range []string{"manual", "descriptor", "curated"} {
			t.Run(string(life)+"/"+kind, func(t *testing.T) {
				c, st, src, now := reconcileFixture(t, false)
				id := sourceIdentity(src)
				r := st.Sources[id]
				r.Lifecycle = life
				r.Pending = nil
				r.AdmittedAt = now
				r.LeaseDeadline = now.Add(time.Hour)
				st.Sources[id] = r
				if operationErr := saveState(c.opts.StatePath, st); operationErr != nil {
					t.Fatal(operationErr)
				}
				occupiedOwnershipFixture(t, c, src, kind)

				before, _ := os.ReadFile(c.opts.PrivatePath)
				if operationErr := c.reconcileSources(context.Background(), &st, now); operationErr != nil {
					t.Fatal(operationErr)
				}
				after, _ := os.ReadFile(c.opts.PrivatePath)
				r = loadState(c.opts.StatePath, zerolog.Nop()).Sources[id]
				if string(before) != string(after) || r.Descriptor != src || r.Lifecycle != sourceReserved || r.Pending != nil || !r.LeaseDeadline.IsZero() {
					t.Fatal("takeover lost descriptor, altered operator entry, or retained occupied slot")
				}
			})
		}
	}
}

func TestReserveReconcileAdmissionFenceAfterRename(t *testing.T) {
	c, st, src, _ := reconcileFixture(t, true)
	now := time.Now()
	id := sourceIdentity(src)
	r := st.Sources[id]
	r.Pending.RecordedAt = now
	r.Pending.LeaseDeadline = now.Add(3 * time.Hour)
	st.Sources[id] = r
	var evaluated time.Time
	c.lifecycleFault = func(point string) error {
		if point == "rename" {
			evaluated = time.Now()
		}
		return nil
	}
	if operationErr := c.reconcileSources(context.Background(), &st, now); operationErr != nil {
		t.Fatal(operationErr)
	}
	r = st.Sources[id]
	if evaluated.IsZero() || !r.AdmittedAt.After(evaluated) {
		t.Fatal("evaluation started before rename can cross admission fence")
	}
	if !r.LeaseDeadline.Equal(now.Add(3 * time.Hour)) {
		t.Fatal("admission extended fixed lease")
	}
	completed := time.Now()
	snapshot := reserveSnapshot(src, "before-rename", completed, sourceoutcome.Useful)
	snapshot.StartedAt = evaluated
	if operationErr := st.foldSourceOutcomes(snapshot, []source{src}, completed); operationErr != nil {
		t.Fatal(operationErr)
	}
	if !st.Sources[id].LastUsefulAt.IsZero() {
		t.Fatal("pre-admission evaluation established trial usefulness")
	}
}

func TestReserveReconcileReplaySyncsYAMLDirectory(t *testing.T) {
	c, st, src, now := reconcileFixture(t, true)
	privatePath := filepath.Join(t.TempDir(), "private.yaml")
	if operationErr := os.Rename(c.opts.PrivatePath, privatePath); operationErr != nil {
		t.Fatal(operationErr)
	}
	c.opts.PrivatePath = privatePath
	c.lifecycleFault = func(point string) error {
		if point == "directory-sync" {
			return errors.New("YAML directory sync failure")
		}
		return nil
	}
	if operationErr := c.reconcileSources(context.Background(), &st, now); operationErr == nil {
		t.Fatal("expected first sync failure")
	}
	st = loadState(c.opts.StatePath, zerolog.Nop())
	c.lifecycleFault = func(point string) error {
		if point == "temp-write" {
			t.Error("already-applied YAML rewritten")
		}
		if point == "yaml-directory-sync" {
			return errors.New("replay directory sync failure")
		}
		return nil
	}
	if operationErr := c.reconcileSources(context.Background(), &st, now); operationErr == nil {
		t.Fatal("replay skipped YAML directory sync")
	}
	if loadState(c.opts.StatePath, zerolog.Nop()).Sources[sourceIdentity(src)].Pending == nil {
		t.Fatal("finalized before YAML directory was durable")
	}
	c.lifecycleFault = nil
	if operationErr := c.reconcileSources(context.Background(), &st, now); operationErr != nil {
		t.Fatal(operationErr)
	}
}

func TestReserveReconcileObservesOnlyDurableState(t *testing.T) {
	c, st, _, now := reconcileFixture(t, true)
	readMetrics := func() string {
		r := httptest.NewRecorder()
		metrics.CrawlHandler().ServeHTTP(r, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		return r.Body.String()
	}
	if operationErr := c.persistLifecycle(&st); operationErr != nil {
		t.Fatal(operationErr)
	}
	body := readMetrics()
	if !strings.Contains(body, "stable_crawl_source_transitions_pending 1\n") || !strings.Contains(body, "stable_crawl_source_lifecycle_sources{state=\"reserved\"} 1\n") {
		t.Fatal("durable pending intent not observed")
	}
	st.Sources = nil
	st.dirty = true
	c.lifecycleFault = func(point string) error {
		if point == "state-save" {
			return errors.New("save failed")
		}
		return nil
	}
	if operationErr := c.persistLifecycle(&st); operationErr == nil {
		t.Fatal("expected save failure")
	}
	if after := readMetrics(); after != body {
		t.Fatal("failed save published uncommitted lifecycle")
	}
	c.lifecycleFault = nil
	st = loadState(c.opts.StatePath, zerolog.Nop())
	if operationErr := c.reconcileSources(context.Background(), &st, now); operationErr != nil {
		t.Fatal(operationErr)
	}
	body = readMetrics()
	if !strings.Contains(body, "stable_crawl_source_transitions_pending 0\n") || !strings.Contains(body, "stable_crawl_source_lifecycle_sources{state=\"trial\"} 1\n") {
		t.Fatal("durable finalization not observed")
	}
}

func TestReserveReconcileCancellation(t *testing.T) {
	c, st, _, now := reconcileFixture(t, false)
	before, err := os.ReadFile(c.opts.PrivatePath)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	c.lifecycleFault = func(point string) error {
		if point == "after-intent" {
			cancel()
		}
		return nil
	}
	if err = c.reconcileSources(ctx, &st, now); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}
	after, err := os.ReadFile(c.opts.PrivatePath)
	if err != nil || string(after) != string(before) {
		t.Fatal("cancellation changed YAML")
	}
	c.lifecycleFault = nil
	st = loadState(c.opts.StatePath, zerolog.Nop())
	if err = c.reconcileSources(context.Background(), &st, now); err != nil {
		t.Fatal(err)
	}
}

func TestReserveReconcileFinalStateSyncFailure(t *testing.T) {
	c, st, src, now := reconcileFixture(t, true)
	syncs := 0
	c.lifecycleFault = func(point string) error {
		if point == "state-directory-sync" {
			syncs++
			if syncs == 2 {
				return errors.New("final state directory sync failed")
			}
		}
		return nil
	}
	if operationErr := c.reconcileSources(context.Background(), &st, now); operationErr == nil {
		t.Fatal("final state sync failure ignored")
	}
	st = loadState(c.opts.StatePath, zerolog.Nop())
	if st.Sources[sourceIdentity(src)].Pending == nil {
		t.Fatal("failed finalization released pending capacity")
	}
	c.lifecycleFault = nil
	if operationErr := c.reconcileSources(context.Background(), &st, now.Add(time.Minute)); operationErr != nil {
		t.Fatal(operationErr)
	}
	if st.Sources[sourceIdentity(src)].Pending != nil {
		t.Fatal("retry did not finalize")
	}
}

func TestReserveReconcileAlreadyApplied(t *testing.T) {
	c, st, src, now := reconcileFixture(t, true)
	c.lifecycleFault = func(point string) error {
		if point == "final-state-save" {
			return errors.New("finalization failed")
		}
		return nil
	}
	if operationErr := c.reconcileSources(context.Background(), &st, now); operationErr == nil {
		t.Fatal("missing finalization failure")
	}
	st = loadState(c.opts.StatePath, zerolog.Nop())
	c.lifecycleFault = func(point string) error {
		if point == "temp-write" {
			return errors.New("duplicate YAML write")
		}
		return nil
	}
	replayed := time.Now()
	if operationErr := c.reconcileSources(context.Background(), &st, now.Add(time.Hour)); operationErr != nil {
		t.Fatal(operationErr)
	}
	r := st.Sources[sourceIdentity(src)]
	if r.AdmittedAt.Before(replayed) || !r.LeaseDeadline.Equal(now.Add(3*time.Hour)) {
		t.Fatal("replay changed lease or reused unproven admission time")
	}
}

func TestReserveWriterSerializationOperatorReread(t *testing.T) {
	c, st, src, now := reconcileFixture(t, false)
	incumbent := src
	incumbent.Managed = false
	err := withSourceWriteLock(context.Background(), c.opts.StatePath, func() error {
		pf := privateFile{}
		pf.Subscriptions.Sources = []source{incumbent}
		return writePrivate(c.opts.PrivatePath, pf)
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = c.reconcileSources(context.Background(), &st, now); err != nil {
		t.Fatal(err)
	}
	pf, _, err := loadPrivate(c.opts.PrivatePath)
	if err != nil || len(pf.Subscriptions.Sources) != 1 || pf.Subscriptions.Sources[0] != incumbent {
		t.Fatal("locked reread lost operator adoption")
	}
}

func TestReserveWriterSerializationUniqueTemps(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	done := make(chan error, 2)
	for range 2 {
		go func() {
			done <- writeFileAtomicWithFault(path, []byte("complete"), 0o600, func(point string) error {
				if point == "temp-write" {
					entered <- struct{}{}
					<-release
				}
				return nil
			})
		}()
	}
	<-entered
	<-entered
	temps, err := filepath.Glob(filepath.Join(filepath.Dir(path), ".state.json-*"))
	if err != nil || len(temps) != 2 {
		close(release)
		t.Fatal("writers share a temporary file")
	}
	close(release)
	for range 2 {
		if err = <-done; err != nil {
			t.Fatal(err)
		}
	}
}

func TestReserveReconcileOwnershipYAMLValidation(t *testing.T) {
	for _, text := range []string{
		"subscriptions: {sources: []}\nunknown: true\n",
		"subscriptions: {sources: [], unknown: true}\n",
		"subscriptions: {sources: [{name: fixture, url: 'https://example.com/sub', surprise: true}]}\n",
		"subscriptions: {sources: [], sources: []}\n",
		"subscriptions: {sources: [{name: fixture, name: other}]}\n",
		"subscriptions: {sources: null}\n",
		"subscriptions: {sources: [null]}\n",
		"subscriptions: {}\n",
		"subscriptions: {sources: []}\n---\nsubscriptions: {sources: []}\n",
		"subscriptions: {sources: [{name: fixture, managed: invalid}]}\n",
	} {
		var pf privateFile
		if operationErr := decodeOwnershipYAML([]byte(text), &pf, true); operationErr == nil {
			t.Fatalf("accepted invalid ownership YAML: %q", text)
		}
	}
	for _, strict := range []bool{false, true} {
		var pf privateFile
		if operationErr := decodeOwnershipYAML([]byte("subscriptions: {sources: []}\n"), &pf, strict); operationErr != nil {
			t.Fatal(operationErr)
		}
		if operationErr := decodeOwnershipYAML([]byte("subscriptions: {sources: [], sources: []}\n"), &pf, strict); operationErr == nil {
			t.Fatal("duplicate sources accepted")
		}
	}
	var curated privateFile
	if operationErr := decodeOwnershipYAML([]byte("other: {enabled: true}\nsubscriptions: {sources: [{name: curated, url: 'https://example.com/sub'}]}\n"), &curated, false); operationErr != nil {
		t.Fatal(operationErr)
	}
}

func TestReserveReconcileAbsentExpiredTrialsReleaseCapacity(t *testing.T) {
	c, _, _, now := reconcileFixture(t, false)
	st, _, ids := reserveFixture(2, now, sourceTrial)
	pf := privateFile{}
	pf.Subscriptions.Sources = []source{{Name: "manual", URL: "https://example.org/manual"}}
	if operationErr := writePrivate(c.opts.PrivatePath, pf); operationErr != nil {
		t.Fatal(operationErr)
	}
	for _, id := range ids {
		r := st.Sources[id]
		r.AdmittedAt = now.Add(-4 * time.Hour)
		r.LeaseDeadline = now.Add(-time.Hour)
		st.Sources[id] = r
	}
	waiting := source{Name: "waiting", URL: "https://example.org/waiting", Managed: true}
	waitingID := sourceIdentity(waiting)
	st.Sources[waitingID] = reserveRecord{Descriptor: waiting, SourceID: waitingID, Lifecycle: sourceReserved, NextTrialAt: now.Add(-time.Minute)}
	if operationErr := saveState(c.opts.StatePath, st); operationErr != nil {
		t.Fatal(operationErr)
	}
	if due := selectEligibleTrials(st.Sources, nil, now, 1, 2); len(due) != 0 {
		t.Fatal("expired unfinalized trials did not retain capacity")
	}
	for i, id := range ids {
		r := st.Sources[id]
		r.Pending = &transitionIntent{ID: uint64(i + 1), Expected: r.Descriptor, Desired: r.Descriptor, From: sourceTrial, To: sourceReserved, Reason: "lease-expired", RecordedAt: now, LeaseDeadline: r.LeaseDeadline}
		st.Sources[id] = r
	}
	st.NextTransition = 2
	st.dirty = true
	before, _ := os.ReadFile(c.opts.PrivatePath)
	if operationErr := c.reconcileSources(context.Background(), &st, now); operationErr != nil {
		t.Fatal(operationErr)
	}
	after, _ := os.ReadFile(c.opts.PrivatePath)
	if string(before) != string(after) {
		t.Fatal("absent trials were recreated or operator YAML changed")
	}
	st = loadState(c.opts.StatePath, zerolog.Nop())
	for _, id := range ids {
		r := st.Sources[id]
		if r.Lifecycle != sourceReserved || r.Pending != nil || r.SourceID != id || !r.LeaseDeadline.IsZero() || !r.NextTrialAt.Equal(now.Add(-time.Hour).Add(c.opts.ReserveInterval)) {
			t.Fatal("absent expired trial did not durably return to reserve")
		}
	}
	if due := selectEligibleTrials(st.Sources, nil, now, 1, 2); len(due) != 1 || due[0] != waitingID {
		t.Fatal("restart retained expired trial capacity")
	}
}

func TestReserveReconcileAbsentActiveDoesNotBecomeReserve(t *testing.T) {
	c, st, src, now := reconcileFixture(t, false)
	pf := privateFile{}
	pf.Subscriptions.Sources = []source{{Name: "manual", URL: "https://example.org/manual"}}
	if operationErr := writePrivate(c.opts.PrivatePath, pf); operationErr != nil {
		t.Fatal(operationErr)
	}
	if operationErr := c.reconcileSources(context.Background(), &st, now); operationErr != nil {
		t.Fatal(operationErr)
	}
	r := loadState(c.opts.StatePath, zerolog.Nop()).Sources[sourceIdentity(src)]
	if r.Lifecycle != sourceActive || r.Pending != nil {
		t.Fatal("unexplained active disappearance authorized reserve")
	}
}

func TestReserveReconcileIdenticalProposalSavesEvidenceOnce(t *testing.T) {
	for _, dirty := range []bool{false, true} {
		t.Run(strconv.FormatBool(dirty), func(t *testing.T) {
			c, st, src, now := reconcileFixture(t, false)
			id := sourceIdentity(src)
			r := st.Sources[id]
			r.Pending = nil
			if dirty {
				r.LastGeneration = "fresh-evidence"
			}
			st.Sources[id] = r
			st.dirty = dirty
			pf := privateFile{}
			pf.Subscriptions.Sources = []source{src}
			writes := 0
			c.lifecycleFault = func(point string) error {
				if point == "state-save" {
					writes++
				}
				if point == "temp-write" || point == "final-state-save" || point == "yaml-directory-sync" {
					t.Errorf("unnecessary unchanged-cycle operation: %s", point)
				}
				return nil
			}
			if err := withSourceWriteLock(context.Background(), c.opts.StatePath, func() error {
				return c.reconcileSourcesBatchLocked(context.Background(), &st, now, &pf, nil)
			}); err != nil {
				t.Fatal(err)
			}
			assertIdenticalProposalEvidence(t, c, st, id, dirty, writes)
		})
	}
}

func TestReserveReconcileProposalWithoutTransitionsSyncsYAML(t *testing.T) {
	c, st, src, now := reconcileFixture(t, false)
	id := sourceIdentity(src)
	r := st.Sources[id]
	r.Pending = nil
	st.Sources[id] = r
	st.dirty = false
	added := source{Name: "additional", URL: "https://example.org/sub", Managed: true}
	pf := privateFile{}
	pf.Subscriptions.Sources = []source{src, added}
	synced := false
	c.lifecycleFault = func(point string) error {
		if point == "directory-sync" {
			synced = true
			return errors.New("YAML directory sync failed")
		}
		if point == "final-state-save" {
			t.Error("empty finalization saved state")
		}
		return nil
	}
	if operationErr := c.reconcileSourcesBatchLocked(context.Background(), &st, now, &pf, nil); operationErr == nil || !synced {
		t.Fatal("discovery-only YAML write did not enforce directory durability")
	}
}

func BenchmarkReserveReconcileActiveIdenticalProposal(b *testing.B) {
	for _, n := range []int{80, 800} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			c, _, _, now := reconcileFixture(b, false)
			st, pf, _ := reserveFixture(n, now, sourceActive)
			if operationErr := writePrivate(c.opts.PrivatePath, pf); operationErr != nil {
				b.Fatal(operationErr)
			}
			if operationErr := saveState(c.opts.StatePath, st); operationErr != nil {
				b.Fatal(operationErr)
			}
			b.ResetTimer()
			for range b.N {
				if err := withSourceWriteLock(context.Background(), c.opts.StatePath, func() error {
					return c.reconcileSourcesBatchLocked(context.Background(), &st, now, &pf, nil)
				}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkReserveReconcileNoChange(b *testing.B) {
	for _, n := range []int{80, 800} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			c, st, src, now := reconcileFixture(b, false)
			st.Sources = make(map[string]reserveRecord, n)
			for i := range n {
				s := src
				s.Name = fmt.Sprintf("source-%d", i)
				id := sourceIdentity(s)
				st.Sources[id] = reserveRecord{Descriptor: s, SourceID: id, Lifecycle: sourceReserved}
			}
			st.dirty = false
			b.ResetTimer()
			for range b.N {
				if operationErr := c.reconcileSources(context.Background(), &st, now); operationErr != nil {
					b.Fatal(operationErr)
				}
			}
		})
	}
}

func checkReconcileCrashBoundary(t *testing.T, admit bool, stage string) {
	t.Helper()
	c, st, src, now := reconcileFixture(t, admit)
	before, err := os.ReadFile(c.opts.PrivatePath)
	if err != nil {
		t.Fatal(err)
	}
	planned := st.Sources[sourceIdentity(src)].Pending
	fired := false
	c.lifecycleFault = func(point string) error {
		if point == stage && !fired {
			fired = true
			return errors.New("injected")
		}
		return nil
	}
	if operationErr := c.reconcileSources(context.Background(), &st, now); operationErr == nil {
		t.Fatal("fault did not stop transaction")
	}
	disk := loadState(c.opts.StatePath, zerolog.Nop())
	if len(disk.Sources) != 1 || len(disk.Dead) != 0 {
		t.Fatal("descriptor lost or dead stamped")
	}
	assertReconcileUnwrittenIntent(t, c, disk, src, stage, before)

	if disk.Sources[sourceIdentity(src)].Pending == nil {
		r := disk.Sources[sourceIdentity(src)]
		r.Pending = planned
		disk.Sources[sourceIdentity(src)] = r
		disk.dirty = true
	}
	c.lifecycleFault = nil
	replayStarted := time.Now()
	if operationErr := c.reconcileSources(context.Background(), &disk, now.Add(time.Minute)); operationErr != nil {
		t.Fatal(operationErr)
	}
	assertReconcileReplayApplied(t, c, disk, src, admit, now, replayStarted)
}

func assertReconcileUnwrittenIntent(t *testing.T, c *Crawler, disk state, src source, stage string, before []byte) {
	t.Helper()
	if stage == "before-intent" || stage == "state-temp-write" || stage == "state-file-sync" || stage == "state-rename" {
		if disk.Sources[sourceIdentity(src)].Pending != nil {
			t.Fatal("unwritten journal appeared on disk")
		}
		after, err := os.ReadFile(c.opts.PrivatePath)
		if err != nil || string(before) != string(after) {
			t.Fatal("YAML changed before durable intent")
		}
	}
}

func assertReconcileReplayApplied(t *testing.T, c *Crawler, disk state, src source, admit bool, now, replayStarted time.Time) {
	t.Helper()
	pf, _, err := loadPrivate(c.opts.PrivatePath)
	if err != nil {
		t.Fatal(err)
	}
	want := 0
	if admit {
		want = 1
	}
	if len(pf.Subscriptions.Sources) != want {
		t.Fatal("incorrect application")
	}
	rec := disk.Sources[sourceIdentity(src)]
	if rec.Pending != nil {
		t.Fatal("intent not finalized")
	}
	if admit && (!rec.LeaseDeadline.Equal(now.Add(3*time.Hour)) || rec.AdmittedAt.Before(replayStarted)) {
		t.Fatal("lease extended or fence lost")
	}
}

func reconcileOwnershipFixture(t *testing.T, c *Crawler, src source, kind string) source {
	t.Helper()
	pf := privateFile{}
	incumbent := src
	switch kind {
	case "manual":
		incumbent.Managed = false
		pf.Subscriptions.Sources = []source{incumbent}
	case "edited", "different-hwid":
		incumbent.HWID = "replacement"
		pf.Subscriptions.Sources = []source{incumbent}
	case "collision":
		incumbent.URL = "https://example.org/other"
		incumbent.Managed = false
		pf.Subscriptions.Sources = []source{incumbent}
	case "curated":
		p := filepath.Join(t.TempDir(), "curated.yaml")
		pf.Subscriptions.Sources = []source{src}
		if operationErr := writePrivate(p, pf); operationErr != nil {
			t.Fatal(operationErr)
		}
		c.opts.CuratedPaths = []string{p}
		pf.Subscriptions.Sources = nil
	case "missing-curated", "malformed-curated":
		p := filepath.Join(t.TempDir(), "curated.yaml")
		c.opts.CuratedPaths = []string{p}
		if kind == "malformed-curated" {
			if operationErr := os.WriteFile(p, []byte("["), 0o600); operationErr != nil {
				t.Fatal(operationErr)
			}
		}
	}
	if operationErr := writePrivate(c.opts.PrivatePath, pf); operationErr != nil {
		t.Fatal(operationErr)
	}
	if kind == "missing-private" {
		if operationErr := os.Remove(c.opts.PrivatePath); operationErr != nil {
			t.Fatal(operationErr)
		}
	}
	if kind == "malformed-private" {
		if operationErr := os.WriteFile(c.opts.PrivatePath, []byte("["), 0o600); operationErr != nil {
			t.Fatal(operationErr)
		}
	}
	return incumbent
}

func occupiedOwnershipFixture(t *testing.T, c *Crawler, src source, kind string) {
	t.Helper()
	pf := privateFile{}
	incumbent := src
	switch kind {
	case "manual":
		incumbent.Managed = false
	case "descriptor":
		incumbent.HWID = "new-device"
	case "curated":
		p := filepath.Join(t.TempDir(), "curated.yaml")
		pf.Subscriptions.Sources = []source{src}
		if operationErr := writePrivate(p, pf); operationErr != nil {
			t.Fatal(operationErr)
		}
		c.opts.CuratedPaths = []string{p}
	}
	pf.Subscriptions.Sources = []source{incumbent}
	if operationErr := writePrivate(c.opts.PrivatePath, pf); operationErr != nil {
		t.Fatal(operationErr)
	}
}

func assertIdenticalProposalEvidence(t *testing.T, c *Crawler, st state, id string, dirty bool, writes int) {
	t.Helper()
	want := 0
	if dirty {
		want = 1
	}
	if writes != want || st.dirty {
		t.Fatalf("state writes=%d, want %d; dirty=%t", writes, want, st.dirty)
	}
	if dirty && loadState(c.opts.StatePath, zerolog.Nop()).Sources[id].LastGeneration != "fresh-evidence" {
		t.Fatal("no-change exit lost consumed evidence")
	}
}
