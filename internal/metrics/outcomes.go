package metrics

import (
	"encoding/json"
	"net/http"
	"strconv"

	"github.com/rs/zerolog/log"

	"domains.lst/sub-preprocessor/internal/sourceoutcome"
)

type outcomeFrame struct {
	snapshot *sourceoutcome.Snapshot
	json     []byte
	length   string
	gauges   []outcomeGauge
}

type outcomeGauge struct {
	labels   []byte
	useful   float64
	complete bool
	state    sourceoutcome.State
}

// ObserveOutcomes takes ownership: callers must not mutate s or its Sources
// after transfer, so scrapes can retain the frame without locks or copies.
func (m *Metrics) ObserveOutcomes(s *sourceoutcome.Snapshot) {
	if sourceoutcome.Validate(s) != nil {
		m.rejectOutcomes("invalid snapshot")
		return
	}
	body, err := json.Marshal(s)
	if err != nil {
		m.rejectOutcomes("encoding failed")
		return
	}
	if len(body) > sourceoutcome.MaxSnapshotBytes {
		m.rejectOutcomes("snapshot exceeds byte limit")
		return
	}
	m.outcomes.Store(&outcomeFrame{
		snapshot: s, json: body, length: strconv.Itoa(len(body)), gauges: aggregateOutcomes(s.Sources),
	})
}

func (m *Metrics) rejectOutcomes(reason string) {
	m.InvalidateOutcomes()
	// Never attach encoder errors or the rejected frame: both can contain secrets.
	log.Logger.Warn().Str("reason", reason).Msg("source outcomes unavailable")
}

func (m *Metrics) InvalidateOutcomes() {
	m.outcomes.Store(nil)
}

func (m *Metrics) OutcomesHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		frame := m.outcomes.Load()
		if frame == nil {
			http.Error(w, "source outcomes unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", frame.length)
		_, _ = w.Write(frame.json)
	})
}

func aggregateOutcomes(rows []sourceoutcome.SourceOutcome) []outcomeGauge {
	gauges := make([]outcomeGauge, 0, len(rows))
	byLabels := make(map[string]int, len(rows))
	for _, row := range rows {
		feed, owner := row.Feed, ownerCurated
		if feed == "" {
			feed = row.Name
		}
		if row.Managed {
			owner = ownerCrawler
		}
		labels := appendLabelEsc(nil, labelFeed, feed)
		labels = append(labels, ',')
		labels = appendLabel(labels, labelOwner, owner)
		labels = append(labels, ',')
		labels = appendLabelEsc(labels, labelSource, row.Name)
		// Key the encoded tuple, including UTF-8 replacement and feed fallback.
		if i, ok := byLabels[string(labels)]; ok {
			g := &gauges[i]
			g.useful += float64(row.UsefulNodes)
			g.complete = g.complete && row.Complete
			if row.State == sourceoutcome.Useful || g.state == sourceoutcome.Useful {
				g.state = sourceoutcome.Useful
			} else if row.State != sourceoutcome.Zero || g.state != sourceoutcome.Zero {
				g.state = sourceoutcome.Unknown
			}
			continue
		}
		byLabels[string(labels)] = len(gauges)
		gauges = append(gauges, outcomeGauge{labels: labels, useful: float64(row.UsefulNodes), complete: row.Complete, state: row.State})
	}
	return gauges
}

func writeOutcomes(w *exposition, frame *outcomeFrame) {
	if frame == nil {
		return
	}
	help(w, "stable_source_shared_useful_nodes", "gauge", "Useful connections attributed to each source, including shared connections, in the latest completed evaluation.")
	for _, g := range frame.gauges {
		sample(w, "stable_source_shared_useful_nodes", g.labels, g.useful)
	}
	help(w, "stable_source_evidence_complete", "gauge", "1 when every descriptor in this source label tuple has complete evidence.")
	for _, g := range frame.gauges {
		var complete float64
		if g.complete {
			complete = 1
		}
		sample(w, "stable_source_evidence_complete", g.labels, complete)
	}
	help(w, "stable_source_outcome_state", "gauge", "One-hot source outcome state in the latest completed evaluation.")
	var labels []byte
	for _, g := range frame.gauges {
		for _, state := range [...]sourceoutcome.State{sourceoutcome.Unknown, sourceoutcome.Useful, sourceoutcome.Zero} {
			labels = append(labels[:0], g.labels...)
			labels = append(labels, ',')
			labels = appendLabel(labels, "state", string(state))
			var active float64
			if g.state == state {
				active = 1
			}
			sample(w, "stable_source_outcome_state", labels, active)
		}
	}
	gauge(w, "stable_source_outcome_completed_timestamp_seconds", "Unix time of the latest completed source evaluation.", float64(frame.snapshot.CompletedAt.Unix()))
}
