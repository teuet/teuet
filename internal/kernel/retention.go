package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

const artifactExpiryBatch = 16

// outboxRetention is how long a resuming consumer can catch up from the outbox (SPEC §11.2).
const outboxRetention = 30 * 24 * time.Hour

type artifactExpiry struct {
	lastSeen time.Time
	request  bool
}

func (c command) requestArtifactExpiry() ([]domain.Hash, error) {
	eligible, err := c.eligibleArtifactExpiry(nil)
	if err != nil {
		return nil, err
	}
	var hashes []domain.Hash
	for _, hash := range slices.Sorted(maps.Keys(eligible)) {
		if !eligible[hash].request {
			if err := c.artifactEvent(domain.EventArtifactExpiryRequested, hash, nil); err != nil {
				return nil, err
			}
		}
		hashes = append(hashes, hash)
		if len(hashes) == artifactExpiryBatch {
			break
		}
	}
	return hashes, nil
}

func (s *service) expireArtifacts(ctx context.Context, hashes []domain.Hash) error {
	var deleteErr error
	err := s.update(ctx, l0, func(c command) error {
		deleteErr = nil
		// Keep the ledger writer reserved through deletion. New receipts, Asks
		// and evidence references can commit before this check or after deletion.
		eligible, err := c.eligibleArtifactExpiry(hashes)
		if err != nil {
			return err
		}
		deleteCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		for _, hash := range hashes {
			if !eligible[hash].request {
				continue
			}
			if err := s.cfg.CAS.Delete(deleteCtx, hash); err != nil {
				deleteErr = errors.Join(deleteErr, err)
				if deleteCtx.Err() != nil {
					break
				}
				continue
			}
			if err := c.artifactEvent(domain.EventArtifactExpired, hash, nil); err != nil {
				return err
			}
		}
		return nil
	})
	return errors.Join(err, deleteErr)
}

func (c command) eligibleArtifactExpiry(only []domain.Hash) (map[domain.Hash]artifactExpiry, error) {
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{Kinds: []domain.EventKind{
		domain.EventArtifactRecorded, domain.EventArtifactLinked, domain.EventRunCompleted,
		domain.EventArtifactExpiryRequested, domain.EventArtifactExpired,
		domain.EventArtifactQuarantined, domain.EventArtifactRestored, domain.EventArtifactPurged,
	}})
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	seen := make(map[domain.Hash]artifactExpiry)
	for _, row := range rows {
		hashes := row.Detail.ArtifactHashes
		if row.EntityKind == domain.EntityArtifact {
			hashes = []domain.Hash{domain.Hash(row.EntityID)}
		}
		for _, hash := range hashes {
			switch row.Kind {
			case domain.EventArtifactExpiryRequested:
				if e, ok := seen[hash]; ok {
					e.request = true
					seen[hash] = e
				}
			case domain.EventArtifactExpired, domain.EventArtifactQuarantined, domain.EventArtifactPurged:
				delete(seen, hash)
			default:
				seen[hash] = artifactExpiry{lastSeen: later(row.At, seen[hash].lastSeen)}
			}
		}
	}
	artifacts, err := c.tx.Artifacts(c.ctx)
	if err != nil {
		return nil, err
	}
	candidates := make(map[domain.Hash]artifactExpiry)
	logs := make(map[domain.Hash]bool)
	for _, a := range artifacts {
		if only != nil && !slices.Contains(only, a.SHA256) {
			continue
		}
		log := a.Type == domain.ArtifactLog
		age := cas.RetentionEvidence
		if log {
			age = cas.RetentionLogs
		}
		if e, ok := seen[a.SHA256]; ok && !c.at.Before(e.lastSeen.Add(age)) {
			candidates[a.SHA256] = e
			logs[a.SHA256] = log
		}
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	return c.applyArtifactHolds(candidates, logs)
}

func (c command) applyArtifactHolds(candidates map[domain.Hash]artifactExpiry, logs map[domain.Hash]bool) (map[domain.Hash]artifactExpiry, error) {
	dossiers, err := c.tx.Dossiers(c.ctx)
	if err != nil {
		return nil, err
	}
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{})
	if err != nil {
		return nil, err
	}
	pins := artifactPins{dossiers: map[domain.ID]bool{}, runs: map[domain.ID]bool{}, hashes: map[domain.Hash]bool{}, events: map[domain.ID][]domain.Hash{}}
	terminal := make(map[domain.ID]time.Time)
	for _, row := range rows {
		pins.events[row.EventID] = row.Detail.ArtifactHashes
		if row.DossierID != nil && row.DossierRev != nil {
			for _, change := range row.Detail.Changes {
				if change.Field == "state" && (string(change.After) == `"cancelled"` || string(change.After) == `"confirmed"`) {
					terminal[*row.DossierID] = row.At
				}
			}
		}
	}
	for _, d := range dossiers {
		if !domain.TerminalState(d.State) {
			pins.dossiers[d.ID] = true
		}
	}
	if err := c.pinArtifactEvidence(pins); err != nil {
		return nil, err
	}
	states := make(map[domain.ID]domain.DossierState)
	for _, d := range dossiers {
		states[d.ID] = d.State
		if d.ConfirmedAt != nil {
			terminal[d.ID] = *d.ConfirmedAt
		} else if terminal[d.ID].IsZero() {
			terminal[d.ID] = d.LastEventAt
		}
		if pins.dossiers[d.ID] {
			if d.Delivery != nil {
				pins.hashes[d.Delivery.ArtifactSHA256] = true
			}
			for _, attempt := range d.Attempts {
				for _, hash := range attempt.ArtifactHashes {
					pins.hashes[hash] = true
				}
				pins.addRefs(attempt.Verification.EvidenceRefs...)
				pins.addRefs(attempt.RootCauseRef)
			}
		}
	}
	evidence := make(map[domain.Hash]bool)
	for _, row := range rows {
		if row.Kind == domain.EventArtifactScanBlocked || row.Kind == domain.EventArtifactExpiryRequested || row.Kind == domain.EventArtifactExpired {
			continue
		}
		for _, hash := range row.Detail.ArtifactHashes {
			candidate, ok := candidates[hash]
			if !ok {
				continue
			}
			if row.EntityKind == domain.EntityRun && pins.runs[row.EntityID] {
				pins.hashes[hash] = true
			}
			if row.DossierID == nil {
				continue
			}
			id := *row.DossierID
			if pins.dossiers[id] {
				pins.hashes[hash] = true
			}
			if states[id] == domain.DossierConfirmed || row.Kind == domain.EventVerdictRecorded {
				evidence[hash] = true
				if c.at.Before(later(terminal[id], candidate.lastSeen).Add(cas.RetentionEvidence)) {
					pins.hashes[hash] = true
				}
			}
		}
	}
	for hash := range candidates {
		if pins.hashes[hash] || (!logs[hash] && !evidence[hash]) {
			delete(candidates, hash)
		}
	}
	return candidates, nil
}

type artifactPins struct {
	dossiers map[domain.ID]bool
	runs     map[domain.ID]bool
	hashes   map[domain.Hash]bool
	events   map[domain.ID][]domain.Hash
}

var artifactHashInText = regexp.MustCompile(`(?i)[0-9a-f]{64}`)

func (p artifactPins) addRefs(refs ...string) {
	for _, ref := range refs {
		for _, hash := range artifactHashInText.FindAllString(ref, -1) {
			p.hashes[domain.Hash(strings.ToLower(hash))] = true
		}
		for _, hash := range p.events[domain.ID(ref)] {
			p.hashes[hash] = true
		}
	}
}

func (c command) pinArtifactEvidence(pins artifactPins) error {
	asks, err := c.tx.Asks(c.ctx, nil)
	if err != nil {
		return err
	}
	for _, ask := range asks {
		if ask.State == domain.AskOpen {
			for _, id := range ask.DossierIDs {
				pins.dossiers[id] = true
			}
			pins.addRefs(ask.RootCauseKey, ask.Question)
			pins.addRefs(ask.Options...)
		}
	}
	proposals, err := c.tx.Proposals(c.ctx, nil)
	if err != nil {
		return err
	}
	for _, p := range proposals {
		for _, id := range p.NamedFailures {
			pins.dossiers[id] = true
		}
		if p.ProposerRunID != nil {
			pins.runs[*p.ProposerRunID] = true
		}
		diff, err := json.Marshal(p.Diff)
		if err != nil {
			return err
		}
		pins.addRefs(string(diff))
	}
	versions, err := c.tx.GenomeVersions(c.ctx, "")
	if err != nil {
		return err
	}
	for _, v := range versions {
		pins.addRefs(v.DiffJSON, v.PayloadJSON)
	}
	cases, err := c.tx.EvalCases(c.ctx)
	if err != nil {
		return err
	}
	for _, ec := range cases {
		pins.addRefs(ec.EvidenceRefs...)
	}
	findings, err := c.tx.AuditFindings(c.ctx, nil)
	if err != nil {
		return err
	}
	for _, f := range findings {
		if pins.dossiers[f.DossierID] {
			pins.addRefs(f.EvidenceRefs...)
		}
	}
	samples, err := c.tx.BlindSamples(c.ctx, "")
	if err != nil {
		return err
	}
	for _, sample := range samples {
		if pins.dossiers[sample.DossierID] {
			pins.addRefs(sample.EvidenceRefs...)
		}
	}
	return nil
}
