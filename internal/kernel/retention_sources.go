package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"regexp"
	"strings"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// A source can pin whole dossiers or a run, and can cite hashes or audit
// event IDs. Attempt, finding and sample evidence follows its dossier's hold.
type expirySource struct {
	pins   []expiryKey
	hashes []domain.Hash
	refs   []string
	scope  domain.ID
}

var artifactHashInText = regexp.MustCompile(`(?i)[0-9a-f]{64}`)

func (e *expirySnapshot) pinHash(hash domain.Hash, scope domain.ID, delta int) {
	scopes := mapEntry(e.hashPins, hash)
	scopes[scope] += delta
	if scopes[scope] == 0 {
		delete(scopes, scope)
	}
	e.dependOn(hash, domain.EntityDossier, scope)
	e.dirty[hash] = true
}

func (e *expirySnapshot) applySource(source expirySource, delta int) {
	for _, key := range source.pins {
		prior := e.ownerPins[key]
		e.ownerPins[key] += delta
		if (prior == 0) != (e.ownerPins[key] == 0) {
			e.dirtyOwner(key)
		}
	}
	for _, hash := range source.hashes {
		e.pinHash(hash, source.scope, delta)
	}
	for _, ref := range source.refs {
		if ref == "" {
			continue
		}
		for _, hash := range artifactHashInText.FindAllString(ref, -1) {
			e.pinHash(domain.Hash(strings.ToLower(hash)), source.scope, delta)
		}
		id := domain.ID(ref)
		scopes := mapEntry(e.eventPins, id)
		scopes[source.scope] += delta
		if scopes[source.scope] == 0 {
			delete(scopes, source.scope)
		}
		for _, hash := range e.events[id] {
			e.pinHash(hash, source.scope, delta)
		}
	}
}

func (e *expirySnapshot) setSource(key expiryKey, source expirySource) {
	old := e.sources[key]
	if reflect.DeepEqual(old, source) {
		return
	}
	e.applySource(old, -1)
	e.applySource(source, 1)
	e.sources[key] = source
}

func (e *expirySnapshot) setDossier(d domain.Dossier) error {
	key := expiryKey{domain.EntityDossier, d.ID}
	status := expiryDossier{state: d.State, lastEvent: d.LastEventAt}
	if d.ConfirmedAt != nil {
		status.confirmed = *d.ConfirmedAt
		status.hasConfirmation = true
	}
	if e.status[d.ID] != status {
		e.status[d.ID] = status
		e.dirtyOwner(key)
	}
	source := expirySource{scope: d.ID}
	if !domain.TerminalState(d.State) {
		source.pins = []expiryKey{key}
	}
	if d.Delivery != nil {
		source.hashes = append(source.hashes, d.Delivery.ArtifactSHA256)
	}
	for _, attempt := range d.Attempts {
		source.hashes = append(source.hashes, attempt.ArtifactHashes...)
		source.refs = append(source.refs, attempt.Verification.EvidenceRefs...)
		source.refs = append(source.refs, attempt.RootCauseRef)
	}
	e.setSource(key, source)
	return nil
}

func (e *expirySnapshot) setEvidence(key expiryKey, owner, scope domain.ID, refs []string) {
	if _, known := e.sources[key]; !known {
		e.owned[owner] = append(e.owned[owner], key)
	}
	e.setSource(key, expirySource{refs: refs, scope: scope})
}

func (e *expirySnapshot) dropSource(key expiryKey) {
	if key.kind == domain.EntityDossier {
		delete(e.status, key.id)
		e.dirtyOwner(key)
		for _, owned := range e.owned[key.id] {
			e.dropSource(owned)
		}
		delete(e.owned, key.id)
	}
	e.setSource(key, expirySource{})
	delete(e.sources, key)
}

func loadExpiryRecords[T any](ctx context.Context, e *expirySnapshot, keys map[domain.EntityKind]map[domain.ID]bool, kind domain.EntityKind,
	list func() ([]T, error), get func(context.Context, domain.ID) (T, error), apply func(T) error) error {
	if keys == nil {
		rows, err := list()
		if err != nil {
			return err
		}
		for _, row := range rows {
			if err := apply(row); err != nil {
				return err
			}
		}
		return nil
	}
	for id := range keys[kind] {
		row, err := get(ctx, id)
		if errors.Is(err, store.ErrNotFound) {
			e.dropSource(expiryKey{kind, id})
			continue
		}
		if err != nil {
			return err
		}
		if err := apply(row); err != nil {
			return err
		}
	}
	return nil
}

func (e *expirySnapshot) loadSources(ctx context.Context, r store.Reader, keys map[domain.EntityKind]map[domain.ID]bool) error {
	if err := loadExpiryRecords(ctx, e, keys, domain.EntityDossier,
		func() ([]domain.Dossier, error) { return r.Dossiers(ctx) }, r.Dossier, e.setDossier); err != nil {
		return err
	}
	if err := loadExpiryRecords(ctx, e, keys, domain.EntityAsk,
		func() ([]domain.Ask, error) { return r.Asks(ctx, nil) }, r.Ask, func(a domain.Ask) error {
			var source expirySource
			if a.State == domain.AskOpen {
				for _, id := range a.DossierIDs {
					source.pins = append(source.pins, expiryKey{domain.EntityDossier, id})
				}
				source.refs = append([]string{a.RootCauseKey, a.Question}, a.Options...)
			}
			e.setSource(expiryKey{domain.EntityAsk, a.ID}, source)
			return nil
		}); err != nil {
		return err
	}
	if err := loadExpiryRecords(ctx, e, keys, domain.EntityProposal,
		func() ([]domain.Proposal, error) { return r.Proposals(ctx, nil) }, r.Proposal, func(p domain.Proposal) error {
			diff, err := json.Marshal(p.Diff)
			if err != nil {
				return err
			}
			source := expirySource{refs: []string{string(diff)}}
			for _, id := range p.NamedFailures {
				source.pins = append(source.pins, expiryKey{domain.EntityDossier, id})
			}
			if p.ProposerRunID != nil {
				source.pins = append(source.pins, expiryKey{domain.EntityRun, *p.ProposerRunID})
			}
			e.setSource(expiryKey{domain.EntityProposal, p.ID}, source)
			return nil
		}); err != nil {
		return err
	}
	if err := loadExpiryRecords(ctx, e, keys, domain.EntityGenome,
		func() ([]domain.GenomeVersion, error) { return r.GenomeVersions(ctx, "") },
		func(ctx context.Context, id domain.ID) (domain.GenomeVersion, error) {
			return r.GenomeVersionByLabel(ctx, string(id))
		},
		func(v domain.GenomeVersion) error {
			e.setSource(expiryKey{domain.EntityGenome, domain.ID(v.Label)}, expirySource{refs: []string{v.DiffJSON, v.PayloadJSON}})
			return nil
		}); err != nil {
		return err
	}
	if err := loadExpiryRecords(ctx, e, keys, domain.EntityEvalCase,
		func() ([]domain.EvalCase, error) { return r.EvalCases(ctx) }, r.EvalCase, func(v domain.EvalCase) error {
			e.setEvidence(expiryKey{domain.EntityEvalCase, v.ID}, v.DossierID, "", v.EvidenceRefs)
			return nil
		}); err != nil {
		return err
	}
	if err := loadExpiryRecords(ctx, e, keys, domain.EntityFinding,
		func() ([]domain.AuditFinding, error) { return r.AuditFindings(ctx, nil) }, r.AuditFinding, func(v domain.AuditFinding) error {
			e.setEvidence(expiryKey{domain.EntityFinding, v.ID}, v.DossierID, v.DossierID, v.EvidenceRefs)
			return nil
		}); err != nil {
		return err
	}
	return loadExpiryRecords(ctx, e, keys, domain.EntityBlindSample,
		func() ([]domain.BlindSample, error) { return r.BlindSamples(ctx, "") }, r.BlindSample, func(v domain.BlindSample) error {
			e.setEvidence(expiryKey{domain.EntityBlindSample, v.ID}, v.DossierID, v.DossierID, v.EvidenceRefs)
			return nil
		})
}
