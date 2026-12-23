package stable

import (
	"context"
	"fmt"
	"net/netip"
	"strings"
	"time"

	"domains.lst/sub-preprocessor/internal/sourceoutcome"
)

type OutcomeReporter interface {
	ObserveOutcomes(*sourceoutcome.Snapshot)
	InvalidateOutcomes()
}

// Surviving uncertainty travels on edges so a trusted later failure can settle it.
// Removed nodes and decoder omissions have no edge and must remain unknown.
func detachSurvivorEvidence(bodies []SourceBody) {
	for i := range bodies {
		e := &bodies[i].Evidence
		unverified := 0
		for _, n := range bodies[i].Nodes {
			if !n.Verified {
				unverified++
			}
		}
		if unverified > 0 && e.Unknown >= unverified {
			e.Unknown -= unverified
			e.Complete = e.Decoded && e.Unknown == 0
		}
	}
}

func recordProbeEvidence(evidence *gateEvidence, spec *CheckerSpec, entries []Entry, results map[string]ProbeResult) {
	_, bound := spec.Prober.(boundProber)
	for _, entry := range entries {
		r, present := results[entry.Label]
		verdict := ConnectionUnknown
		attributable := bound
		if !bound {
			if colon := strings.LastIndexByte(entry.Addr, ':'); colon >= 0 {
				ip, err := netip.ParseAddr(entry.Addr[:colon])
				attributable = err == nil && ip == entry.IP
			}
		}
		if !attributable || r.Unbound {
			evidence.markUnattributed(entry.Label)
		}
		if present && !r.Unbound && attributable && r.Stage >= StageCondemned && r.Stage <= StagePassed {
			verdict = ConnectionFailed
			if spec.Rounds-r.Successes <= spec.MaxFail && r.MeanMs <= spec.MaxAvgMs {
				verdict = ConnectionPassed
			}
		}
		evidence.record(entry.Label, verdict)
	}
}

func foldSourceOutcomes(spec *CheckerSpec, merged MergeResult, verdicts []ConnectionVerdict) []sourceoutcome.SourceOutcome {
	rows := make([]sourceoutcome.SourceOutcome, 0, len(spec.Sources))
	byID := make(map[string]int, len(spec.Sources))
	rowIndex := make([]int, len(spec.Sources))
	duplicated := false
	for i, src := range spec.Sources {
		id := sourceoutcome.SourceID(src)
		row, exists := byID[id]
		if !exists {
			row = len(rows)
			byID[id] = row
			rows = append(rows, sourceoutcome.SourceOutcome{SourceID: id, Name: src.Name, Feed: src.Feed, Managed: src.Managed, Complete: true})
		} else {
			duplicated = true
		}
		rowIndex[i] = row
		e := merged.Sources[i]
		rows[row].Complete = rows[row].Complete && e.Decoded && e.Complete && e.Unknown == 0
	}
	// Only repeated descriptors need cross-slot deduplication; ordinary edges are already unique.
	var counted map[[2]int]struct{}
	if duplicated {
		counted = make(map[[2]int]struct{})
	}
	for _, edge := range merged.Membership.Edges {
		row := rowIndex[edge.SourceIndex]
		foldMembershipEdge(&rows[row], edge, verdicts[edge.EntryIndex], row, counted)
	}
	for i := range rows {
		switch {
		case rows[i].UsefulNodes > 0:
			rows[i].State = sourceoutcome.Useful
		case rows[i].Complete:
			rows[i].State = sourceoutcome.Zero
		default:
			rows[i].State = sourceoutcome.Unknown
		}
	}
	return rows
}

func foldMembershipEdge(row *sourceoutcome.SourceOutcome, edge MembershipEdge, verdict ConnectionVerdict, rowIndex int, counted map[[2]int]struct{}) {
	switch {
	case verdict == ConnectionFailed:
	case verdict == ConnectionPassed && edge.Verified:
		if counted != nil {
			key := [2]int{rowIndex, edge.EntryIndex}
			if _, exists := counted[key]; exists {
				return
			}
			counted[key] = struct{}{}
		}
		row.UsefulNodes++
	default:
		row.Complete = false
	}
}

func (c *Checker) finishEvaluation(ctx context.Context, spec *CheckerSpec, started time.Time, generation string, merged MergeResult, verdicts []ConnectionVerdict) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("finish evaluation: %w", err)
	}
	reporter, ok := c.reporter.(OutcomeReporter)
	if !ok {
		return nil
	}
	rows := foldSourceOutcomes(spec, merged, verdicts)
	c.outcomeMu.Lock()
	defer c.outcomeMu.Unlock()
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("finish evaluation: %w", err)
	}
	if c.spec.Load() != spec {
		return nil
	}
	reporter.ObserveOutcomes(&sourceoutcome.Snapshot{
		SchemaVersion: sourceoutcome.SchemaVersion, Generation: generation, ConfigGeneration: spec.ConfigGeneration,
		StartedAt: started.UTC(), CompletedAt: time.Now().UTC(), Complete: true, SourceCount: len(rows), Sources: rows,
	})
	return nil
}
