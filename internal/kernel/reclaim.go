package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// State garbage collection. The planner proposes residue from ledger facts alone; apply moves
// CAS bytes into the quarantine area and records a restoration receipt on the ledger. Nothing is
// hard-deleted until a human or L3 purges a receipt past its grace window.
const (
	quarantineGrace  = 30 * 24 * time.Hour
	genomeRetention  = 90 * 24 * time.Hour
	reclaimUnplanned = "no longer a reclaim candidate"
)

// artifactReclaims proposes CAS artifacts with no live reference. It reuses the artifact expiry
// rule (reference pins plus retention windows) so there is one definition of "unreferenced".
func (c command) artifactReclaims(only []domain.Hash) ([]domain.ReclaimCandidate, error) {
	eligible, err := c.eligibleArtifactExpiry(only)
	if err != nil || len(eligible) == 0 {
		return nil, err
	}
	artifacts, err := c.tx.Artifacts(c.ctx)
	if err != nil {
		return nil, err
	}
	types := make(map[domain.Hash]domain.ArtifactType, len(artifacts))
	for _, a := range artifacts {
		types[a.SHA256] = a.Type
	}
	var out []domain.ReclaimCandidate
	for _, hash := range slices.Sorted(maps.Keys(eligible)) {
		cand := domain.ReclaimCandidate{Class: domain.ReclaimArtifact, Ref: string(hash), Reason: "no live reference past retention"}
		if types[hash] == domain.ArtifactLog {
			cand.Class, cand.Reason = domain.ReclaimRunDetritus, "run log of a terminal or unreferenced run past retention"
		}
		out = append(out, cand)
	}
	return out, nil
}

// genomeReclaims proposes retired genome versions past the window. The active version, its parent
// (the one-click rollback target), every version a rollback arc names, and any version a live
// dossier is pinned to are never proposed.
func (c command) genomeReclaims() ([]domain.ReclaimCandidate, error) {
	dossiers, err := c.tx.Dossiers(c.ctx)
	if err != nil {
		return nil, err
	}
	pinned := make(map[string]bool)
	for _, d := range dossiers {
		if !domain.TerminalState(d.State) {
			pinned[d.PolicyPackVer] = true
		}
	}
	var out []domain.ReclaimCandidate
	for _, track := range []domain.GenomeTrack{domain.TrackRouterState, domain.TrackPolicyPack} {
		versions, err := c.tx.GenomeVersions(c.ctx, track)
		if err != nil {
			return nil, err
		}
		protected := make(map[int64]bool)
		for _, v := range versions {
			if v.Active && v.ParentVer != nil {
				protected[*v.ParentVer] = true
			}
			if v.RolledBackFrom != nil {
				protected[*v.RolledBackFrom] = true
			}
			protected[rollbackTarget(v)] = true
		}
		for _, v := range versions {
			if v.Active || protected[v.Version] || pinned[v.Label] || c.at.Before(v.CreatedAt.Add(genomeRetention)) {
				continue
			}
			out = append(out, domain.ReclaimCandidate{Class: domain.ReclaimGenomeVersion, Ref: genomeRef(v),
				Reason: "retired, past the retention window, not active, not a rollback target"})
		}
	}
	return out, nil
}

// rollbackTarget returns the version a rollback-created version restored, or 0.
func rollbackTarget(v domain.GenomeVersion) int64 {
	if v.RolledBackFrom == nil {
		return 0
	}
	var diff struct {
		To int64 `json:"rollback_to"`
	}
	_ = json.Unmarshal([]byte(v.DiffJSON), &diff)
	return diff.To
}

func genomeRef(v domain.GenomeVersion) string { return fmt.Sprintf("%s/v%d", v.Track, v.Version) }

func (c command) reclaimCandidates(only []domain.Hash) ([]domain.ReclaimCandidate, error) {
	out, err := c.artifactReclaims(only)
	if err != nil || only != nil {
		return out, err
	}
	genome, err := c.genomeReclaims()
	return append(out, genome...), err
}

// quarantineReceipts returns the receipts whose latest state is quarantined, ordered by ref.
func (c command) quarantineReceipts() ([]domain.ReclaimReceipt, error) {
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{Kinds: []domain.EventKind{
		domain.EventArtifactQuarantined, domain.EventArtifactRestored, domain.EventArtifactPurged,
	}})
	if err != nil {
		return nil, err
	}
	held := make(map[string]domain.ReclaimReceipt)
	for _, row := range rows {
		ref := string(row.EntityID)
		if row.Kind == domain.EventArtifactQuarantined && row.Detail.Reclaim != nil {
			held[ref] = *row.Detail.Reclaim
		} else {
			delete(held, ref)
		}
	}
	out := make([]domain.ReclaimReceipt, 0, len(held))
	for _, ref := range slices.Sorted(maps.Keys(held)) {
		out = append(out, held[ref])
	}
	return out, nil
}

// ReclaimPlan is the read-only proposal; it appends nothing to the ledger.
func (s *service) ReclaimPlan(ctx context.Context) (domain.ReclaimPlan, error) {
	return write(ctx, s, l0, func(c command) (domain.ReclaimPlan, error) {
		plan := domain.ReclaimPlan{At: c.at, GraceSeconds: int64(quarantineGrace / time.Second)}
		var err error
		if plan.Candidates, err = c.reclaimCandidates(nil); err != nil {
			return plan, err
		}
		if plan.Quarantined, err = c.quarantineReceipts(); err != nil {
			return plan, err
		}
		if s.cfg.CAS == nil || s.cfg.Quarantine == nil {
			plan.QuarantineUnavailable = "no quarantine store is configured"
		}
		return plan, nil
	})
}

// ApplyReclaim quarantines the planned refs. Every precondition is re-checked inside the writer:
// a ref that is no longer a candidate, or whose bytes no longer match their hash, is skipped.
// Quarantine is reversible, so any planner (human, L3 or the kernel) may apply it.
func (s *service) ApplyReclaim(ctx context.Context, actor domain.Principal, refs []string) (domain.ReclaimResult, error) {
	if !canPlan(actor) && actor != l0 {
		return domain.ReclaimResult{}, ErrForbidden
	}
	if s.cfg.CAS == nil || s.cfg.Quarantine == nil {
		return domain.ReclaimResult{}, invalid("quarantine store is unavailable")
	}
	return plannerWrite(ctx, s, actor, func(c command) (domain.ReclaimResult, error) {
		fresh, err := c.reclaimCandidates(nil)
		if err != nil {
			return domain.ReclaimResult{}, err
		}
		current := make(map[string]domain.ReclaimCandidate, len(fresh))
		for _, cand := range fresh {
			current[cand.Ref] = cand
		}
		res := domain.ReclaimResult{Quarantined: []domain.ReclaimReceipt{}, Skipped: []domain.ReclaimSkip{}}
		for _, ref := range refs {
			cand, ok := current[ref]
			if !ok {
				res.Skipped = append(res.Skipped, domain.ReclaimSkip{Ref: ref, Reason: reclaimUnplanned})
				continue
			}
			if cand.Class == domain.ReclaimGenomeVersion {
				res.Skipped = append(res.Skipped, domain.ReclaimSkip{Ref: ref, Reason: "genome rows are proposal-only: row quarantine is not supported"})
				continue
			}
			receipt, reason, err := c.quarantine(cand, domain.Hash(ref))
			if err != nil {
				return domain.ReclaimResult{}, err
			}
			if reason != "" {
				res.Skipped = append(res.Skipped, domain.ReclaimSkip{Ref: ref, Reason: reason})
				continue
			}
			res.Quarantined = append(res.Quarantined, receipt)
		}
		return res, nil
	})
}

// quarantine copies verified bytes into the quarantine area, records the receipt, then removes the
// original. A non-empty reason means the precondition failed and nothing moved.
func (c command) quarantine(cand domain.ReclaimCandidate, hash domain.Hash) (domain.ReclaimReceipt, string, error) {
	content, err := c.s.cfg.CAS.Get(c.ctx, hash)
	if errors.Is(err, cas.ErrNotFound) {
		return domain.ReclaimReceipt{}, "bytes are already absent", nil
	}
	if err != nil {
		return domain.ReclaimReceipt{}, "", err
	}
	if domain.SHA256Hex(content) != hash {
		return domain.ReclaimReceipt{}, "stored bytes no longer match their hash", nil
	}
	receipt := domain.ReclaimReceipt{
		Class: cand.Class, Ref: cand.Ref, SHA256: hash, SizeBytes: int64(len(content)),
		Location: "quarantine:" + string(hash), Restore: "teuet reclaim restore " + string(hash),
		QuarantinedAt: c.at, GraceUntil: c.at.Add(quarantineGrace),
	}
	ev := c.event(domain.EventArtifactQuarantined, domain.EntityArtifact, domain.ID(hash), nil)
	ev.Detail.ArtifactHashes, ev.Detail.Reclaim = []domain.Hash{hash}, &receipt
	if err := c.tx.AppendEvent(c.ctx, ev); err != nil {
		return receipt, "", err
	}
	if err := c.s.cfg.Quarantine.PutRaw(c.ctx, hash, content); err != nil {
		return receipt, "", err
	}
	return receipt, "", c.s.cfg.CAS.Delete(c.ctx, hash)
}

// RestoreReclaimed moves quarantined bytes back into the CAS. The restored artifact starts a fresh
// retention window, so it is not immediately re-proposed.
func (s *service) RestoreReclaimed(ctx context.Context, actor domain.Principal, hash domain.Hash) error {
	if !canPlan(actor) {
		return ErrForbidden
	}
	return s.plannerUpdate(ctx, actor, func(c command) error {
		if _, err := c.heldReceipt(hash); err != nil {
			return err
		}
		content, err := s.cfg.Quarantine.Get(ctx, hash)
		if err != nil {
			return err
		}
		if err := s.cfg.CAS.PutRaw(ctx, hash, content); err != nil {
			return err
		}
		return c.artifactEvent(domain.EventArtifactRestored, hash, nil)
	})
}

// PurgeQuarantined hard-deletes one quarantined item after its grace window. It is irreversible,
// so only a human or L3 may do it; the kernel never purges on its own.
func (s *service) PurgeQuarantined(ctx context.Context, actor domain.Principal, hash domain.Hash) error {
	if !canPlan(actor) {
		return ErrForbidden
	}
	return s.plannerUpdate(ctx, actor, func(c command) error {
		receipt, err := c.heldReceipt(hash)
		if err != nil {
			return err
		}
		if c.at.Before(receipt.GraceUntil) {
			return invalid("quarantine grace window has not elapsed")
		}
		if err := s.cfg.Quarantine.Delete(ctx, hash); err != nil {
			return err
		}
		return c.artifactEvent(domain.EventArtifactPurged, hash, nil)
	})
}

func (c command) heldReceipt(hash domain.Hash) (domain.ReclaimReceipt, error) {
	if c.s.cfg.CAS == nil || c.s.cfg.Quarantine == nil {
		return domain.ReclaimReceipt{}, invalid("quarantine store is unavailable")
	}
	receipts, err := c.quarantineReceipts()
	if err != nil {
		return domain.ReclaimReceipt{}, err
	}
	for _, r := range receipts {
		if r.SHA256 == hash {
			return r, nil
		}
	}
	return domain.ReclaimReceipt{}, invalid("artifact is not quarantined")
}
