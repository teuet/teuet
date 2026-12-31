package kernel

import (
	"encoding/json"
	"slices"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

func (c command) latestScopedLanding(branch domain.RepoBranch, since time.Time) (domain.SideEffect, error) {
	merges, err := c.branchMerges()
	if err != nil {
		return domain.SideEffect{}, err
	}
	landings, err := c.batchLandings(merges[branch], since)
	if err != nil {
		return domain.SideEffect{}, err
	}
	for _, landing := range slices.Backward(landings) {
		if domain.ValidOID(landing.ResultRef) {
			return landing.SideEffect, nil
		}
	}
	return domain.SideEffect{}, nil
}

// scopedLandingAfter finds the latest branch commit recorded after the run's
// brief was chosen. Use audit order even when the clock gives both the same time.
func (c command) scopedLandingAfter(branch domain.RepoBranch, run domain.Run, event domain.EventKind) (string, error) {
	since := run.QueuedAt
	kinds := []domain.EventKind{domain.EventSideEffectCommitted, event}
	if event == domain.EventRunQueued {
		kinds = append(kinds, domain.EventRunFailover)
	} else if run.LeasedAt != nil {
		since = *run.LeasedAt
	}
	landing, err := c.latestScopedLanding(branch, since)
	if err != nil || landing.OpID == "" {
		return "", err
	}
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{
		EntityIDs: []domain.ID{domain.ID(landing.OpID), run.ID}, Kinds: kinds,
	})
	if err == nil && len(rows) != 0 && rows[len(rows)-1].EntityID == domain.ID(landing.OpID) {
		return landing.ResultRef, nil
	}
	return "", err
}

// landingFollowed reports whether d landed on all its branches and one of them took a later
// landing since, which can hold the repair of what a check of d found.
func (c command) landingFollowed(d domain.Dossier) (bool, error) {
	landings, err := dispatch.BranchLandings(c.ctx, c.tx, d)
	if err != nil {
		return false, err
	}
	for id, own := range landings {
		repo, err := c.tx.Repository(c.ctx, id)
		if err != nil {
			return false, err
		}
		ref, _ := dispatch.ItemBranch(repo, d)
		last, err := c.latestScopedLanding(domain.RepoBranch{RepoID: id, Branch: ref}, own.UpdatedAt)
		if err != nil {
			return false, err
		}
		if last.OpID != "" && last.ResultRef != own.ResultRef {
			return true, nil
		}
	}
	return false, nil
}

// refreshScopedBrief picks up landings that arrived while a retry was queued.
func (c command) refreshScopedBrief(run domain.Run, brief string) (string, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(brief), &fields); err != nil || fields["scoped_retry"] == nil {
		return brief, nil
	}
	var retry domain.ScopedRetry
	if err := json.Unmarshal(fields["scoped_retry"], &retry); err != nil || retry.BaseOID == "" {
		return brief, err
	}
	var branch domain.RepoBranch
	if err := json.Unmarshal(fields["repo_id"], &branch.RepoID); err != nil {
		return "", err
	}
	if err := json.Unmarshal(fields["base_ref"], &branch.Branch); err != nil {
		return "", err
	}
	tip, err := c.scopedLandingAfter(branch, run, domain.EventRunQueued)
	if err != nil || tip == "" || tip == retry.BaseOID {
		return brief, err
	}
	retry.BaseOID = tip
	fields["scoped_retry"], err = json.Marshal(retry)
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(fields)
	return string(raw), err
}

func waitingScoped(d domain.Dossier) bool {
	return d.State == domain.DossierDelivered && d.Delivery != nil && d.WaitingOn == domain.WaitExternal && d.SingleRepo() != ""
}

func (c command) releaseScopedWaits(d domain.Dossier, se domain.SideEffect) error {
	if !domain.ValidOID(se.ResultRef) || se.Reason == domain.SideEffectAlreadyPresent {
		return nil
	}
	repos, err := c.tx.Repositories(c.ctx)
	if err != nil {
		return err
	}
	repo, branch, ok := effectBranch(repos, d.RepoTargets, se)
	if !ok {
		return nil
	}
	dossiers, err := c.tx.ActiveDossiers(c.ctx)
	if err != nil {
		return err
	}
	for _, waiting := range dossiers {
		if !waitingScoped(waiting) || waiting.SingleRepo() != repo.ID || waiting.ID == d.ID {
			continue
		}
		if ref, _ := dispatch.ItemBranch(repo, waiting); ref == branch {
			if _, err := c.reconcileDelivery(waiting, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

// scopedWatches asks a node to check the publication branches of its waiting
// deliveries. A report is only usable while the same probe is still pending.
func (c command) scopedWatches(node domain.Node, observed map[domain.ID]string) ([]ScopedWatch, error) {
	dossiers, err := c.tx.ActiveDossiers(c.ctx)
	if err != nil {
		return nil, err
	}
	var watches []ScopedWatch
	floors := make(map[domain.RepoBranch]string)
	for _, d := range dossiers {
		if !waitingScoped(d) || !slices.Contains(node.Repos, d.SingleRepo()) {
			continue
		}
		results, err := dispatch.LatestCommandResults(c.ctx, c.tx, d, nil)
		if err != nil {
			return nil, err
		}
		p := results[domain.ScopedCheckID]
		base, err := dispatch.RedScopedBase(c.ctx, c.tx, p)
		if err != nil {
			return nil, err
		}
		if base == "" {
			continue
		}
		repo, err := c.tx.Repository(c.ctx, d.SingleRepo())
		if err != nil {
			return nil, err
		}
		ref, _ := dispatch.ItemBranch(repo, d)
		target, err := repo.Target(ref)
		if err != nil || ref == "" || target.External() != "" {
			continue
		}
		run, err := c.tx.Run(c.ctx, p.RunID)
		if err != nil {
			return nil, err
		}
		tried, err := dispatch.ScopedRetryTip(c.ctx, c.tx, run)
		if err != nil {
			return nil, err
		}
		if observed != nil {
			if tip := observed[p.ID]; domain.ValidOID(tip) && tip != base && tip != tried {
				if _, err := c.reconcileDeliveryOn(d, nil, tip); err != nil {
					return nil, err
				}
			}
			continue
		}
		branch := domain.RepoBranch{RepoID: repo.ID, Branch: ref}
		floor, found := floors[branch]
		if !found && target.PublishTo == "" {
			landing, err := c.latestScopedLanding(branch, time.Time{})
			if err != nil {
				return nil, err
			}
			floor = landing.ResultRef
			floors[branch] = floor
		}
		watches = append(watches, ScopedWatch{
			ProbeID: p.ID, RepoID: repo.ID, Ref: ref, PublishTo: target.PublishTo, Base: base, Tried: tried, Floor: floor,
		})
	}
	return watches, nil
}
