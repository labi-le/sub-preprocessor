package stable

import "strings"

type ConnectionVerdict uint8

const (
	ConnectionUnknown ConnectionVerdict = iota
	ConnectionPassed
	ConnectionFailed
)

type gateEvidence struct {
	byLabel      map[string]int
	verdicts     []ConnectionVerdict
	uncertain    []bool
	unattributed []bool
	passed       []int
	expected     int
}

func newGateEvidence(entries []Entry) *gateEvidence {
	e := &gateEvidence{
		byLabel:   make(map[string]int, len(entries)),
		verdicts:  make([]ConnectionVerdict, len(entries)),
		uncertain: make([]bool, len(entries)),
		passed:    make([]int, len(entries)),
		expected:  1,
	}
	for i := range entries {
		// Fragment labels otherwise retain the entire skipped node's raw payload.
		e.byLabel[strings.Clone(entries[i].Label)] = i
	}
	return e
}

func (e *gateEvidence) expectFilters(count int) { e.expected = 1 + count }

func (e *gateEvidence) record(label string, verdict ConnectionVerdict) {
	i, ok := e.byLabel[label]
	if !ok || e.verdicts[i] == ConnectionFailed {
		return
	}
	switch verdict {
	case ConnectionFailed:
		e.verdicts[i] = ConnectionFailed
	case ConnectionPassed:
		e.passed[i]++
	case ConnectionUnknown:
		e.uncertain[i] = true
	default:
		e.uncertain[i] = true
	}
}

// Later gates reuse the same dial path, so they cannot repair address attribution.
func (e *gateEvidence) markUnattributed(label string) {
	i, ok := e.byLabel[label]
	if !ok {
		return
	}
	if e.unattributed == nil {
		e.unattributed = make([]bool, len(e.verdicts))
	}
	e.unattributed[i] = true
}

func (e *gateEvidence) recordUnknown(survivors []Survivor) {
	for _, s := range survivors {
		e.record(s.Label, ConnectionUnknown)
	}
}

func (e *gateEvidence) finish() []ConnectionVerdict {
	for i := range e.verdicts {
		if e.unattributed != nil && e.unattributed[i] {
			e.verdicts[i] = ConnectionUnknown
			continue
		}
		if e.verdicts[i] == ConnectionFailed {
			continue
		}
		e.verdicts[i] = ConnectionUnknown
		if !e.uncertain[i] && e.passed[i] == e.expected {
			e.verdicts[i] = ConnectionPassed
		}
	}
	return e.verdicts
}
