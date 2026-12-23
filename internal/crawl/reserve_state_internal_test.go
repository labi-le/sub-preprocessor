package crawl

import (
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

func TestLifecycleMigrationResetsExclusiveStreaks(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	st := state{
		Productive:    map[string]channelState{"synthetic": {FirstSeen: now.Add(-time.Hour), LastSubAt: now}},
		Managed:       map[string]managedState{"https://example.invalid/a": {LastLiveAt: now}},
		Dead:          map[string]time.Time{"https://example.invalid/dead": now.Add(time.Hour)},
		Ladders:       map[string]time.Time{"synthetic": now},
		Repos:         map[string]repoState{"synthetic/repo": {FirstSeen: now, LastFileAt: now}},
		GitHub:        ghCursor{Code: 3, Repo: 4},
		BulkPruneAt:   now,
		BulkPruneURLs: []string{"https://example.invalid/dead"},
		Probation:     map[string]probationState{"five": {Barren: 5}, "six": {Barren: 6}},
	}
	pf := privateFile{}
	pf.Subscriptions.Sources = []source{
		{Name: "five", URL: "https://example.invalid/a", Feed: "synthetic", Managed: true, HWID: "test-device"},
		{Name: "six", URL: "https://example.invalid/b", Managed: true},
	}
	before := st
	if operationErr := st.migrateLifecycle(pf, now); operationErr != nil {
		t.Fatal(operationErr)
	}
	if st.SchemaVersion != lifecycleSchemaVersion || !st.dirty || len(st.Sources) != 2 || len(st.Probation) != 0 {
		t.Fatal("migration did not replace legacy evidence with lifecycle records")
	}
	for _, src := range pf.Subscriptions.Sources {
		id := sourceIdentity(src)
		want := reserveRecord{Descriptor: src, SourceID: id, Lifecycle: sourceActive}
		if got := st.Sources[id]; !reflect.DeepEqual(got, want) {
			t.Fatalf("fresh lifecycle record differs from descriptor-only active record: %#v", got)
		}
	}
	path := filepath.Join(t.TempDir(), "state.json")
	if operationErr := saveState(path, st); operationErr != nil {
		t.Fatal(operationErr)
	}
	reloaded := loadState(path, zerolog.Nop())
	if reloaded.loadFailed || !reflect.DeepEqual(reloaded.Sources, st.Sources) {
		t.Fatal("persisted migration lost lifecycle descriptors")
	}
	// Compare every unrelated persisted field, including liveness and ladder history.
	reloaded.SchemaVersion = 0
	reloaded.Sources = nil
	reloaded.Probation = before.Probation
	if !reflect.DeepEqual(reloaded, before) {
		t.Fatal("migration changed unrelated persistent history")
	}
}

func TestLifecycleMigrationExcludesManualAndInline(t *testing.T) {
	t.Parallel()
	pf := privateFile{}
	pf.Subscriptions.Sources = []source{
		{Name: "manual", URL: "https://example.invalid/manual", Feed: "synthetic"},
		{Name: "inline", URL: "https://example.invalid/inline", Body: "synthetic body", Managed: true},
		{Name: "empty", Managed: true},
		{Name: "eligible", URL: "https://example.invalid/eligible", Managed: true},
	}
	st := state{}
	if operationErr := st.migrateLifecycle(pf, time.Now()); operationErr != nil {
		t.Fatal(operationErr)
	}
	if len(st.Sources) != 1 || st.Sources[sourceIdentity(pf.Subscriptions.Sources[3])].Descriptor != pf.Subscriptions.Sources[3] {
		t.Fatal("migration must select marked URL-only sources, not names or feeds")
	}
}

func TestLifecycleMigrationRefusesUnsupportedState(t *testing.T) {
	t.Parallel()
	for _, version := range []int{-1, 2} {
		st := state{SchemaVersion: version}
		if operationErr := st.migrateLifecycle(privateFile{}, time.Now()); operationErr == nil {
			t.Fatalf("accepted schema %d", version)
		}
		path := filepath.Join(t.TempDir(), "state.json")
		original := []byte(`{"schema_version":` + strconv.Itoa(version) + `,"productive":{}}`)
		if operationErr := os.WriteFile(path, original, stateFileMode); operationErr != nil {
			t.Fatal(operationErr)
		}
		loaded := loadState(path, zerolog.Nop())
		if !loaded.loadFailed {
			t.Fatal("unsupported state was not marked unreadable")
		}
		if operationErr := saveState(path, st); operationErr == nil {
			t.Fatal("unsupported in-memory schema was writable")
		}
		_ = saveState(path, loaded)
		got, err := os.ReadFile(path)
		if err != nil || string(got) != string(original) {
			t.Fatal("unsupported state was overwritten")
		}
	}
	assertMalformedLifecycleStatePreserved(t)

	st := state{loadFailed: true}
	if st.migrateLifecycle(privateFile{}, time.Now()) == nil || st.dirty {
		t.Fatal("failed load authorized migration")
	}
}

func TestLifecycleMigrationIsIdempotent(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	src := source{Name: "trial", URL: "https://example.invalid/trial", Managed: true, HWID: "synthetic"}
	pf := privateFile{}
	pf.Subscriptions.Sources = []source{src}
	st := state{}
	if operationErr := st.migrateLifecycle(pf, now); operationErr != nil {
		t.Fatal(operationErr)
	}
	id := sourceIdentity(src)
	record := st.Sources[id]
	record.Lifecycle = sourceTrial
	record.AdmittedAt = now
	record.LeaseDeadline = now.Add(3 * time.Hour)
	record.NextTrialAt = now.Add(24 * time.Hour)
	record.LastGeneration = "synthetic:1"
	record.ZeroStreak = 2
	record.Pending = &transitionIntent{ID: 7, Expected: src, Desired: src, From: sourceTrial, To: sourceReserved, Reason: "lease-expired", RecordedAt: now, LeaseDeadline: record.LeaseDeadline}
	st.Sources[id] = record
	st.NextTransition = 7
	st.dirty = false
	if operationErr := st.migrateLifecycle(privateFile{}, now.Add(time.Hour)); operationErr != nil {
		t.Fatal(operationErr)
	}
	if st.dirty || st.NextTransition != 7 || !reflect.DeepEqual(st.Sources[id], record) {
		t.Fatal("second migration reset trial evidence, intent or deadlines")
	}
}

func assertMalformedLifecycleStatePreserved(t *testing.T) {
	t.Helper()
	for _, raw := range []string{`{"productive":`, `null`, `[]`} {
		path := filepath.Join(t.TempDir(), "state.json")
		if operationErr := os.WriteFile(path, []byte(raw), stateFileMode); operationErr != nil {
			t.Fatal(operationErr)
		}
		st := loadState(path, zerolog.Nop())
		if !st.loadFailed || st.migrateLifecycle(privateFile{}, time.Now()) == nil {
			t.Fatal("malformed state authorized migration")
		}
		_ = saveState(path, st)
		got, err := os.ReadFile(path)
		if err != nil || string(got) != raw {
			t.Fatal("malformed state was overwritten")
		}
	}
}
