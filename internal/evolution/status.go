package evolution

import (
	"context"
	"fmt"
	"strings"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/store"
)

// WithTrackStatus projects the next action for each track from the same L0 snapshot as the view.
func WithTrackStatus(ctx context.Context, r store.Reader, view domain.EvolutionView) (domain.EvolutionView, error) {
	router := "Waiting for the router seed."
	switch {
	case view.ActiveRouter == nil:
	case !view.LearnedRouting:
		router = "Recording only; using static order. Switch on with `teuet autonomy set --learned-routing on`."
	case view.ColdStartUntil != nil:
		router = fmt.Sprintf("Learning in shadow until %s. L0 then publishes the accumulated learning automatically.", view.ColdStartUntil.Format("2006-01-02 15:04 UTC"))
	default:
		ready, minimum, err := genome.RouterReadiness(*view.ActiveRouter)
		if err != nil {
			return domain.EvolutionView{}, err
		}
		router = fmt.Sprintf("L0 applies bounded updates automatically. %d buckets have reached the %d-run threshold for bandit routing. Other buckets use static routing.", ready, minimum)
	}

	policy := policyTrackStatus(view)
	if policy == "" {
		policy = fmt.Sprintf("Waiting for recurring evidence and an eligible %s-tier proposer.", domain.BaseTier(nil, domain.RunProposer, false))
		runs, err := r.Runs(ctx, nil)
		if err != nil {
			return domain.EvolutionView{}, err
		}
		for _, run := range runs {
			if run.Role == domain.RunProposer && run.EndedAt == nil {
				policy = "A proposer is queued. Next the runtime evaluates the recurring evidence."
				if run.LeaseEpoch > 0 {
					policy = "A proposer is evaluating recurring evidence. Next it can submit a draft for replay."
				}
				break
			}
		}
	}
	view.TrackStatus = map[domain.GenomeTrack]string{domain.TrackRouterState: router, domain.TrackPolicyPack: policy}
	return view, nil
}

func policyTrackStatus(view domain.EvolutionView) string {
	for _, stage := range []domain.ProposalState{domain.ProposalAwaitingApproval, domain.ProposalDraft} {
		for _, p := range view.Proposals {
			if p.State != stage || !view.AsOf.Before(p.ExpiresAt) {
				continue
			}
			next := "Waiting for a comparison slot or human approval."
			if stage == domain.ProposalAwaitingApproval {
				next = "Awaiting human approval."
			}
			return strings.Join(strings.Fields(p.Title), " ") + " — " + next
		}
	}
	return ""
}
