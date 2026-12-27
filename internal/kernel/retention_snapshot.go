package kernel

import (
	"context"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

type expiryKey struct {
	kind domain.EntityKind
	id   domain.ID
}

type expiryReference struct {
	dossier, run domain.ID
	verdict      bool
}

// expirySnapshot is private to one retention round. Reverse lookups identify
// hashes to reconsider when a dossier, run, or evidence source changes.
type expirySnapshot struct {
	at         time.Time
	cursor     int64
	ready      []domain.Hash
	dirty      map[domain.Hash]bool
	seen       map[domain.Hash]artifactExpiry
	types      map[domain.Hash]domain.ArtifactType
	events     map[domain.ID][]domain.Hash
	references map[domain.Hash]map[expiryReference]bool
	byOwner    map[expiryKey]map[domain.Hash]bool
	terminal   map[domain.ID]time.Time
	status     map[domain.ID]expiryDossier
	sources    map[expiryKey]expirySource
	owned      map[domain.ID][]expiryKey
	ownerPins  map[expiryKey]int
	hashPins   map[domain.Hash]map[domain.ID]int
	eventPins  map[domain.ID]map[domain.ID]int
}

type expiryDossier struct {
	state                domain.DossierState
	confirmed, lastEvent time.Time
	hasConfirmation      bool
}

func readExpirySnapshot(ctx context.Context, r store.Reader, at time.Time) (*expirySnapshot, error) {
	e := &expirySnapshot{
		at: at, dirty: map[domain.Hash]bool{}, seen: map[domain.Hash]artifactExpiry{}, types: map[domain.Hash]domain.ArtifactType{},
		events: map[domain.ID][]domain.Hash{}, references: map[domain.Hash]map[expiryReference]bool{}, byOwner: map[expiryKey]map[domain.Hash]bool{},
		terminal: map[domain.ID]time.Time{}, status: map[domain.ID]expiryDossier{}, owned: map[domain.ID][]expiryKey{},
		sources: map[expiryKey]expirySource{}, ownerPins: map[expiryKey]int{}, hashPins: map[domain.Hash]map[domain.ID]int{},
		eventPins: map[domain.ID]map[domain.ID]int{},
	}
	var err error
	if e.cursor, err = r.ArtifactAuditCursor(ctx); err != nil {
		return nil, err
	}
	rows, err := r.ArtifactAudit(ctx, nil)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		e.addAudit(row)
	}
	artifacts, err := r.Artifacts(ctx)
	if err != nil {
		return nil, err
	}
	for _, a := range artifacts {
		e.types[a.SHA256] = a.Type
	}
	if err := e.loadSources(ctx, r, nil); err != nil {
		return nil, err
	}
	for hash := range e.seen {
		if e.eligible(hash) {
			e.ready = append(e.ready, hash)
		}
	}
	slices.Sort(e.ready)
	clear(e.dirty)
	return e, nil
}

func (e *expirySnapshot) catchUp(ctx context.Context, r store.Reader) error {
	rows, err := r.ArtifactAudit(ctx, &e.cursor)
	if err != nil {
		return err
	}
	keys := make(map[domain.EntityKind]map[domain.ID]bool)
	for _, row := range rows {
		e.cursor = row.Cursor
		e.addAudit(row)
		mapEntry(keys, row.EntityKind)[row.EntityID] = true
	}
	for id := range keys[domain.EntityArtifact] {
		hash := domain.Hash(id)
		if _, known := e.types[hash]; known {
			continue
		}
		a, err := r.Artifact(ctx, hash)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		e.types[a.SHA256] = a.Type
	}
	return e.loadSources(ctx, r, keys)
}

func (e *expirySnapshot) addAudit(row store.ArtifactAuditRow) {
	dossier, run := domain.ID(""), domain.ID("")
	if row.DossierID != nil {
		dossier = *row.DossierID
		if row.Terminal {
			e.terminal[dossier] = row.At
			e.dirtyOwner(expiryKey{domain.EntityDossier, dossier})
		}
	}
	if row.EntityKind == domain.EntityRun {
		run = row.EntityID
	}
	if len(row.Hashes) > 0 {
		e.events[row.EventID] = row.Hashes
	}
	for _, hash := range row.Hashes {
		for scope, count := range e.eventPins[row.EventID] {
			e.pinHash(hash, scope, count)
		}
		switch row.Kind {
		case domain.EventArtifactScanBlocked, domain.EventArtifactExpiryRequested, domain.EventArtifactExpired:
			continue
		}
		ref := expiryReference{dossier: dossier, run: run, verdict: row.Kind == domain.EventVerdictRecorded}
		if ref.dossier != "" || ref.run != "" {
			mapEntry(e.references, hash)[ref] = true
			e.dependOn(hash, domain.EntityDossier, dossier)
			e.dependOn(hash, domain.EntityRun, run)
			e.dirty[hash] = true
		}
	}

	switch row.Kind {
	case domain.EventArtifactRecorded, domain.EventArtifactLinked, domain.EventRunCompleted,
		domain.EventArtifactExpiryRequested, domain.EventArtifactExpired,
		domain.EventArtifactQuarantined, domain.EventArtifactRestored, domain.EventArtifactPurged:
		hashes := row.Hashes
		if row.EntityKind == domain.EntityArtifact {
			hashes = []domain.Hash{domain.Hash(row.EntityID)}
		}
		for _, hash := range hashes {
			e.dirty[hash] = true
			switch row.Kind {
			case domain.EventArtifactExpiryRequested:
				if seen, ok := e.seen[hash]; ok {
					seen.request = true
					e.seen[hash] = seen
				}
			case domain.EventArtifactExpired, domain.EventArtifactQuarantined, domain.EventArtifactPurged:
				delete(e.seen, hash)
			default:
				e.seen[hash] = artifactExpiry{lastSeen: later(row.At, e.seen[hash].lastSeen)}
			}
		}
	}
}

func (e *expirySnapshot) dependOn(hash domain.Hash, kind domain.EntityKind, id domain.ID) {
	if id != "" {
		mapEntry(e.byOwner, expiryKey{kind, id})[hash] = true
	}
}

func (e *expirySnapshot) dirtyOwner(key expiryKey) {
	maps.Copy(e.dirty, e.byOwner[key])
}

func (e *expirySnapshot) eligible(hash domain.Hash) bool {
	seen, ok := e.seen[hash]
	typ, recorded := e.types[hash]
	log := typ == domain.ArtifactLog
	age := cas.RetentionEvidence
	if log {
		age = cas.RetentionLogs
	}
	if !ok || !recorded || e.at.Before(seen.lastSeen.Add(age)) {
		return false
	}
	for scope, count := range e.hashPins[hash] {
		if count > 0 && (scope == "" || e.ownerPins[expiryKey{domain.EntityDossier, scope}] > 0) {
			return false
		}
	}
	evidence := false
	for ref := range e.references[hash] {
		if ref.run != "" && e.ownerPins[expiryKey{domain.EntityRun, ref.run}] > 0 {
			return false
		}
		if ref.dossier == "" {
			continue
		}
		if e.ownerPins[expiryKey{domain.EntityDossier, ref.dossier}] > 0 {
			return false
		}
		d := e.status[ref.dossier]
		if d.state == domain.DossierConfirmed || ref.verdict {
			evidence = true
			terminal := d.confirmed
			if !d.hasConfirmation {
				terminal = e.terminal[ref.dossier]
				if terminal.IsZero() {
					terminal = d.lastEvent
				}
			}
			if e.at.Before(later(terminal, seen.lastSeen).Add(cas.RetentionEvidence)) {
				return false
			}
		}
	}
	return log || evidence
}

func mapEntry[K comparable, V comparable, T any](m map[K]map[V]T, key K) map[V]T {
	if m[key] == nil {
		m[key] = make(map[V]T)
	}
	return m[key]
}
