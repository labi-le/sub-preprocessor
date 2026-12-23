package crawl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	reasonHistoricalProbation = "confirmed-historical-probation"
	reasonLeaseExpired        = "lease-expired"
)

func (c *Crawler) lifecycleBoundary(point string) error {
	if c.lifecycleFault != nil {
		return c.lifecycleFault(point)
	}
	return nil
}

// A failed save invalidates this cycle, including generations folded only in memory.
func (c *Crawler) failLifecycle(st *state, err error) error {
	if c.opts.StatePath != "" {
		*st = loadState(c.opts.StatePath, c.logger)
	}
	st.loadFailed = true
	return err
}

// The caller holds the source writer lock across intent, application and finalization.
func (c *Crawler) persistLifecycle(st *state) error {
	if c.opts.StatePath == "" || st.loadFailed || st.SchemaVersion != lifecycleSchemaVersion {
		return errors.New("durable lifecycle state unavailable")
	}
	if !st.dirty {
		return nil
	}
	if err := c.lifecycleBoundary("state-save"); err != nil {
		return c.failLifecycle(st, err)
	}
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return c.failLifecycle(st, err)
	}
	if err = writeFileAtomicWithFault(c.opts.StatePath, b, stateFileMode, func(point string) error {
		return c.lifecycleBoundary("state-" + point)
	}); err != nil {
		return c.failLifecycle(st, err)
	}
	st.dirty = false
	st.observeReserve(time.Now())
	return nil
}

func (c *Crawler) reconcileSources(ctx context.Context, st *state, now time.Time) error {
	return withSourceWriteLock(ctx, c.opts.StatePath, func() error { return c.reconcileSourcesLocked(ctx, st, now) })
}

func (c *Crawler) reconcileSourcesLocked(ctx context.Context, st *state, now time.Time) error {
	return c.reconcileSourcesBatchLocked(ctx, st, now, nil, nil)
}

func pendingSourceIDs(st *state) ([]string, bool) {
	ids := make([]string, 0)
	occupied := false
	for id, r := range st.Sources {
		occupied = occupied || r.Lifecycle == sourceActive || r.Lifecycle == sourceTrial
		if r.Pending != nil {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids, occupied
}

func (c *Crawler) shelveSourceTakeovers(st *state, own ownershipSnapshot, now time.Time) {
	byName := make(map[string]source, len(own.Private.Subscriptions.Sources))
	byURL := make(map[string][]source, len(own.Private.Subscriptions.Sources))
	for _, src := range own.Private.Subscriptions.Sources {
		byName[src.Name] = src
		byURL[src.URL] = append(byURL[src.URL], src)
	}
	for id, r := range st.Sources {
		if r.Lifecycle != sourceActive && r.Lifecycle != sourceTrial {
			continue
		}
		if indexedSourceSuperseded(own, r.Descriptor, byName, byURL) {
			st.Sources[id] = shelveSuperseded(r, now, c.opts.ReserveInterval)
			st.dirty = true
		}
	}
}

func indexedSourceSuperseded(own ownershipSnapshot, descriptor source, byName map[string]source, byURL map[string][]source) bool {
	if own.CuratedNames[descriptor.Name] {
		return true
	}
	if _, ok := own.CuratedURLs[descriptor.URL]; ok {
		return true
	}
	if src, ok := byName[descriptor.Name]; ok && src != descriptor {
		return true
	}
	for _, src := range byURL[descriptor.URL] {
		if src != descriptor {
			return true
		}
	}
	return false
}

func (c *Crawler) reconcileSourcesBatchLocked(ctx context.Context, st *state, now time.Time, proposed *privateFile, expected *ownershipSnapshot) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("reconcile source context: %w", err)
	}
	if c.opts.StatePath == "" || st.loadFailed || st.SchemaVersion != lifecycleSchemaVersion {
		return errors.New("durable lifecycle state unavailable")
	}
	ids, occupied := pendingSourceIDs(st)
	if len(ids) == 0 && proposed == nil && !occupied {
		return c.persistLifecycle(st)
	}
	own, err := readOwnership(c.opts.PrivatePath, c.opts.CuratedPaths)
	if err != nil {
		return err
	}
	c.shelveSourceTakeovers(st, own, now)
	if len(ids) == 0 && proposed == nil {
		return c.persistLifecycle(st)
	}
	if expected != nil {
		if err = expected.unchanged(); err != nil {
			return err
		}
	}
	batch := sourceReconciliation{own: own, next: own.Private, now: now}
	if proposed != nil {
		batch.next = *proposed
	}
	if err = batch.plan(c, st, ids); err != nil {
		return err
	}
	if err = c.confirmLifecycleShrink(st, &batch, proposed == nil); err != nil {
		return err
	}
	if err = c.applySourceIntents(ctx, st, &batch); err != nil {
		return err
	}
	if len(batch.applied) == 0 {
		if err = ctx.Err(); err != nil {
			return fmt.Errorf("reconcile source context: %w", err)
		}
		return nil
	}
	return c.finalizeSourceIntents(ctx, st, &batch)
}

type sourceReconciliation struct {
	own     ownershipSnapshot
	next    privateFile
	now     time.Time
	durable *state
	used    map[string]bool
	applied []string
	deleted []string
}

func (b *sourceReconciliation) plan(c *Crawler, st *state, ids []string) error {
	if len(ids) != 0 {
		b.next.Subscriptions.Sources = append([]source(nil), b.next.Subscriptions.Sources...)
		b.used = maps.Clone(b.own.CuratedNames)
		for _, src := range b.next.Subscriptions.Sources {
			b.used[src.Name] = true
		}
	}
	b.applied = make([]string, 0, len(ids))
	for _, id := range ids {
		if st.Sources[id].Pending == nil {
			continue
		}
		if err := b.planIntent(c, st, id); err != nil {
			return err
		}
	}
	if err := validatePrivate(b.next); err != nil {
		return errors.New("proposed lifecycle YAML is invalid")
	}
	return nil
}

func (b *sourceReconciliation) matchIntent(r reserveRecord, p transitionIntent) (int, bool) {
	exact := -1
	conflict := false
	for i, src := range b.next.Subscriptions.Sources {
		if src == p.Expected || src == p.Desired {
			exact = i
			continue
		}
		if src.URL == p.Expected.URL || (src.Name == p.Expected.Name && (p.From != sourceReserved || p.To != sourceTrial)) {
			conflict = true
		}
	}
	if _, ok := b.own.CuratedURLs[p.Expected.URL]; ok {
		conflict = true
	}
	if b.own.CuratedNames[p.Expected.Name] && p.From != sourceReserved {
		conflict = true
	}
	if r.Descriptor != p.Expected || !reserveEligible(p.Expected) {
		conflict = true
	}
	if p.Reason == reasonHistoricalProbation && (exact >= 0 || b.own.CuratedNames[p.Expected.Name]) {
		conflict = true
	}
	return exact, conflict
}

func storeSourceRecord(st *state, id string, r reserveRecord) {
	st.Sources[id] = r
	st.dirty = true
}

func (b *sourceReconciliation) planIntent(c *Crawler, st *state, id string) error {
	r := st.Sources[id]
	p := *r.Pending
	exact, conflict := b.matchIntent(r, p)
	if p.Reason == reasonHistoricalProbation && !st.Dead[p.Expected.URL].Equal(p.ExpectedDeadExpiry) {
		r.Pending = nil
		storeSourceRecord(st, id, r)
		return nil
	}
	if conflict {
		storeSourceRecord(st, id, shelveSuperseded(r, b.now, c.opts.ReserveInterval))
		return nil
	}
	var apply bool
	switch {
	case p.To == sourceTrial && p.From == sourceReserved:
		id, apply = b.planAdmission(c, st, id, &r, &p, exact)
	case !p.WantPresent:
		var err error
		apply, err = b.planRemoval(c, st, id, &r, p, exact)
		if err != nil {
			return err
		}
	default:
		apply = exact >= 0
		if !apply {
			// An operator removal is never undone by promotion.
			r.Pending = nil
			r.ZeroStreak = 0
		}
	}
	if apply {
		r.Pending = &p
		b.applied = append(b.applied, id)
	}
	storeSourceRecord(st, id, r)
	return nil
}

func (b *sourceReconciliation) planAdmission(c *Crawler, st *state, id string, r *reserveRecord, p *transitionIntent, exact int) (string, bool) {
	if st.Dead[p.Desired.URL].After(b.now) {
		r.Pending = nil
		return id, false
	}
	if exact < 0 && !p.LeaseDeadline.After(b.now) {
		r.Pending = nil
		r.NextTrialAt = p.LeaseDeadline.Add(c.opts.ReserveInterval)
		return id, false
	}
	if exact >= 0 {
		return id, true
	}
	if b.used[p.Desired.Name] {
		p.Desired.Name = uniqueName(p.Desired.Name, b.used)
		// A reminted descriptor cannot inherit evidence for the previous identity.
		delete(st.Sources, id)
		id = sourceIdentity(p.Desired)
		r.Descriptor = p.Desired
		r.SourceID = id
		r.LastGeneration = ""
		r.LastCompletedAt = time.Time{}
		r.ConfigGeneration = ""
		r.ZeroStreak = 0
		p.Expected = p.Desired
	}
	b.used[p.Desired.Name] = true
	b.next.Subscriptions.Sources = append(b.next.Subscriptions.Sources, p.Desired)
	return id, true
}

func (b *sourceReconciliation) planRemoval(c *Crawler, st *state, id string, r *reserveRecord, p transitionIntent, exact int) (bool, error) {
	if exact >= 0 {
		b.next.Subscriptions.Sources = append(b.next.Subscriptions.Sources[:exact], b.next.Subscriptions.Sources[exact+1:]...)
		if p.From == sourceActive {
			b.deleted = append(b.deleted, p.Expected.URL)
		}
		return true, nil
	}
	if b.durable == nil {
		loaded := loadState(c.opts.StatePath, c.logger)
		if loaded.loadFailed {
			return false, c.failLifecycle(st, errors.New("cannot read durable journal"))
		}
		b.durable = &loaded
	}
	persisted := b.durable.Sources[id]
	old := persisted.Pending
	expiredTrial := p.From == sourceTrial && p.To == sourceReserved && p.Reason == reasonLeaseExpired && persisted.Lifecycle == sourceTrial && persisted.Descriptor == p.Expected && !persisted.LeaseDeadline.IsZero() && p.LeaseDeadline.Equal(persisted.LeaseDeadline) && !b.now.Before(persisted.LeaseDeadline)
	if (old == nil || old.ID != p.ID) && !expiredTrial {
		r.Pending = nil
		r.ZeroStreak = 0
		return false, nil
	}
	return true, nil
}

func (c *Crawler) confirmLifecycleShrink(st *state, b *sourceReconciliation, standalone bool) error {
	if !standalone || len(b.deleted) <= bulkPruneMinDrop || len(b.deleted)*percentScale <= managedCount(b.own.Private)*bulkPrunePercent {
		return nil
	}
	sort.Strings(b.deleted)
	allowed, _ := st.confirmBulkPrune(b.now, b.deleted)
	if allowed {
		return nil
	}
	if err := c.persistLifecycle(st); err != nil {
		return err
	}
	return errors.New("lifecycle bulk prune awaits confirmation")
}

func (c *Crawler) applySourceIntents(ctx context.Context, st *state, b *sourceReconciliation) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("apply source context: %w", err)
	}
	if err := c.lifecycleBoundary("before-intent"); err != nil {
		return c.failLifecycle(st, err)
	}
	if err := c.persistLifecycle(st); err != nil {
		return err
	}
	if err := c.lifecycleBoundary("after-intent"); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("apply source context: %w", err)
	}
	if err := b.own.unchanged(); err != nil {
		return err
	}
	if sameSources(b.own.Private.Subscriptions.Sources, b.next.Subscriptions.Sources) {
		return nil
	}
	encoded, err := yaml.Marshal(b.next)
	if err != nil {
		return fmt.Errorf("marshal lifecycle sources: %w", err)
	}
	return writeFileAtomicWithFault(c.opts.PrivatePath, encoded, privateFileMode, c.lifecycleBoundary)
}

func (c *Crawler) finalizeSourceIntents(ctx context.Context, st *state, b *sourceReconciliation) error {
	if err := c.lifecycleBoundary("yaml-directory-sync"); err != nil {
		return err
	}
	if err := syncSourceDirectory(c.opts.PrivatePath); err != nil {
		return err
	}
	appliedAt := time.Now()
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("finalize source context: %w", err)
	}
	if err := c.lifecycleBoundary("before-finalize"); err != nil {
		return err
	}
	final := *st
	final.Sources = maps.Clone(st.Sources)
	final.Managed = maps.Clone(st.Managed)
	final.Dead = maps.Clone(st.Dead)
	for _, id := range b.applied {
		final.finalizeSourceIntent(id, b.now, appliedAt, c.opts.ReserveInterval)
	}
	final.dirty = true
	if err := c.lifecycleBoundary("final-state-save"); err != nil {
		return c.failLifecycle(st, err)
	}
	if err := c.persistLifecycle(&final); err != nil {
		// Rename may have succeeded before directory sync failed; retain the journal for replay.
		if restoreErr := saveState(c.opts.StatePath, *st); restoreErr != nil {
			st.loadFailed = true
			return errors.Join(err, restoreErr)
		}
		st.loadFailed = true
		return err
	}
	*st = final
	return nil
}

func (s *state) finalizeSourceIntent(id string, now, appliedAt time.Time, interval time.Duration) {
	r := s.Sources[id]
	p := r.Pending
	r.Lifecycle = p.To
	r.Descriptor = p.Desired
	r.SourceID = sourceIdentity(p.Desired)
	r.Pending = nil
	r.ZeroStreak = 0
	switch p.To {
	case sourceTrial:
		r.LastUsefulAt = time.Time{}
		r.LastGeneration = ""
		r.LastCompletedAt = time.Time{}
		r.ConfigGeneration = ""
		r.AdmittedAt = appliedAt
		r.LeaseDeadline = p.LeaseDeadline
		delete(s.Managed, p.Desired.URL)
	case sourceReserved:
		delete(s.Managed, p.Desired.URL)
		finished := now
		if p.Reason == reasonLeaseExpired {
			finished = p.LeaseDeadline
		}
		if p.Reason != reasonHistoricalProbation {
			r.NextTrialAt = finished.Add(interval)
		}
		r.AdmittedAt = time.Time{}
		r.LeaseDeadline = time.Time{}
	case sourceActive:
		r.AdmittedAt = time.Time{}
		r.LeaseDeadline = time.Time{}
	}
	if p.Reason == reasonHistoricalProbation && s.Dead[p.Expected.URL].Equal(p.ExpectedDeadExpiry) {
		delete(s.Dead, p.Expected.URL)
	}
	s.Sources[id] = r
}

func shelveSuperseded(r reserveRecord, now time.Time, interval time.Duration) reserveRecord {
	r.Lifecycle = sourceReserved
	r.Pending = nil
	r.AdmittedAt = time.Time{}
	r.LeaseDeadline = time.Time{}
	r.ZeroStreak = 0
	r.LastGeneration = ""
	r.LastCompletedAt = time.Time{}
	r.LastUsefulAt = time.Time{}
	r.ConfigGeneration = ""
	r.NextTrialAt = now.Add(interval)
	return r
}

func syncSourceDirectory(path string) error {
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return fmt.Errorf("open source directory: %w", err)
	}
	defer dir.Close()
	if err = dir.Sync(); err != nil {
		return fmt.Errorf("sync parent directory: %w", err)
	}
	return nil
}

func writeFileAtomicWithFault(path string, b []byte, perm os.FileMode, fault func(string) error) error {
	boundary := func(point string) error {
		if fault != nil {
			return fault(point)
		}
		return nil
	}
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*")
	if err != nil {
		return fmt.Errorf("create temporary file: %w", err)
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if err = f.Chmod(perm); err != nil {
		return fmt.Errorf("chmod temporary file: %w", err)
	}
	if err = boundary("temp-write"); err != nil {
		return err
	}
	if _, err = f.Write(b); err != nil {
		return fmt.Errorf("write temporary file: %w", err)
	}
	if err = boundary("file-sync"); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return fmt.Errorf("sync temporary file: %w", err)
	}
	if err = f.Close(); err != nil {
		return fmt.Errorf("close temporary file: %w", err)
	}
	if err = boundary("rename"); err != nil {
		return err
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return fmt.Errorf("rename temporary file: %w", err)
	}
	if err = boundary("directory-sync"); err != nil {
		return err
	}
	return syncSourceDirectory(path)
}
