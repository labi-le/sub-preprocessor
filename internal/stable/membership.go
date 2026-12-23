package stable

import (
	"bytes"

	"domains.lst/sub-preprocessor/internal/preprocess"
)

type MembershipEdge struct {
	EntryIndex  int
	SourceIndex int
	Verified    bool
}

type Membership struct {
	Edges []MembershipEdge
}

type MergeResult struct {
	Entries    []Entry
	Membership Membership
	Sources    []preprocess.SourceEvidence
}

type selectedMembership struct {
	start, end           int
	lastSource, lastEdge int
}

type membershipBuilder struct {
	arena    []byte
	selected []selectedMembership
	edges    []MembershipEdge
}

func (m *membershipBuilder) reserveSelected(want int) {
	selected := make([]selectedMembership, len(m.selected), want)
	copy(selected, m.selected)
	m.selected = selected
}

func (m *membershipBuilder) selectEntry(identity []byte) {
	if len(identity) > cap(m.arena)-len(m.arena) {
		average := len(identity)
		if len(m.selected) > 0 {
			average = max(average, len(m.arena)/len(m.selected))
		}
		// Cap the initial speculation; later growth stays geometric to avoid repeated full copies.
		const initialArenaBudget = 64 << 10
		extra := max(len(identity), cap(m.arena), min(initialArenaBudget, average*(cap(m.selected)-len(m.selected))))
		arena := make([]byte, len(m.arena), len(m.arena)+extra)
		copy(arena, m.arena)
		m.arena = arena
	}
	start := len(m.arena)
	m.arena = append(m.arena, identity...)
	m.selected = append(m.selected, selectedMembership{
		start: start, end: len(m.arena), lastSource: -1,
	})
}

func (m *membershipBuilder) matches(entry int, identity []byte) bool {
	s := m.selected[entry]
	return s.end > s.start && bytes.Equal(m.arena[s.start:s.end], identity)
}

func (m *membershipBuilder) add(entry, source int, verified bool) {
	s := &m.selected[entry]
	if s.lastSource == source {
		m.edges[s.lastEdge].Verified = m.edges[s.lastEdge].Verified || verified
		return
	}
	s.lastSource = source
	s.lastEdge = len(m.edges)
	m.edges = append(m.edges, MembershipEdge{EntryIndex: entry, SourceIndex: source, Verified: verified})
}

func mergeUnknown(e *preprocess.SourceEvidence) {
	e.Complete = false
	e.Unknown++
}
