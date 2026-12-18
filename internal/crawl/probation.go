package crawl

import (
	"context"
	"time"

	"domains.lst/sub-preprocessor/internal/metrics"
)

// withholdCondemned folds the service's published outcomes and feeds every
// withdrawn source through the same deny path as curated URLs, so the merge
// drops it and the dead stamp stops the next rediscovery from re-minting it.
func (c *Crawler) withholdCondemned(ctx context.Context, st *state, pf privateFile, denied map[string]struct{}) {
	if c.opts.Probation <= 0 || c.opts.OutcomesURL == "" {
		return
	}
	if withdrawn := c.sourceWithdrawals(ctx, st, pf); len(withdrawn) > 0 {
		urls := make([]string, 0, len(withdrawn))
		for u := range withdrawn {
			denied[u] = struct{}{}
			urls = append(urls, u)
		}
		st.recordDead(urls, c.opts.DeadTTL, time.Now())
	}
	c.persistState(st)
}

// sourceWithdrawals reads the service's published outcome snapshot and returns
// managed source URLs whose published-node count stayed zero for Probation
// consecutive published cycles. Missing rows, missing published values and a
// publish clock that did not advance are missing evidence and withdraw nothing.
func (c *Crawler) sourceWithdrawals(ctx context.Context, st *state, pf privateFile) map[string]struct{} {
	opts := c.opts
	if opts.Probation <= 0 || opts.OutcomesURL == "" {
		return nil
	}
	byName := make(map[string]string, len(pf.Subscriptions.Sources))
	for _, s := range pf.Subscriptions.Sources {
		if s.Managed && s.URL != "" && s.Body == "" {
			byName[s.Name] = s.URL
		}
	}
	if len(byName) == 0 {
		return nil
	}
	reading, err := fetchOutcomes(ctx, c.httpClient, opts.OutcomesURL)
	if err != nil {
		c.logger.Warn().Err(err).Str("url", opts.OutcomesURL).
			Msg("source probation: outcomes unreadable; withdrawing nothing")
		return nil
	}
	if len(reading.Sources) == 0 {
		c.logger.Warn().Str("url", opts.OutcomesURL).
			Msg("source probation: outcomes carry no sources; withdrawing nothing")
		return nil
	}
	now := time.Now()
	due := st.foldReading(byName, reading, opts.Probation, now)
	if room := withdrawRoom(len(byName)); len(due) > room {
		c.logger.Warn().Int("due", len(due)).Int("withdrawing", room).Int("population", len(byName)).
			Msg("source probation: more sources came due than one cycle may withdraw; the rest wait for the next reading")
		due = due[:room]
	}
	withdrawn := make(map[string]struct{}, len(due))
	condemned := make([]string, 0, len(due))
	for _, v := range due {
		u := byName[v.name]
		withdrawn[u] = struct{}{}
		condemned = append(condemned, v.name)
		c.logger.Info().Str("source", v.name).Str("url", u).
			Int("valid_nodes", v.valid).Int("barren_cycles", v.barren).
			Msg("source withdrawn: zero published nodes across the probation window")
	}
	st.pruneProbation(byName)
	if len(condemned) > 0 {
		st.forgetProbation(condemned...)
		metrics.Crawl.SourcesWithdrawn.Add(int64(len(condemned)))
	}
	return withdrawn
}

// withdrawRoom bounds one cycle's withdrawal to a quarter of the managed URL
// population, never fewer than two, so one bad service reading cannot wipe the
// corpus and an operator sees the attrition in the metric.
func withdrawRoom(population int) int {
	return max(minWithdrawFloor, population*withdrawPercent/percentScale)
}

const (
	withdrawPercent  = 25
	minWithdrawFloor = 2
)
