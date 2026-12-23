package crawl

import (
	"errors"
	"fmt"
	"sort"
	"time"

	"domains.lst/sub-preprocessor/internal/config"
	"domains.lst/sub-preprocessor/internal/metrics"
	"domains.lst/sub-preprocessor/internal/sourceoutcome"
)

func sourceIdentity(src source) string {
	return sourceoutcome.SourceID(config.SubscriptionSource{
		Name: src.Name, URL: src.URL, Body: src.Body, Feed: src.Feed,
		Managed: src.Managed, HWID: src.HWID,
	})
}

func reserveEligible(src source) bool {
	return src.Managed && src.URL != "" && src.Body == ""
}

// Uncommitted proposals must not look like durable state on a scrape.
func (s *state) observeReserve(now time.Time) {
	if s.loadFailed || s.dirty || s.SchemaVersion != lifecycleSchemaVersion {
		return
	}
	stats := metrics.ReserveStats{ObservedAt: now}
	for _, record := range s.Sources {
		switch record.Lifecycle {
		case sourceActive:
			stats.Active++
		case sourceReserved:
			stats.Reserved++
		case sourceTrial:
			stats.Trial++
		}
		if record.Pending != nil {
			stats.Pending++
		}
	}
	metrics.ObserveReserve(stats)
}

func (s *state) foldSourceOutcomes(snapshot *sourceoutcome.Snapshot, current []source, now time.Time) error {
	if s.loadFailed || s.SchemaVersion != lifecycleSchemaVersion {
		return errors.New("source outcomes require readable lifecycle state")
	}
	if err := sourceoutcome.Validate(snapshot); err != nil {
		return fmt.Errorf("validate source outcomes: %w", err)
	}
	if snapshot.CompletedAt.After(now) || snapshot.StartedAt.After(now) || now.Sub(snapshot.CompletedAt) > outcomesMaxAge {
		return errors.New("source outcomes outside freshness window")
	}
	rows := make(map[string]*sourceoutcome.SourceOutcome, len(snapshot.Sources))
	for i := range snapshot.Sources {
		row := &snapshot.Sources[i]
		rows[row.SourceID] = row
	}
	for _, src := range current {
		if !reserveEligible(src) {
			continue
		}
		id := sourceIdentity(src)
		row := rows[id]
		if !outcomeMatchesSource(row, src) {
			continue
		}
		r, exists := s.Sources[id]
		if !exists {
			r = reserveRecord{Descriptor: src, SourceID: id, Lifecycle: sourceActive}
		}
		if !recordAcceptsOutcome(r, src, snapshot, now) {
			continue
		}
		if r.ConfigGeneration != snapshot.ConfigGeneration {
			r.ZeroStreak = 0
			r.LastUsefulAt = time.Time{}
		}
		r.ConfigGeneration = snapshot.ConfigGeneration
		r.LastGeneration = snapshot.Generation
		r.LastCompletedAt = snapshot.CompletedAt
		applySourceOutcome(&r, row.State, snapshot.CompletedAt)
		if s.Sources == nil {
			s.Sources = make(map[string]reserveRecord)
		}
		s.Sources[id] = r
		s.dirty = true
	}
	return nil
}

func outcomeMatchesSource(row *sourceoutcome.SourceOutcome, src source) bool {
	return row != nil && row.Name == src.Name && row.Feed == src.Feed && row.Managed == src.Managed
}

func recordAcceptsOutcome(r reserveRecord, src source, snapshot *sourceoutcome.Snapshot, now time.Time) bool {
	if r.Descriptor != src || r.Pending != nil || r.Lifecycle == sourceReserved || r.LastGeneration == snapshot.Generation || !snapshot.CompletedAt.After(r.LastCompletedAt) {
		return false
	}
	return r.Lifecycle != sourceTrial || (!r.AdmittedAt.IsZero() && !snapshot.StartedAt.Before(r.AdmittedAt) && !snapshot.CompletedAt.After(r.LeaseDeadline) && now.Before(r.LeaseDeadline))
}

func applySourceOutcome(r *reserveRecord, outcome sourceoutcome.State, completedAt time.Time) {
	switch outcome {
	case sourceoutcome.Useful:
		r.ZeroStreak = 0
		r.LastUsefulAt = completedAt
	case sourceoutcome.Zero:
		if r.ZeroStreak < int(^uint(0)>>1) {
			r.ZeroStreak++
		}
	case sourceoutcome.Unknown:
	}
}

func selectEligibleTrials(records map[string]reserveRecord, dead map[string]time.Time, now time.Time, perCycle, concurrent int) []string {
	if perCycle <= 0 || concurrent <= 0 {
		return nil
	}
	occupied := 0
	for _, r := range records {
		if r.Lifecycle == sourceTrial || (r.Pending != nil && r.Pending.To == sourceTrial) {
			occupied++
		}
	}
	limit := min(perCycle, concurrent-occupied, len(records))
	if limit <= 0 {
		return nil
	}
	// Keep only the bounded admission prefix, rather than sorting the backlog.
	ids := make([]string, 0, limit)
	for id, r := range records {
		if r.Lifecycle != sourceReserved || r.Pending != nil || !reserveEligible(r.Descriptor) || r.NextTrialAt.After(now) || dead[r.Descriptor.URL].After(now) {
			continue
		}
		pos := sort.Search(len(ids), func(i int) bool {
			other := records[ids[i]]
			return other.NextTrialAt.After(r.NextTrialAt) || (other.NextTrialAt.Equal(r.NextTrialAt) && ids[i] > id)
		})
		if pos == limit {
			continue
		}
		if len(ids) < limit {
			ids = append(ids, "")
		}
		copy(ids[pos+1:], ids[pos:len(ids)-1])
		ids[pos] = id
	}
	return ids
}

func (s *state) reservedURLs() map[string]struct{} {
	urls := make(map[string]struct{})
	for _, r := range s.Sources {
		if r.Descriptor.URL != "" && (r.Lifecycle == sourceReserved || (r.Pending != nil && !r.Pending.WantPresent)) {
			urls[r.Descriptor.URL] = struct{}{}
		}
	}
	return urls
}

func (c *Crawler) planSourceTransitions(st *state, pf privateFile, stale map[string]bool, now time.Time, replayedRemovals int) error {
	if st.loadFailed || st.SchemaVersion != lifecycleSchemaVersion || c.opts.StatePath == "" {
		return errors.New("source transitions require durable lifecycle state")
	}
	if c.opts.ReserveInterval <= 0 || c.opts.TrialLease <= 0 || c.opts.TrialBudget < 0 || c.opts.TrialMaxConcurrent < 0 || (c.opts.TrialBudget > 0 && c.opts.TrialMaxConcurrent == 0) {
		return errors.New("invalid source reserve scheduling options")
	}
	current, eligible := st.trackCurrentSources(pf)
	room := withdrawRoom(eligible+replayedRemovals) - replayedRemovals
	ids, pendingRemovals := sourceTransitionOrder(st.Sources)
	room -= pendingRemovals
	for _, id := range ids {
		r := st.Sources[id]
		if r.Pending != nil || !reserveEligible(r.Descriptor) {
			continue
		}
		to, reason := c.sourceTransition(r, current[id], stale, now, room)
		if reason == "" {
			continue
		}
		if err := st.queueSourceTransition(id, to, reason, now, r.LeaseDeadline); err != nil {
			return err
		}
		if r.Lifecycle == sourceActive {
			room--
		}
	}
	for _, id := range selectEligibleTrials(st.Sources, st.Dead, now, c.opts.TrialBudget, c.opts.TrialMaxConcurrent) {
		if err := st.queueSourceTransition(id, sourceTrial, "trial-due", now, now.Add(c.opts.TrialLease)); err != nil {
			return err
		}
	}
	return nil
}

func sourceTransitionOrder(records map[string]reserveRecord) ([]string, int) {
	ids := make([]string, 0, len(records))
	pendingRemovals := 0
	for id, r := range records {
		ids = append(ids, id)
		if r.Pending != nil && r.Pending.From == sourceActive && !r.Pending.WantPresent {
			pendingRemovals++
		}
	}
	sort.Strings(ids)
	return ids, pendingRemovals
}

func (s *state) trackCurrentSources(pf privateFile) (map[string]source, int) {
	current := make(map[string]source)
	eligible := 0
	for _, src := range pf.Subscriptions.Sources {
		if !reserveEligible(src) {
			continue
		}
		id := sourceIdentity(src)
		if _, duplicate := current[id]; duplicate {
			continue
		}
		current[id] = src
		r, exists := s.Sources[id]
		if !exists {
			r = reserveRecord{Descriptor: src, SourceID: id, Lifecycle: sourceActive}
			if s.Sources == nil {
				s.Sources = make(map[string]reserveRecord)
			}
			storeSourceRecord(s, id, r)
		}
		if r.Lifecycle == sourceActive {
			eligible++
		}
	}
	return current, eligible
}

func (c *Crawler) sourceTransition(r reserveRecord, current source, stale map[string]bool, now time.Time, room int) (sourceLifecycle, string) {
	switch r.Lifecycle {
	case sourceTrial:
		return trialTransition(r, current, now)
	case sourceActive:
		if room <= 0 || current != r.Descriptor {
			return sourceReserved, ""
		}
		if stale[r.Descriptor.URL] {
			return sourceReserved, "stale-liveness"
		}
		if c.opts.Probation > 0 && r.ZeroStreak >= c.opts.Probation {
			return sourceReserved, "zero-useful"
		}
	case sourceReserved:
	}
	return sourceReserved, ""
}

func trialTransition(r reserveRecord, current source, now time.Time) (sourceLifecycle, string) {
	if !now.Before(r.LeaseDeadline) {
		return sourceReserved, reasonLeaseExpired
	}
	if current != r.Descriptor || r.AdmittedAt.IsZero() || r.LastCompletedAt.Before(r.AdmittedAt) || r.LastCompletedAt.After(r.LeaseDeadline) || r.LastGeneration == "" {
		return sourceReserved, ""
	}
	if !r.LastUsefulAt.IsZero() && !r.LastUsefulAt.Before(r.AdmittedAt) {
		return sourceActive, "trial-useful"
	}
	if r.ZeroStreak > 0 {
		return sourceReserved, "trial-zero"
	}
	return sourceReserved, ""
}

func (s *state) queueSourceTransition(id string, to sourceLifecycle, reason string, now, deadline time.Time) error {
	if s.NextTransition == ^uint64(0) {
		return errors.New("source transition sequence exhausted")
	}
	r := s.Sources[id]
	s.NextTransition++
	r.Pending = &transitionIntent{
		ID: s.NextTransition, Expected: r.Descriptor, Desired: r.Descriptor,
		From: r.Lifecycle, To: to, WantPresent: to != sourceReserved,
		Reason: reason, RecordedAt: now, LeaseDeadline: deadline,
	}
	s.Sources[id] = r
	s.dirty = true
	return nil
}
