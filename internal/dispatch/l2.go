package dispatch

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// coordinatorOffers are the decisions that an item or its history can rule out. A coordinator
// brief names each with the items it is possible for.
var coordinatorOffers = []struct {
	action domain.CoordinatorAction
	text   string
}{
	{domain.CoordPatch, "rework with the brief as the approach."},
	{domain.CoordRedesign, "rework with the brief as another approach."},
	{domain.CoordStop, "park the item."},
	{domain.CoordSay, "add the brief as a line to the running worker."},
	{domain.CoordRestart, "end the worker run and start it again."},
	{domain.CoordRoute, "move the item to another runtime (runtime or runtime/model) or tier it allows."},
	{domain.CoordOrder, "wait for the items in after, a list that replaces the present one; at_merge holds only the merge."},
	{domain.CoordLimit, "cap the worker runs of the key result at limit."},
	{domain.CoordCloseAsRight, "close the item unchanged when evidence (a non-empty list of artifact, run, check, commit, or file:line references) proves the prior result was already right."},
}

// RefuseL2 returns why no decision action of the coordinator run is possible for d now, or "" with
// the running worker that say and restart act on (SPEC §4.2). Both the kernel and the coordinator
// brief use this one rule; what depends on the content of a decision only the kernel checks.
func RefuseL2(ctx context.Context, r store.Reader, objects cas.Store, d domain.Dossier, action domain.CoordinatorAction, run domain.ID) (*domain.Run, string, error) {
	rework := action.In(domain.CoordPatch, domain.CoordRedesign, domain.CoordStop)
	switch {
	case action == domain.CoordCloseAsRight:
		_, refusal, err := CanCloseAsRight(ctx, r, objects, d)
		return nil, refusal, err
	case domain.TerminalState(d.State), !rework && d.State != domain.DossierOpen && d.State != domain.DossierRunning:
		return nil, fmt.Sprintf("the item is %s", d.State), nil
	case action.In(domain.CoordSay, domain.CoordRestart):
		runs, err := r.Runs(ctx, &d.ID)
		if err != nil {
			return nil, "", err
		}
		for i, run := range runs {
			if itemWorker(run) && run.IntentRev == d.Intent.Rev && run.LeaseEpoch > 0 && run.EndedAt == nil {
				return &runs[i], "", nil
			}
		}
		return nil, "no worker is running", nil
	case action.In(domain.CoordOrder, domain.CoordLimit) && d.KRID == "":
		return nil, "the item has no key result", nil
	}
	if refusal, err := overruled(ctx, r, d, action, run); refusal != "" || err != nil {
		return nil, refusal, err
	}
	held := d.Order
	switch action {
	case domain.CoordOrder:
	case domain.CoordLimit:
		limits, err := r.RunLimits(ctx)
		if err != nil {
			return nil, "", err
		}
		i := slices.IndexFunc(limits, func(l domain.RunLimit) bool { return l.Scope == d.KRID })
		if i < 0 {
			return nil, "", nil
		}
		held = &limits[i].Setting
	default:
		return nil, "", nil
	}
	refusal, err := RefuseSetting(ctx, r, held, domain.Principal{ID: run, Kind: domain.PrincipalRun})
	return nil, refusal, err
}

// RefuseSetting returns why actor may not replace held, or "".
func RefuseSetting(ctx context.Context, r store.Reader, held *domain.Setting, actor domain.Principal) (string, error) {
	if held == nil {
		return "", nil
	}
	byMember, err := store.ByMember(ctx, r)
	if err != nil {
		return "", err
	}
	author := *held
	author.By = byMember(held.By)
	if author.Yields(actor) {
		return "", nil
	}
	return fmt.Sprintf("%s set this at %s and it stays: %s", author.By, held.At.Format(time.RFC3339), cmp.Or(held.Reason, "no reason given")), nil
}

// overruled returns who had the last word in this goal revision on what action changes, if that is
// a person, or the supervisor after a decision of L2. What run itself did does not count.
func overruled(ctx context.Context, r store.Reader, d domain.Dossier, action domain.CoordinatorAction, run domain.ID) (string, error) {
	filter := store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventL2Decision, domain.EventDossierSteered}}
	decision := func(scope domain.SteerScope, own ...domain.CoordinatorAction) func(domain.AuditRow) bool {
		return func(row domain.AuditRow) bool {
			if row.Kind == domain.EventL2Decision {
				return domain.CoordinatorAction(row.Detail.ReasonCode).In(own...)
			}
			return row.Detail.ReasonCode == string(scope)
		}
	}
	changes := func(field string) func(domain.AuditRow) bool {
		return func(row domain.AuditRow) bool {
			return slices.ContainsFunc(row.Detail.Changes, func(change domain.FieldChange) bool { return change.Field == field })
		}
	}
	var points []func(domain.AuditRow) bool
	switch action {
	case domain.CoordPatch, domain.CoordRedesign:
		points = append(points, decision(domain.SteerApproach, domain.CoordPatch, domain.CoordRedesign))
	case domain.CoordStop:
		points = append(points, decision(domain.SteerReactivate, domain.CoordStop))
	case domain.CoordRoute:
		filter.Kinds = []domain.EventKind{domain.EventDossierSteered, domain.EventIntentRevised}
		points = append(points, changes("required_capabilities"), changes("min_model_tier"))
	case domain.CoordLimit:
		filter = store.AuditFilter{EntityID: &d.KRID, Kinds: []domain.EventKind{domain.EventLimitSet}}
		points = append(points, func(domain.AuditRow) bool { return true })
	default:
		return "", nil
	}
	revisions, err := r.Audit(ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventIntentRevised}})
	if err != nil {
		return "", err
	}
	var since time.Time
	if len(revisions) > 0 {
		since = revisions[len(revisions)-1].At
	}
	rows, err := r.Audit(ctx, filter)
	if err != nil {
		return "", err
	}
	for _, about := range points {
		decided := false
		for _, row := range rows {
			if !about(row) || slices.Contains(row.Detail.RelatedIDs, run) {
				continue
			}
			switch row.Actor.Kind {
			case domain.PrincipalRun:
				decided = true
			case domain.PrincipalHuman, domain.PrincipalL3:
				if !row.At.Before(since) && (decided || row.Actor.Kind == domain.PrincipalHuman) {
					return fmt.Sprintf("%s decided this at %s for the present goal", row.Actor, row.At.Format(time.RFC3339)), nil
				}
			}
		}
	}
	return "", nil
}
