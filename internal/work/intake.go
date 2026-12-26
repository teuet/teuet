package work

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/observer"
	"github.com/teuet/teuet/internal/store"
)

func (p processor) Ingest(ctx context.Context, tx store.Tx, lifecycle Lifecycle, scan observer.Scan, now time.Time) error {
	repo, err := tx.Repository(ctx, scan.RepoID)
	if err != nil {
		return err
	}
	if repo.Rev != scan.BaseRev {
		return fmt.Errorf("stale repository scan: %w", store.ErrConflict)
	}
	tips, err := scanTips(scan.Tips)
	if err != nil {
		return err
	}
	ancestry, err := scanBindings(scan.Bindings)
	if err != nil {
		return err
	}
	commits := slices.Clone(scan.Commits)
	slices.SortFunc(commits, func(a, b observer.Commit) int { return strings.Compare(a.OID, b.OID) })

	actor := kernelActor()
	now = domain.UTC(now)
	nextBindings, bindings, suspended, err := resolveBindings(repo.Bindings, tips, commits, ancestry, now)
	if err != nil {
		return err
	}
	// The node moves a branch with a publisher when a change landed outside, maybe before L0
	// hears of it, so a commit there delivers nothing by itself (SPEC §4.7).
	maps.DeleteFunc(bindings, func(ref string, _ domain.RefBinding) bool {
		entry, _ := repo.Target(ref)
		return entry.PublishTo != ""
	})
	tipOIDs := make(map[string]string, len(tips))
	for _, tip := range tips {
		tipOIDs[tip.Ref] = tip.OID
	}
	var links, tipLinks []domain.ArtifactLink
	changed := suspended
	for i, commit := range commits {
		if err := validateCommit(commit); err != nil {
			return err
		}
		if commit.Baseline && (repo.LastScanAt != nil || repo.RetroSince == nil) {
			return fmt.Errorf("baseline commit is only valid on an initial bounded repository scan")
		}
		if i > 0 && commits[i-1].OID == commit.OID {
			previous := commits[i-1]
			if previous.Artifact != commit.Artifact || previous.Ref != commit.Ref || previous.Baseline != commit.Baseline || !slices.Equal(previous.CandidateRefs, commit.CandidateRefs) {
				return fmt.Errorf("inconsistent sightings in repository scan: %w", store.ErrConflict)
			}
			continue
		}
		added, link, err := p.ingestCommit(ctx, tx, repo.ID, tips, bindings, commit, actor, now)
		if err != nil {
			return err
		}
		changed = changed || added
		if link == nil {
			continue
		}
		if slices.ContainsFunc(commit.CandidateRefs, func(ref string) bool {
			binding := bindings[ref]
			return tipOIDs[ref] == commit.OID && binding.DossierID == link.DossierID && binding.IntentRev == link.IntentRev
		}) {
			tipLinks = append(tipLinks, *link)
		} else {
			links = append(links, *link)
		}
	}

	// Record eligible tips last so pending delivery uses the same order.
	links = append(links, tipLinks...)
	lastLink := make(map[domain.ID]domain.ID)
	for _, link := range links {
		event := p.event(actor, now, domain.EventArtifactLinked, domain.EntityLink, link.ID)
		event.DossierID = &link.DossierID
		event.Detail.RelatedIDs = []domain.ID{*link.ObservationID}
		event.Detail.ArtifactHashes = []domain.Hash{link.ArtifactSHA256}
		if err := tx.InsertArtifactLink(ctx, link, event); err != nil {
			return err
		}
		lastLink[link.DossierID] = link.ID
	}
	for _, link := range links {
		if lastLink[link.DossierID] == link.ID {
			if err := lifecycle.TryDeliverObserved(ctx, tx, actor, link, now); err != nil {
				return err
			}
		}
	}

	// Refresh scan freshness on a successful scan, including scans that found
	// no new work. A backwards clock correction cannot regress the checkpoint.
	scannedAt := now
	if scannedAt.Before(repo.RegisteredAt) {
		scannedAt = repo.RegisteredAt
	}
	if repo.LastScanAt != nil && !changed && slices.Equal(repo.RefTips, tips) {
		// Only the first and each changed scan are audited checkpoints. An
		// unchanged scan advances freshness alone, like a heartbeat.
		return tx.TouchRepository(ctx, repo.ID, scannedAt)
	}
	if repo.LastScanAt != nil && !scannedAt.After(*repo.LastScanAt) {
		scannedAt = *repo.LastScanAt
	}
	repo.RefTips, repo.LastScanAt = tips, &scannedAt
	repo.Rev++
	event := p.event(actor, now, domain.EventRepoScanned, domain.EntityRepository, repo.ID)
	if suspended {
		before, err := json.Marshal(repo.Bindings)
		if err != nil {
			return err
		}
		after, err := json.Marshal(nextBindings)
		if err != nil {
			return err
		}
		event.Detail.ReasonCode = "binding_anchor_unreachable"
		event.Detail.Changes = []domain.FieldChange{{Field: "bindings", Before: before, After: after}}
		repo.Bindings = nextBindings
	}
	return tx.UpdateRepository(ctx, scan.BaseRev, repo, event)
}

func scanBindings(input []observer.BindingAncestry) (map[string]observer.BindingAncestry, error) {
	results := make(map[string]observer.BindingAncestry, len(input))
	for _, check := range input {
		if !localRef(check.Ref) || (check.BaseOID != "" && !domain.ValidOID(check.BaseOID)) || (check.TipOID != "" && !domain.ValidOID(check.TipOID)) {
			return nil, fmt.Errorf("invalid binding ancestry in observer scan")
		}
		if prev, ok := results[check.Ref]; ok {
			if prev != check {
				return nil, fmt.Errorf("conflicting binding ancestry in observer scan: %w", store.ErrConflict)
			}
			continue
		}
		results[check.Ref] = check
	}
	return results, nil
}

// resolveBindings applies per-binding ancestry results from the observer scan.
// Suspension is sticky: once suspended, a binding remains suspended in repo.Bindings
// until an authorized human explicitly rebinds the ref.
func resolveBindings(bindings []domain.RefBinding, tips []domain.GitTip, commits []observer.Commit, ancestry map[string]observer.BindingAncestry, now time.Time) ([]domain.RefBinding, map[string]domain.RefBinding, bool, error) {
	next := make([]domain.RefBinding, 0, len(bindings))
	active := make(map[string]domain.RefBinding, len(bindings))
	var suspended bool
	for _, binding := range bindings {
		if binding.Suspended() {
			next = append(next, binding)
			continue
		}
		broken := false
		if check, ok := ancestry[binding.Ref]; ok {
			if check.BaseOID != binding.BaseOID {
				return nil, nil, false, fmt.Errorf("binding ancestry does not match current anchor: %w", store.ErrConflict)
			}
			broken = !check.AnchorIsAncestor
		} else {
			tip, found := slices.BinarySearchFunc(tips, binding.Ref, func(tip domain.GitTip, ref string) int {
				return strings.Compare(tip.Ref, ref)
			})
			if found && binding.BaseOID != "" && binding.BaseOID != tips[tip].OID {
				commit, reported := slices.BinarySearchFunc(commits, tips[tip].OID, func(commit observer.Commit, oid string) int {
					return strings.Compare(commit.OID, oid)
				})
				if reported && !slices.Contains(commits[commit].CandidateRefs, binding.Ref) {
					broken = true
				}
			}
		}
		if broken {
			at := now
			binding.SuspendedAt = &at
			binding.SuspendReason = "binding_anchor_unreachable"
			suspended = true
			next = append(next, binding)
			continue
		}
		next = append(next, binding)
		active[binding.Ref] = binding
	}
	return next, active, suspended, nil
}

func scanTips(input []domain.GitTip) ([]domain.GitTip, error) {
	tips := append([]domain.GitTip{}, input...)
	slices.SortFunc(tips, func(a, b domain.GitTip) int { return strings.Compare(a.Ref, b.Ref) })
	for i, tip := range tips {
		if !localRef(tip.Ref) || !domain.ValidOID(tip.OID) {
			return nil, fmt.Errorf("invalid Git tip in observer scan")
		}
		if i > 0 && tips[i-1].Ref == tip.Ref && tips[i-1].OID != tip.OID {
			return nil, fmt.Errorf("conflicting tips in observer scan: %w", store.ErrConflict)
		}
	}
	return slices.Compact(tips), nil
}

func validateCommit(commit observer.Commit) error {
	artifact := commit.Artifact
	content := []byte("commit\x001\x00" + commit.OID + "\n")
	if !domain.ValidOID(commit.OID) || (commit.Ref != "" && !localRef(commit.Ref)) ||
		artifact.Type != domain.ArtifactCommit || artifact.SchemaVer != 1 ||
		(artifact.SecretScan != domain.ScanClean && artifact.SecretScan != domain.ScanRedacted) ||
		artifact.Size != int64(len(content)) || artifact.RetentionClass != "evidence" {
		return fmt.Errorf("invalid commit evidence in observer scan")
	}
	digest := sha256.Sum256(content)
	hash := hex.EncodeToString(digest[:])
	if artifact.SHA256 != domain.Hash(hash) || artifact.CASRef != "cas:sha256:"+hash {
		return fmt.Errorf("commit evidence does not match its schema 1 envelope")
	}
	return nil
}

func (p processor) ingestCommit(ctx context.Context, tx store.Tx, repoID domain.ID, tips []domain.GitTip, bindings map[string]domain.RefBinding, commit observer.Commit, actor domain.Principal, now time.Time) (bool, *domain.ArtifactLink, error) {
	artifact := commit.Artifact
	observation, err := tx.ObservationByKey(ctx, repoID, commit.OID)
	if err == nil {
		if observation.ArtifactSHA256 != artifact.SHA256 {
			return false, nil, fmt.Errorf("observation evidence differs from first sighting: %w", store.ErrConflict)
		}
		existing, err := tx.Artifact(ctx, artifact.SHA256)
		if err == nil && existing != artifact {
			return false, nil, fmt.Errorf("artifact metadata differs from first sighting: %w", store.ErrConflict)
		}
		return false, nil, err
	}
	if !errors.Is(err, store.ErrNotFound) {
		return false, nil, err
	}

	dossier, err := eligibleDossier(ctx, tx, repoID, bindings, commit)
	if err != nil {
		return false, nil, err
	}
	if err := p.recordArtifact(ctx, tx, artifact, actor, now); err != nil {
		return false, nil, err
	}
	ref := commit.Ref
	if ref == "" {
		// A tip match alone cannot establish fleet-only reachability.
		if tipRef := domain.TipRefForOID(tips, commit.OID); !domain.IsFleetBranch(tipRef) {
			ref = tipRef
		}
	}
	baseline := commit.Baseline && dossier == nil
	observation = domain.Observation{
		ID: p.ids.NewID(), RepoID: repoID, Ref: ref, GitOID: commit.OID, ArtifactSHA256: artifact.SHA256,
		ObservedAt: now, Baseline: baseline,
	}
	if dossier != nil {
		observation.AutoLinkedDossierID = &dossier.ID
	}
	fleetOnly := observation.IsUnlinkedFleetCommit()
	event := p.event(actor, now, domain.EventObservationRecorded, domain.EntityObservation, observation.ID)
	event.DossierID = observation.AutoLinkedDossierID
	event.Detail.RelatedIDs = []domain.ID{repoID}
	event.Detail.ArtifactHashes = []domain.Hash{artifact.SHA256}
	if baseline {
		event.Detail.ReasonCode = "retro_baseline"
	} else if fleetOnly {
		event.Detail.ReasonCode = "fleet_branch"
	}
	if err := tx.InsertObservation(ctx, observation, event); err != nil {
		return false, nil, err
	}
	if dossier == nil {
		return true, nil, nil
	}
	return true, &domain.ArtifactLink{
		ID: p.ids.NewID(), ArtifactSHA256: observation.ArtifactSHA256, DossierID: dossier.ID,
		IntentRev: dossier.Intent.Rev, ObservationID: &observation.ID, LinkedAt: now,
	}, nil
}

func eligibleDossier(ctx context.Context, tx store.Tx, repoID domain.ID, bindings map[string]domain.RefBinding, commit observer.Commit) (*domain.Dossier, error) {
	var target *domain.Dossier
	for _, ref := range commit.CandidateRefs {
		binding, ok := bindings[ref]
		if !ok || binding.BaseOID == commit.OID {
			continue
		}
		if target != nil && target.ID == binding.DossierID {
			continue
		}
		dossier, err := tx.Dossier(ctx, binding.DossierID)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if domain.TerminalState(dossier.State) || dossier.Intent.Rev != binding.IntentRev {
			continue
		}
		if !slices.ContainsFunc(dossier.RepoTargets, func(target domain.RepoTarget) bool { return target.RepoID == repoID }) {
			continue
		}
		if target != nil {
			return nil, nil
		}
		target = &dossier
	}
	return target, nil
}

func (p processor) recordArtifact(ctx context.Context, tx store.Tx, artifact domain.Artifact, actor domain.Principal, now time.Time) error {
	existing, err := tx.Artifact(ctx, artifact.SHA256)
	if err == nil {
		if existing != artifact {
			return fmt.Errorf("artifact metadata differs from first sighting: %w", store.ErrConflict)
		}
		return nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return err
	}
	event := p.event(actor, now, domain.EventArtifactRecorded, domain.EntityArtifact, domain.ID(artifact.SHA256))
	return tx.InsertArtifact(ctx, artifact, event)
}
