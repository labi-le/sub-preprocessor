package sourceoutcome

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"
	"time"

	"domains.lst/sub-preprocessor/internal/config"
)

func TestSourceIdentityFullDescriptor(t *testing.T) {
	base := config.SubscriptionSource{Name: "name", URL: "https://example.test/sub", Body: "body", Feed: "feed", HWID: "hwid", Managed: true}
	id := SourceID(base)
	if SourceID(base) != id || len(id) != 64 {
		t.Fatal("identity must be stable and 64 hex characters")
	}
	changes := []struct {
		name   string
		change func(*config.SubscriptionSource)
	}{
		{"name", func(s *config.SubscriptionSource) { s.Name += " " }},
		{"url", func(s *config.SubscriptionSource) { s.URL += "/" }},
		{"body", func(s *config.SubscriptionSource) { s.Body += "\n" }},
		{"feed", func(s *config.SubscriptionSource) { s.Feed = "FEED" }},
		{"hwid", func(s *config.SubscriptionSource) { s.HWID += "2" }},
		{"managed", func(s *config.SubscriptionSource) { s.Managed = false }},
	}
	for _, tc := range changes {
		t.Run(tc.name, func(t *testing.T) {
			s := base
			tc.change(&s)
			if SourceID(s) == id {
				t.Fatal("descriptor change inherited identity")
			}
		})
	}
	if SourceID(config.SubscriptionSource{Name: "ab", URL: "c"}) == SourceID(config.SubscriptionSource{Name: "a", URL: "bc"}) {
		t.Fatal("ambiguous concatenations share identity")
	}
	// Explicit wire bytes pin the domain, byte lengths, field order and flag.
	wire := "source-outcome/source/v1" + "\x00\x00\x00\x00\x00\x00\x00\x02é" +
		"\x00\x00\x00\x00\x00\x00\x00\x01u" + "\x00\x00\x00\x00\x00\x00\x00\x01b" +
		"\x00\x00\x00\x00\x00\x00\x00\x01f" + "\x00\x00\x00\x00\x00\x00\x00\x01h" + "\x01"
	want := sha256.Sum256([]byte(wire))
	if got := SourceID(config.SubscriptionSource{Name: "é", URL: "u", Body: "b", Feed: "f", HWID: "h", Managed: true}); got != hex.EncodeToString(want[:]) {
		t.Fatalf("descriptor encoding mismatch: %s", got)
	}
}

func validSnapshot() Snapshot {
	return Snapshot{
		SchemaVersion: 1, Generation: "epoch:1", ConfigGeneration: "epoch:2",
		StartedAt:   time.Date(2026, 12, 23, 1, 0, 0, 0, time.UTC),
		CompletedAt: time.Date(2026, 12, 23, 2, 0, 0, 0, time.UTC),
		Complete:    true, SourceCount: 1,
		Sources: []SourceOutcome{{SourceID: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", Name: "source", State: Zero, Complete: true}},
	}
}

func TestSnapshotValidate(t *testing.T) {
	if Validate(nil) == nil {
		t.Fatal("nil snapshot accepted")
	}
	cases := []struct {
		name   string
		change func(*Snapshot)
	}{
		{"schema", func(s *Snapshot) { s.SchemaVersion = 2 }},
		{"generation", func(s *Snapshot) { s.Generation = "" }},
		{"policy", func(s *Snapshot) { s.ConfigGeneration = "" }},
		{"incomplete", func(s *Snapshot) { s.Complete = false }},
		{"negative count", func(s *Snapshot) { s.SourceCount = -1 }},
		{"count mismatch", func(s *Snapshot) { s.SourceCount = 2 }},
		{"nil sources", func(s *Snapshot) { s.Sources = nil; s.SourceCount = 0 }},
		{"short id", func(s *Snapshot) { s.Sources[0].SourceID = "abc" }},
		{"uppercase id", func(s *Snapshot) {
			s.Sources[0].SourceID = "ABCDEF0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcd"
		}},
		{"nonhex id", func(s *Snapshot) {
			s.Sources[0].SourceID = "g123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
		}},
		{"duplicate id", func(s *Snapshot) { s.Sources = append(s.Sources, s.Sources[0]); s.SourceCount = 2 }},
		{"empty name", func(s *Snapshot) { s.Sources[0].Name = "" }},
		{"negative useful", func(s *Snapshot) { s.Sources[0].UsefulNodes = -1 }},
		{"invalid state", func(s *Snapshot) { s.Sources[0].State = "invalid" }},
		{"useful without nodes", func(s *Snapshot) { s.Sources[0].State = Useful }},
		{"zero with nodes", func(s *Snapshot) { s.Sources[0].UsefulNodes = 1 }},
		{"incomplete zero", func(s *Snapshot) { s.Sources[0].Complete = false }},
		{"complete unknown", func(s *Snapshot) { s.Sources[0].State = Unknown }},
		{"unknown with nodes", func(s *Snapshot) {
			s.Sources[0].State = Unknown
			s.Sources[0].Complete = false
			s.Sources[0].UsefulNodes = 1
		}},
		{"zero completion", func(s *Snapshot) { s.CompletedAt = time.Time{} }},
		{"unencodable UTC", func(s *Snapshot) { s.CompletedAt = time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := validSnapshot()
			tc.change(&s)
			if Validate(&s) == nil {
				t.Fatal("invalid snapshot accepted")
			}
		})
	}
	for _, row := range []SourceOutcome{
		{State: Zero, Complete: true},
		{State: Unknown},
		{State: Useful, UsefulNodes: 1},
		{State: Useful, UsefulNodes: 1, Complete: true},
	} {
		s := validSnapshot()
		row.SourceID, row.Name = s.Sources[0].SourceID, "source"
		s.Sources[0] = row
		if err := Validate(&s); err != nil {
			t.Fatalf("valid state rejected: %v", err)
		}
	}
	s := validSnapshot()
	s.Sources, s.SourceCount = []SourceOutcome{}, 0
	s.StartedAt = s.CompletedAt.In(time.FixedZone("offset", 3600))
	if err := Validate(&s); err != nil {
		t.Fatalf("empty snapshot/equal UTC instants rejected: %v", err)
	}
}
