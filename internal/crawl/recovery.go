package crawl

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog"
)

const (
	recoveryManifestLimit  = 16 << 20
	recoveryReferenceLimit = 1024
)

// RecoveryCandidate evidence references attest reviewed full-URL events and complete descriptors;
// neither source names nor matching expiry timestamps substitute for that review.
type RecoveryCandidate struct {
	Descriptor            source    `json:"descriptor"`
	WithdrawalAt          time.Time `json:"withdrawal_at"`
	ExpectedDeadExpiry    time.Time `json:"expected_dead_expiry"`
	EvidenceRef           string    `json:"evidence_ref"`
	DescriptorEvidenceRef string    `json:"descriptor_evidence_ref"`
	NoLaterDeathVerified  bool      `json:"no_later_death_verified"`
}

type RecoveryReport struct {
	Imported       int
	AlreadyPresent int
	Unresolved     int
	Conflicting    int
}

func (c RecoveryCandidate) MarshalJSON() ([]byte, error) {
	type descriptor struct {
		Name    string `json:"name"`
		URL     string `json:"url"`
		Body    string `json:"body"`
		Feed    string `json:"feed"`
		Managed bool   `json:"managed"`
		HWID    string `json:"hwid"`
	}
	type candidate RecoveryCandidate
	encoded, err := json.Marshal(struct {
		*candidate
		Descriptor descriptor `json:"descriptor"`
	}{(*candidate)(&c), descriptor{c.Descriptor.Name, c.Descriptor.URL, c.Descriptor.Body, c.Descriptor.Feed, c.Descriptor.Managed, c.Descriptor.HWID}})
	if err != nil {
		return nil, fmt.Errorf("marshal recovery candidate: %w", err)
	}
	return encoded, nil
}

func ImportRecovery(ctx context.Context, opts Options, r io.Reader, now time.Time) (RecoveryReport, error) {
	c := &Crawler{opts: opts, logger: zerolog.Nop()}
	return c.importRecovery(ctx, r, now)
}

func (c *Crawler) importRecovery(ctx context.Context, r io.Reader, now time.Time) (RecoveryReport, error) {
	var report RecoveryReport
	if err := ctx.Err(); err != nil {
		return report, fmt.Errorf("recovery context: %w", err)
	}
	candidates, err := decodeRecoveryManifest(r)
	if err != nil {
		return report, err
	}
	err = withSourceWriteLock(ctx, c.opts.StatePath, func() error {
		return c.importRecoveryLocked(ctx, candidates, now, &report)
	})
	if err != nil {
		if ctx.Err() != nil {
			return RecoveryReport{}, fmt.Errorf("recovery context: %w", ctx.Err())
		}
		return RecoveryReport{}, errors.New("recovery import failed")
	}
	return report, nil
}

func (c *Crawler) importRecoveryLocked(ctx context.Context, candidates []RecoveryCandidate, now time.Time, report *RecoveryReport) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("recovery context: %w", err)
	}
	own, err := readOwnership(c.opts.PrivatePath, c.opts.CuratedPaths)
	if err != nil {
		return errors.New("recovery ownership unavailable")
	}
	st := loadState(c.opts.StatePath, c.logger)
	if st.loadFailed || (st.SchemaVersion != 0 && st.SchemaVersion != lifecycleSchemaVersion) || c.opts.StatePath == "" {
		return errors.New("recovery durable state unavailable")
	}
	if now.IsZero() {
		return errors.New("invalid recovery time")
	}
	pending := make(map[string]struct{})
	due := now
	for _, record := range st.Sources {
		if record.NextTrialAt.After(due) {
			due = record.NextTrialAt
		}
	}
	for _, candidate := range candidates {
		if err = ctx.Err(); err != nil {
			return fmt.Errorf("recovery context: %w", err)
		}
		if err = stageRecoveryCandidate(&st, own, candidate, now, due, pending, report); err != nil {
			return err
		}
	}
	if report.Imported == 0 && report.AlreadyPresent == 0 {
		return nil
	}
	return c.commitRecovery(ctx, &st, own, pending)
}

func recoveryOwnershipBlocked(own ownershipSnapshot, src source) bool {
	if own.CuratedNames[src.Name] {
		return true
	}
	if _, ok := own.CuratedURLs[src.URL]; ok {
		return true
	}
	for _, current := range own.Private.Subscriptions.Sources {
		if current.Name == src.Name || current.URL == src.URL {
			return true
		}
	}
	return false
}

func recoveryRecordConflict(record reserveRecord, candidate RecoveryCandidate, dead bool) bool {
	if record.Descriptor != candidate.Descriptor || record.Lifecycle != sourceReserved {
		return true
	}
	if record.Pending != nil {
		return record.Pending.Reason != reasonHistoricalProbation || !record.Pending.ExpectedDeadExpiry.Equal(candidate.ExpectedDeadExpiry)
	}
	return dead
}

func stageRecoveryCandidate(st *state, own ownershipSnapshot, candidate RecoveryCandidate, now, due time.Time, pending map[string]struct{}, report *RecoveryReport) error {
	if !validRecoveryCandidate(candidate, now) {
		report.Unresolved++
		return nil
	}
	src := candidate.Descriptor
	id := sourceIdentity(src)
	expiry, dead := st.Dead[src.URL]
	if recoveryOwnershipBlocked(own, src) || (dead && !expiry.Equal(candidate.ExpectedDeadExpiry)) {
		report.Conflicting++
		return nil
	}
	if record, exists := st.Sources[id]; exists {
		if recoveryRecordConflict(record, candidate, dead) {
			report.Conflicting++
			return nil
		}
		if record.Pending != nil {
			pending[id] = struct{}{}
		}
		report.AlreadyPresent++
		return nil
	}
	if !dead {
		report.Unresolved++
		return nil
	}
	for _, other := range st.Sources {
		if other.Descriptor.URL == src.URL || other.Descriptor.Name == src.Name {
			report.Conflicting++
			return nil
		}
	}
	if err := st.migrateLifecycle(own.Private, now); err != nil {
		return errors.New("recovery state migration failed")
	}
	if st.Sources == nil {
		st.Sources = make(map[string]reserveRecord)
	}
	st.NextTransition++
	st.Sources[id] = reserveRecord{Descriptor: src, SourceID: id, Lifecycle: sourceReserved, NextTrialAt: due, Provenance: candidate.EvidenceRef + "\n" + candidate.DescriptorEvidenceRef, Pending: &transitionIntent{ID: st.NextTransition, Expected: src, Desired: src, From: sourceReserved, To: sourceReserved, Reason: reasonHistoricalProbation, RecordedAt: now, ExpectedDeadExpiry: candidate.ExpectedDeadExpiry}}
	st.dirty = true
	pending[id] = struct{}{}
	report.Imported++
	return nil
}

func (c *Crawler) commitRecovery(ctx context.Context, st *state, own ownershipSnapshot, pending map[string]struct{}) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("recovery context: %w", err)
	}
	if err := own.unchanged(); err != nil {
		return errors.New("recovery ownership changed")
	}
	// Replay requires a durable matching intent before treating absence as applied.
	if err := c.persistLifecycle(st); err != nil {
		return errors.New("recovery persistence failed")
	}
	if len(pending) == 0 {
		return nil
	}
	if err := c.lifecycleBoundary("after-intent"); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("recovery context: %w", err)
	}
	if err := own.unchanged(); err != nil {
		return errors.New("recovery ownership changed")
	}
	final := *st
	final.Sources = maps.Clone(st.Sources)
	final.Dead = maps.Clone(st.Dead)
	for id := range pending {
		record := final.Sources[id]
		intent := record.Pending
		if final.Dead[record.Descriptor.URL].Equal(intent.ExpectedDeadExpiry) {
			delete(final.Dead, record.Descriptor.URL)
		}
		record.Pending = nil
		final.Sources[id] = record
	}
	final.dirty = true
	if err := c.lifecycleBoundary("final-state-save"); err != nil {
		return err
	}
	return c.persistLifecycle(&final)
}

func validRecoveryCandidate(c RecoveryCandidate, now time.Time) bool {
	if c.WithdrawalAt.IsZero() || c.WithdrawalAt.After(now) || !c.ExpectedDeadExpiry.After(c.WithdrawalAt) || !c.NoLaterDeathVerified {
		return false
	}
	if strings.TrimSpace(c.EvidenceRef) == "" || strings.TrimSpace(c.DescriptorEvidenceRef) == "" || len(c.EvidenceRef) > recoveryReferenceLimit || len(c.DescriptorEvidenceRef) > recoveryReferenceLimit {
		return false
	}
	if !c.Descriptor.Managed || c.Descriptor.Body != "" || c.Descriptor.URL == "" {
		return false
	}
	pf := privateFile{}
	pf.Subscriptions.Sources = []source{c.Descriptor}
	return validatePrivate(pf) == nil
}

func decodeRecoveryManifest(r io.Reader) ([]RecoveryCandidate, error) {
	invalid := errors.New("invalid recovery manifest")
	b, err := io.ReadAll(io.LimitReader(r, recoveryManifestLimit+1))
	if err != nil || len(b) > recoveryManifestLimit {
		return nil, invalid
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	token, err := dec.Token()
	if err != nil || token != json.Delim('[') {
		return nil, invalid
	}
	var candidates []RecoveryCandidate
	for dec.More() {
		var raw json.RawMessage
		if err = dec.Decode(&raw); err != nil {
			return nil, invalid
		}
		fields, objectErr := recoveryObject(raw, []string{"descriptor", "withdrawal_at", "expected_dead_expiry", "evidence_ref", "descriptor_evidence_ref", "no_later_death_verified"})
		if objectErr != nil {
			return nil, invalid
		}
		candidate, candidateErr := decodeRecoveryCandidate(fields)
		if candidateErr != nil {
			return nil, invalid
		}
		candidates = append(candidates, candidate)
	}
	if _, err = dec.Token(); err != nil {
		return nil, invalid
	}
	if _, err = dec.Token(); !errors.Is(err, io.EOF) {
		return nil, invalid
	}
	return candidates, nil
}

const recoveryFieldCount = 6

func decodeRecoveryCandidate(fields map[string]json.RawMessage) (RecoveryCandidate, error) {
	candidate := RecoveryCandidate{}
	if v, ok := fields["descriptor"]; ok && !bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
		descriptor, err := recoveryObject(v, []string{"name", "url", "body", "feed", "managed", "hwid"})
		if err != nil {
			return candidate, err
		}
		if recoveryFieldsPresent(descriptor, recoveryFieldCount) {
			if json.Unmarshal(descriptor["name"], &candidate.Descriptor.Name) != nil || json.Unmarshal(descriptor["url"], &candidate.Descriptor.URL) != nil || json.Unmarshal(descriptor["body"], &candidate.Descriptor.Body) != nil || json.Unmarshal(descriptor["feed"], &candidate.Descriptor.Feed) != nil || json.Unmarshal(descriptor["managed"], &candidate.Descriptor.Managed) != nil || json.Unmarshal(descriptor["hwid"], &candidate.Descriptor.HWID) != nil {
				return candidate, errors.New("invalid recovery descriptor")
			}
		}
	}
	if recoveryFieldsPresent(fields, recoveryFieldCount) {
		if json.Unmarshal(fields["withdrawal_at"], &candidate.WithdrawalAt) != nil || json.Unmarshal(fields["expected_dead_expiry"], &candidate.ExpectedDeadExpiry) != nil || json.Unmarshal(fields["evidence_ref"], &candidate.EvidenceRef) != nil || json.Unmarshal(fields["descriptor_evidence_ref"], &candidate.DescriptorEvidenceRef) != nil || json.Unmarshal(fields["no_later_death_verified"], &candidate.NoLaterDeathVerified) != nil {
			return candidate, errors.New("invalid recovery evidence")
		}
	}
	return candidate, nil
}

func recoveryFieldsPresent(fields map[string]json.RawMessage, count int) bool {
	if len(fields) != count {
		return false
	}
	for _, v := range fields {
		if bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
			return false
		}
	}
	return true
}

func recoveryObject(raw []byte, allowed []string) (map[string]json.RawMessage, error) {
	invalid := errors.New("invalid recovery object")
	dec := json.NewDecoder(bytes.NewReader(raw))
	token, err := dec.Token()
	if err != nil || token != json.Delim('{') {
		return nil, invalid
	}
	fields := make(map[string]json.RawMessage, len(allowed))
	for dec.More() {
		token, err = dec.Token()
		if err != nil {
			return nil, invalid
		}
		key, ok := token.(string)
		if !ok {
			return nil, invalid
		}
		known := slices.Contains(allowed, key)
		if _, duplicate := fields[key]; !known || duplicate {
			return nil, invalid
		}
		var value json.RawMessage
		if err = dec.Decode(&value); err != nil {
			return nil, invalid
		}
		fields[key] = value
	}
	if _, err = dec.Token(); err != nil {
		return nil, invalid
	}
	return fields, nil
}
