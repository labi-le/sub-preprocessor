package crawl

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

func recoveryFixture(t *testing.T) (*Crawler, RecoveryCandidate, time.Time) {
	t.Helper()
	dir := t.TempDir()
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	c := &Crawler{opts: Options{PrivatePath: filepath.Join(dir, "private.yaml"), StatePath: filepath.Join(dir, "state.json"), ReserveInterval: 24 * time.Hour}, logger: zerolog.Nop()}
	candidate := RecoveryCandidate{Descriptor: source{Name: "recovered", URL: "https://example.com/sub?token=synthetic-secret", Managed: true}, WithdrawalAt: now.Add(-time.Hour), ExpectedDeadExpiry: now.Add(719 * time.Hour), EvidenceRef: "review/event-1", DescriptorEvidenceRef: "backup/descriptor-1", NoLaterDeathVerified: true}
	if err := writePrivate(c.opts.PrivatePath, privateFile{}); err != nil {
		t.Fatal(err)
	}
	st := state{SchemaVersion: lifecycleSchemaVersion, Dead: map[string]time.Time{candidate.Descriptor.URL: candidate.ExpectedDeadExpiry}}
	if err := saveState(c.opts.StatePath, st); err != nil {
		t.Fatal(err)
	}
	return c, candidate, now
}

func recoveryManifest(t *testing.T, candidates ...RecoveryCandidate) []byte {
	t.Helper()
	b, err := json.Marshal(candidates)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestRecoveryRequiresFullProvenance(t *testing.T) {
	fields := []string{"name", "url", "body", "feed", "managed", "hwid"}
	for _, field := range append(fields, "descriptor_evidence_ref", "evidence_ref", "withdrawal_at", "expected_dead_expiry", "no_later_death_verified") {
		for _, null := range []bool{false, true} {
			t.Run(field+map[bool]string{false: "/missing", true: "/null"}[null], func(t *testing.T) {
				checkRecoveryMissingProvenance(t, field, null)
			})
		}
	}
	for _, kind := range []string{"empty-evidence", "empty-descriptor-evidence", "unverified", "future-withdrawal", "wrong-url", "later-death"} {
		t.Run(kind, func(t *testing.T) {
			c, candidate, now := recoveryFixture(t)
			switch kind {
			case "empty-evidence":
				candidate.EvidenceRef = ""
			case "empty-descriptor-evidence":
				candidate.DescriptorEvidenceRef = ""
			case "unverified":
				candidate.NoLaterDeathVerified = false
			case "future-withdrawal":
				candidate.WithdrawalAt = now.Add(time.Hour)
			case "wrong-url":
				candidate.Descriptor.URL += "x"
			case "later-death":
				candidate.ExpectedDeadExpiry = candidate.ExpectedDeadExpiry.Add(-time.Second)
			}
			report, err := ImportRecovery(context.Background(), c.opts, bytes.NewReader(recoveryManifest(t, candidate)), now)
			if err != nil || report.Imported != 0 || report.Unresolved+report.Conflicting != 1 {
				t.Fatalf("report=%+v err=%v", report, err)
			}
		})
	}
}

func TestRecoverySelectiveIdempotentImport(t *testing.T) {
	c, a, now := recoveryFixture(t)
	b := a
	b.Descriptor.Name = "second"
	b.Descriptor.URL = "https://example.org/second"
	st := loadState(c.opts.StatePath, zerolog.Nop())
	st.Dead[b.Descriptor.URL] = b.ExpectedDeadExpiry
	for _, u := range []string{"https://example.org/ambiguous1", "https://example.org/ambiguous2", "https://example.org/ambiguous3"} {
		st.Dead[u] = a.ExpectedDeadExpiry
	}
	if err := saveState(c.opts.StatePath, st); err != nil {
		t.Fatal(err)
	}
	manifest := recoveryManifest(t, a, b)
	report, err := ImportRecovery(context.Background(), c.opts, bytes.NewReader(manifest), now)
	if err != nil || report.Imported != 2 {
		t.Fatalf("report=%+v err=%v", report, err)
	}
	st = loadState(c.opts.StatePath, zerolog.Nop())
	if len(st.Dead) != 3 || len(st.Sources) != 2 {
		t.Fatal("nonselective recovery")
	}
	ar, br := st.Sources[sourceIdentity(a.Descriptor)], st.Sources[sourceIdentity(b.Descriptor)]
	if ar.Descriptor != a.Descriptor || br.Descriptor != b.Descriptor || ar.Lifecycle != sourceReserved || ar.Pending != nil || ar.NextTrialAt.Before(now) || br.NextTrialAt.Before(ar.NextTrialAt) {
		t.Fatal("lost descriptor or import priority")
	}
	before, err := os.ReadFile(c.opts.StatePath)
	if err != nil {
		t.Fatal(err)
	}
	report, err = ImportRecovery(context.Background(), c.opts, bytes.NewReader(manifest), now.Add(time.Hour))
	if err != nil || report.AlreadyPresent != 2 || report.Imported != 0 {
		t.Fatalf("report=%+v err=%v", report, err)
	}
	after, _ := os.ReadFile(c.opts.StatePath)
	if !bytes.Equal(before, after) {
		t.Fatal("idempotent import rewrote state")
	}
}

func TestRecoveryOwnership(t *testing.T) {
	for _, kind := range []string{"active", "manual", "different-hwid", "same-name", "curated-url", "curated-name"} {
		t.Run(kind, func(t *testing.T) {
			c, candidate, now := recoveryFixture(t)
			incumbent := candidate.Descriptor
			switch kind {
			case "manual":
				incumbent.Managed = false
			case "different-hwid":
				incumbent.HWID = "operator"
			case "same-name", "curated-name":
				incumbent.URL = "https://example.org/incumbent"
			}
			pf := privateFile{}
			pf.Subscriptions.Sources = []source{incumbent}
			path := c.opts.PrivatePath
			if strings.HasPrefix(kind, "curated") {
				path = filepath.Join(t.TempDir(), "curated.yaml")
				c.opts.CuratedPaths = []string{path}
			}
			if err := writePrivate(path, pf); err != nil {
				t.Fatal(err)
			}
			before, _ := os.ReadFile(path)
			report, err := ImportRecovery(context.Background(), c.opts, bytes.NewReader(recoveryManifest(t, candidate)), now)
			if err != nil || report.Conflicting != 1 {
				t.Fatalf("report=%+v err=%v", report, err)
			}
			after, _ := os.ReadFile(path)
			st := loadState(c.opts.StatePath, zerolog.Nop())
			if !bytes.Equal(before, after) || len(st.Sources) != 0 || !st.Dead[candidate.Descriptor.URL].Equal(candidate.ExpectedDeadExpiry) {
				t.Fatal("operator ownership overwritten")
			}
		})
	}
}

func TestRecoveryCrashBeforeDeadClear(t *testing.T) {
	for _, stage := range []string{"state-temp-write", "state-file-sync", "state-rename", "state-directory-sync", "after-intent", "final-state-save"} {
		t.Run(stage, func(t *testing.T) {
			checkRecoveryCrashRetry(t, stage)
		})
	}
	t.Run("later-stamp-on-replay", func(t *testing.T) {
		c, candidate, now := recoveryFixture(t)
		c.lifecycleFault = func(point string) error {
			if point == "after-intent" {
				return errors.New("injected")
			}
			return nil
		}
		_, _ = c.importRecovery(context.Background(), bytes.NewReader(recoveryManifest(t, candidate)), now)
		st := loadState(c.opts.StatePath, zerolog.Nop())
		later := candidate.ExpectedDeadExpiry.Add(time.Hour)
		st.Dead[candidate.Descriptor.URL] = later
		if err := saveState(c.opts.StatePath, st); err != nil {
			t.Fatal(err)
		}
		c.lifecycleFault = nil
		if err := c.reconcileSources(context.Background(), &st, now); err != nil {
			t.Fatal(err)
		}
		if !st.Dead[candidate.Descriptor.URL].Equal(later) || st.Sources[sourceIdentity(candidate.Descriptor)].Pending != nil {
			t.Fatal("later definitive death cleared")
		}
	})
}

func TestRecoveryReplayPreservesOwnership(t *testing.T) {
	for _, curated := range []bool{false, true} {
		t.Run(map[bool]string{false: "private", true: "curated"}[curated], func(t *testing.T) {
			c, candidate, now := recoveryFixture(t)
			c.lifecycleFault = func(point string) error {
				if point == "after-intent" {
					return errors.New("injected")
				}
				return nil
			}
			_, _ = c.importRecovery(context.Background(), bytes.NewReader(recoveryManifest(t, candidate)), now)
			pf := privateFile{}
			pf.Subscriptions.Sources = []source{candidate.Descriptor}
			path := c.opts.PrivatePath
			if curated {
				path = filepath.Join(t.TempDir(), "curated.yaml")
				c.opts.CuratedPaths = []string{path}
				pf.Subscriptions.Sources[0].URL = "https://example.org/operator"
			}
			if err := writePrivate(path, pf); err != nil {
				t.Fatal(err)
			}
			before, _ := os.ReadFile(path)
			st := loadState(c.opts.StatePath, zerolog.Nop())
			c.lifecycleFault = nil
			if err := c.reconcileSources(context.Background(), &st, now); err != nil {
				t.Fatal(err)
			}
			after, _ := os.ReadFile(path)
			if !bytes.Equal(before, after) || !st.Dead[candidate.Descriptor.URL].Equal(candidate.ExpectedDeadExpiry) || st.Sources[sourceIdentity(candidate.Descriptor)].Pending != nil {
				t.Fatal("replay seized operator ownership")
			}
		})
	}
}

func TestRecoveryDoesNotAdmitPendingTrials(t *testing.T) {
	c, candidate, now := recoveryFixture(t)
	st := loadState(c.opts.StatePath, zerolog.Nop())
	src := source{Name: "pending", URL: "https://example.org/pending", Managed: true}
	id := sourceIdentity(src)
	st.NextTransition = 1
	st.Sources = map[string]reserveRecord{id: {Descriptor: src, SourceID: id, Lifecycle: sourceReserved, Pending: &transitionIntent{ID: 1, Expected: src, Desired: src, From: sourceReserved, To: sourceTrial, WantPresent: true, LeaseDeadline: now.Add(time.Hour)}}}
	if err := saveState(c.opts.StatePath, st); err != nil {
		t.Fatal(err)
	}
	report, err := ImportRecovery(context.Background(), c.opts, bytes.NewReader(recoveryManifest(t, candidate)), now)
	if err != nil || report.Imported != 1 {
		t.Fatalf("report=%+v err=%v", report, err)
	}
	own, err := readOwnership(c.opts.PrivatePath, nil)
	if err != nil {
		t.Fatal(err)
	}
	st = loadState(c.opts.StatePath, zerolog.Nop())
	if len(own.Private.Subscriptions.Sources) != 0 || st.Sources[id].Lifecycle != sourceReserved || st.Sources[id].Pending == nil {
		t.Fatal("recovery admitted an unrelated trial")
	}
}

func TestRecoveryStrictManifestAndCancellation(t *testing.T) {
	for _, input := range []string{"null", "{}", "[null]", "[] []", "[{\"descriptor\":{},\"descriptor\":{}}]", "[{\"unknown\":true}]", strings.Repeat(" ", recoveryManifestLimit+1)} {
		c, _, now := recoveryFixture(t)
		if _, err := ImportRecovery(context.Background(), c.opts, strings.NewReader(input), now); err == nil {
			t.Fatal("accepted invalid manifest")
		}
	}
	c, candidate, now := recoveryFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := ImportRecovery(ctx, c.opts, bytes.NewReader(recoveryManifest(t, candidate)), now); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation: %v", err)
	}
}

func checkRecoveryMissingProvenance(t *testing.T, field string, null bool) {
	t.Helper()
	c, candidate, now := recoveryFixture(t)
	var rows []map[string]json.RawMessage
	if err := json.Unmarshal(recoveryManifest(t, candidate), &rows); err != nil {
		t.Fatal(err)
	}
	target := rows[0]
	if slices.Contains([]string{"name", "url", "body", "feed", "managed", "hwid"}, field) {
		descriptor := target["descriptor"]
		target = nil
		if err := json.Unmarshal(descriptor, &target); err != nil {
			t.Fatal(err)
		}
	}
	if null {
		target[field] = json.RawMessage("null")
	} else {
		delete(target, field)
	}
	if slices.Contains([]string{"name", "url", "body", "feed", "managed", "hwid"}, field) {
		rows[0]["descriptor"], _ = json.Marshal(target)
	}
	b, _ := json.Marshal(rows)
	report, err := ImportRecovery(context.Background(), c.opts, bytes.NewReader(b), now)
	if err != nil || report.Unresolved != 1 {
		t.Fatalf("report=%+v err=%v", report, err)
	}
	st := loadState(c.opts.StatePath, zerolog.Nop())
	if len(st.Sources) != 0 || !st.Dead[candidate.Descriptor.URL].Equal(candidate.ExpectedDeadExpiry) {
		t.Fatal("unproven candidate mutated state")
	}
}

func checkRecoveryCrashRetry(t *testing.T, stage string) {
	t.Helper()
	c, candidate, now := recoveryFixture(t)
	c.lifecycleFault = func(point string) error {
		if point == stage {
			return errors.New("injected secret")
		}
		return nil
	}
	_, err := c.importRecovery(context.Background(), bytes.NewReader(recoveryManifest(t, candidate)), now)
	if err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatal("missing or leaking persistence failure")
	}
	st := loadState(c.opts.StatePath, zerolog.Nop())
	if _, ok := st.Dead[candidate.Descriptor.URL]; !ok && st.Sources[sourceIdentity(candidate.Descriptor)].Descriptor != candidate.Descriptor {
		t.Fatal("unrecorded cleared URL")
	}
	c.lifecycleFault = nil
	report, err := c.importRecovery(context.Background(), bytes.NewReader(recoveryManifest(t, candidate)), now)
	if err != nil || report.Imported+report.AlreadyPresent != 1 {
		t.Fatalf("retry=%+v err=%v", report, err)
	}
	st = loadState(c.opts.StatePath, zerolog.Nop())
	if len(st.Dead) != 0 || st.Sources[sourceIdentity(candidate.Descriptor)].Pending != nil {
		t.Fatal("retry failed to converge")
	}
}
