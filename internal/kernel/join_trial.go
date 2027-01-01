package kernel

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

const JoinTrialCheck = "join-trial-file"

const joinTrialGoal = "In the provided output directory, write result.txt containing the single line ready."

var joinTrialFile = domain.Check{ID: JoinTrialCheck, Kind: domain.CheckProbe, Required: true, Spec: "grep -qx ready result.txt"}

func isJoinTrial(d domain.Dossier) bool {
	return len(d.RepoTargets) == 0 && d.Intent.Goal == joinTrialGoal && slices.Contains(d.Intent.Acceptance, joinTrialFile)
}

type JoinTrialRequest struct {
	NodeID domain.ID
	Model  string
}

// JoinTrial files only the fixed readiness check for the person's own machine.
// Each failed trial names its one successor, even after a lost reply.
func (s *service) JoinTrial(ctx context.Context, actor domain.Principal, req JoinTrialRequest) (domain.ID, error) {
	return write(ctx, s, actor, func(c command) (domain.ID, error) {
		if err := c.authorizePlan(true); err != nil {
			return "", err
		}
		node, err := c.tx.Node(ctx, req.NodeID)
		if err != nil {
			return "", err
		}
		if node.Owner != actor.ID {
			return "", ErrForbidden
		}
		if err := c.requireActiveNode(node.ID); err != nil {
			return "", err
		}
		key := node.ID
		for {
			token := "join-trial:" + string(domain.SHA256Hex([]byte(key)))
			row, err := c.tx.ActionEntry(ctx, actor, token)
			if errors.Is(err, store.ErrNotFound) {
				return c.createJoinTrial(node, req.Model, token)
			}
			if err != nil {
				return "", err
			}
			if row.Kind != domain.EventDossierCreated {
				return "", store.ErrConflict
			}
			d, err := c.tx.Dossier(ctx, row.EntityID)
			if err != nil {
				return "", err
			}
			if d.Owner != actor.ID || !isJoinTrial(d) || !slices.Contains(d.RequiredCapabilities, "machine:"+string(node.ID)) {
				return "", store.ErrConflict
			}
			view, err := c.trialEvidence(d)
			if err != nil {
				return "", err
			}
			if _, failure := JoinTrialResult(view, node.ID); failure == nil {
				return d.ID, nil
			}
			key = d.ID
		}
	})
}

func (c command) trialEvidence(d domain.Dossier) (domain.DossierView, error) {
	view := domain.DossierView{Dossier: d}
	if d.Delivery == nil {
		return view, nil
	}
	probes, err := c.tx.ProbeResults(c.ctx, d.ID)
	if err != nil {
		return view, err
	}
	view.CurrentProbes, err = currentProbes(c.ctx, c.tx, d, probes, nil)
	if err != nil {
		return view, err
	}
	view.ArtifactLinks, err = c.tx.ArtifactLinks(c.ctx, d.ID)
	if err != nil {
		return view, err
	}
	view.Runs, err = c.tx.Runs(c.ctx, &d.ID)
	return view, err
}

// JoinTrialResult checks the current delivery and the worker that produced it.
func JoinTrialResult(view domain.DossierView, node domain.ID) (bool, error) {
	d := view.Dossier
	// CurrentProbes contains only checks on the current delivery and intent.
	for _, check := range view.CurrentProbes {
		if check.CheckID != JoinTrialCheck || check.IntentRev != d.Intent.Rev || d.Delivery == nil ||
			check.DeliverySHA256 != d.Delivery.ArtifactSHA256 {
			continue
		}
		if check.Result != domain.VerificationPass {
			return true, fmt.Errorf("trial item %s failed its file check (%s)", d.ID, check.Result)
		}
		for _, link := range view.ArtifactLinks {
			if link.ArtifactSHA256 != check.DeliverySHA256 || link.IntentRev != check.IntentRev || link.RunID == nil {
				continue
			}
			if slices.ContainsFunc(view.Runs, func(run domain.Run) bool {
				return run.ID == *link.RunID && run.Role == domain.RunWorker && run.NodeID == node &&
					run.Outcome != nil && *run.Outcome == domain.RunSucceeded
			}) {
				return true, nil
			}
		}
	}
	if domain.TerminalState(d.State) || d.State == domain.DossierParked {
		return true, fmt.Errorf("trial item %s ended without a passing delivery from this machine (%s)", d.ID, d.State)
	}
	return false, nil
}

func (c command) createJoinTrial(node domain.Node, model string, token string) (domain.ID, error) {
	routing := []string{"machine:" + string(node.ID)}
	if slices.Contains(node.Capabilities, domain.WindowsCapability) {
		routing = append(routing, domain.WindowsCapability)
	}
	if model != "" {
		entries, err := domain.RoutingEntries([]string{model})
		if err != nil || entries[0].Model == "" || entries[0].Prefer || entries[0].Not || !slices.Contains(node.Runtimes, entries[0].Runtime) {
			return "", invalid("the trial model must name a runtime on this machine and its model")
		}
		routing = append(routing, entries[0].String())
	}
	draft := domain.DossierDraft{
		Owner: node.Owner, RepoTargets: []domain.RepoTarget{},
		ComplexityTier: new(domain.ComplexityS), MinModelTier: new(domain.TierLow),
		RequiredCapabilities: routing, Budget: domain.Budget{WallCap: new(5 * time.Minute)},
		Intent: domain.IntentDraft{Goal: joinTrialGoal, Acceptance: []domain.Check{joinTrialFile}},
	}
	mark, err := actionMark(token, draft)
	if err != nil {
		return "", err
	}
	d, err := c.createDossierMarked(draft, mark)
	return d.ID, err
}
