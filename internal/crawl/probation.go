package crawl

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"
)

func unexplainedEmptyCorpus(pf privateFile, st *state) bool {
	return unexplainedEmptyOwnedCorpus(ownershipSnapshot{Private: pf}, st)
}

func unexplainedEmptyOwnedCorpus(own ownershipSnapshot, st *state) bool {
	pf := own.Private
	if managedCount(pf) != 0 {
		return false
	}
	if st.SchemaVersion == lifecycleSchemaVersion {
		for _, r := range st.Sources {
			if sourceOwnershipSuperseded(own, r.Descriptor) {
				continue
			}
			if r.Lifecycle == sourceActive || r.Lifecycle == sourceTrial {
				if r.Pending == nil || r.Pending.WantPresent {
					return true
				}
			}
		}
		return false
	}
	return len(st.Managed) > 0
}

func sourceOwnershipSuperseded(own ownershipSnapshot, descriptor source) bool {
	if own.CuratedNames[descriptor.Name] {
		return true
	}
	if _, claimed := own.CuratedURLs[descriptor.URL]; claimed {
		return true
	}
	for _, current := range own.Private.Subscriptions.Sources {
		if current != descriptor && (current.Name == descriptor.Name || current.URL == descriptor.URL) {
			return true
		}
	}
	return false
}

func (c *Crawler) expireAndReconcile(ctx context.Context, st *state, now time.Time) error {
	if err := c.reconcileSourcesLocked(ctx, st, now); err != nil {
		return err
	}
	for id, r := range st.Sources {
		if r.Lifecycle == sourceTrial && r.Pending == nil && !now.Before(r.LeaseDeadline) {
			if err := st.queueSourceTransition(id, sourceReserved, reasonLeaseExpired, now, r.LeaseDeadline); err != nil {
				return err
			}
		}
	}
	return c.reconcileSourcesLocked(ctx, st, now)
}

func (c *Crawler) finishSourceCycle(ctx context.Context, st *state, pf privateFile, next []source, rr recheckResult, prune bool, replayedRemovals int) error {
	own, err := readOwnership(c.opts.PrivatePath, c.opts.CuratedPaths)
	if err != nil {
		return err
	}
	if !sameSources(own.Private.Subscriptions.Sources, pf.Subscriptions.Sources) && !pf.adopted {
		return errors.New("source ownership changed; replan required")
	}
	now := time.Now()
	restoreTrialDescriptors(st, pf, next)
	if c.opts.OutcomesURL != "" {
		snapshot, fetchErr := fetchOutcomes(ctx, c.httpClient, c.opts.OutcomesURL)
		if fetchErr == nil {
			fetchErr = st.foldSourceOutcomes(snapshot, pf.Subscriptions.Sources, time.Now())
		}
		if fetchErr != nil {
			c.logger.Warn().Msg("source outcomes unavailable or incompatible")
		}
	}
	if err = ctx.Err(); err != nil {
		return fmt.Errorf("finish source cycle context: %w", err)
	}
	// Refuse the complete shrink proposal before the reserve cap selects a subset.
	proposed := proposedSourceRemovals(pf, next, rr, prune)
	if st.loadFailed {
		return errors.New("crawler state persistence failed")
	}
	if !c.allowShrink(st, managedCount(pf), proposed, len(next)) {
		return c.persistLifecycle(st)
	}
	if prune {
		next, err = queueDefinitiveRemovals(st, pf, next, rr, now)
		if err != nil {
			return err
		}
	}
	stale := rr.stale
	if !prune {
		stale = nil
	}
	now = time.Now()
	if err = c.planSourceTransitions(st, pf, stale, now, replayedRemovals); err != nil {
		return err
	}
	pf.Subscriptions.Sources = next
	return c.reconcileSourcesBatchLocked(ctx, st, now, &pf, &own)
}

func restoreTrialDescriptors(st *state, pf privateFile, next []source) {
	var trials map[string]source
	for _, src := range pf.Subscriptions.Sources {
		if r, ok := st.Sources[sourceIdentity(src)]; ok && r.Lifecycle == sourceTrial && r.Descriptor == src {
			if trials == nil {
				trials = make(map[string]source)
			}
			trials[src.URL] = src
		}
	}
	for i, src := range next {
		if original, ok := trials[src.URL]; ok && src.Managed && src.Body == "" && src.HWID == original.HWID {
			next[i] = original
		}
	}
}

func proposedSourceRemovals(pf privateFile, next []source, rr recheckResult, prune bool) []string {
	var proposed []string
	if !prune {
		return proposed
	}
	for _, src := range pf.Subscriptions.Sources {
		if reserveEligible(src) && (rr.stale[src.URL] || containsURL(rr.dead, src.URL) && !containsSourceURL(next, src.URL)) {
			proposed = append(proposed, src.URL)
		}
	}
	sort.Strings(proposed)
	return proposed
}

func queueDefinitiveRemovals(st *state, pf privateFile, next []source, rr recheckResult, now time.Time) ([]source, error) {
	for _, src := range pf.Subscriptions.Sources {
		if !reserveEligible(src) || containsSourceURL(next, src.URL) || !containsURL(rr.dead, src.URL) {
			continue
		}
		id := sourceIdentity(src)
		if _, exists := st.Sources[id]; !exists {
			st.Sources[id] = reserveRecord{Descriptor: src, SourceID: id, Lifecycle: sourceActive}
		}
		if err := st.queueSourceTransition(id, sourceReserved, "definitive-death", now, st.Sources[id].LeaseDeadline); err != nil {
			return nil, err
		}
		// The journal, not the discovery merge, owns removal and slot release.
		next = append(next, src)
	}
	return next, nil
}

func containsSourceURL(sources []source, url string) bool {
	for _, src := range sources {
		if src.URL == url {
			return true
		}
	}
	return false
}

func containsURL(urls []string, url string) bool {
	return slices.Contains(urls, url)
}

func withdrawRoom(population int) int {
	return max(minWithdrawFloor, population*withdrawPercent/percentScale)
}

const (
	withdrawPercent  = 25
	minWithdrawFloor = 2
)
