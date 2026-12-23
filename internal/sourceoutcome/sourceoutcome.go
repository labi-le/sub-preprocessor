package sourceoutcome

import (
	"errors"
	"fmt"
	"time"
)

const (
	SchemaVersion    = 1
	MaxSnapshotBytes = 16 << 20
)

type State string

const (
	Unknown State = "unknown"
	Useful  State = "useful"
	Zero    State = "zero"
)

type SourceOutcome struct {
	SourceID    string `json:"source_id"`
	Name        string `json:"name"`
	Feed        string `json:"feed"`
	Managed     bool   `json:"managed"`
	UsefulNodes int    `json:"useful_nodes"`
	Complete    bool   `json:"complete"`
	State       State  `json:"state"`
}

type Snapshot struct {
	SchemaVersion    int             `json:"schema_version"`
	Generation       string          `json:"generation"`
	ConfigGeneration string          `json:"config_generation"`
	StartedAt        time.Time       `json:"started_at"`
	CompletedAt      time.Time       `json:"completed_at"`
	Complete         bool            `json:"complete"`
	SourceCount      int             `json:"source_count"`
	Sources          []SourceOutcome `json:"sources"`
}

func Validate(s *Snapshot) error {
	if s == nil {
		return errors.New("source outcome: nil snapshot")
	}
	if s.SchemaVersion != SchemaVersion {
		return errors.New("source outcome: unsupported schema version")
	}
	if s.Generation == "" || s.ConfigGeneration == "" {
		return errors.New("source outcome: missing generation")
	}
	if !validTime(s.StartedAt) || !validTime(s.CompletedAt) || s.StartedAt.After(s.CompletedAt) {
		return errors.New("source outcome: invalid evaluation timestamps")
	}
	if !s.Complete {
		return errors.New("source outcome: unfinished snapshot")
	}
	if s.Sources == nil || s.SourceCount < 0 || s.SourceCount != len(s.Sources) {
		return errors.New("source outcome: invalid source count or array")
	}
	seen := make(map[string]struct{}, len(s.Sources))
	for i := range s.Sources {
		r := &s.Sources[i]
		if !validSourceID(r.SourceID) {
			return fmt.Errorf("source outcome: row %d has invalid identity", i)
		}
		if _, exists := seen[r.SourceID]; exists {
			return fmt.Errorf("source outcome: row %d repeats identity", i)
		}
		seen[r.SourceID] = struct{}{}
		if r.Name == "" || r.UsefulNodes < 0 {
			return fmt.Errorf("source outcome: row %d has invalid name or count", i)
		}
		if !validRowState(r) {
			return fmt.Errorf("source outcome: row %d has inconsistent state", i)
		}
	}
	return nil
}

func validRowState(r *SourceOutcome) bool {
	switch r.State {
	case Useful:
		return r.UsefulNodes > 0
	case Zero:
		return r.UsefulNodes == 0 && r.Complete
	case Unknown:
		return r.UsefulNodes == 0 && !r.Complete
	}
	return false
}

func validTime(t time.Time) bool {
	return !t.IsZero() && t.UTC().Year() >= 0 && t.UTC().Year() <= 9999
}

func validSourceID(id string) bool {
	const sourceIDHexLength = 64
	if len(id) != sourceIDHexLength {
		return false
	}
	for i := range id {
		c := id[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
