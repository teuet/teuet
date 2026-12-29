package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/nodeagent"
)

const joinTrialLimit = 5 * time.Minute
const joinTrialCheck = "join-trial-file"

var errJoinTrialRunning = errors.New("trial is still running")

func runJoinTrial(ctx context.Context, home string, profile remoteProfile, runtimes []nodeagent.RuntimeSpec, capabilities []string, progress func(string)) (domain.ID, error) {
	target, err := resolveTarget(home, targetOptions{}, domain.PrincipalHuman)
	if err != nil {
		return "", err
	}
	client, err := api.NewClient(target.ClientConfig)
	if err != nil {
		return "", err
	}
	return tryJoinWork(ctx, client, profile, runtimes, capabilities, joinTrialLimit, progress)
}

func tryJoinWork(ctx context.Context, client *api.Client, profile remoteProfile, runtimes []nodeagent.RuntimeSpec, capabilities []string, limit time.Duration, progress func(string)) (domain.ID, error) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	// Each ended trial names its one successor, even if the creation reply was lost.
	key := profile.NodeID
	for {
		token := "join-trial:" + string(domain.SHA256Hex([]byte(key)))
		prior, err := client.ActionResult(ctx, token)
		if err != nil {
			return "", errors.New("could not look up the machine's trial item")
		}
		id := prior.EntityID
		if !prior.Found {
			id, err = createJoinTrial(ctx, client, profile, runtimes, capabilities, token, limit)
			if err != nil {
				return "", err
			}
		}
		retry, err := followJoinTrial(ctx, client, profile.NodeID, id, prior.Found, progress)
		if !retry {
			return id, err
		}
		key = id
	}
}

func createJoinTrial(ctx context.Context, client *api.Client, profile remoteProfile, runtimes []nodeagent.RuntimeSpec, capabilities []string, token string, limit time.Duration) (domain.ID, error) {
	routing := []string{"machine:" + string(profile.NodeID)}
	if slices.Contains(capabilities, domain.WindowsCapability) {
		routing = append(routing, domain.WindowsCapability)
	}
	if model := cheapestJoinModel(runtimes); model != "" {
		routing = append(routing, model)
	}
	item, err := client.CreateDossier(ctx, domain.DossierDraft{
		ActionToken: token, Owner: profile.MemberID, RepoTargets: []domain.RepoTarget{},
		ComplexityTier: new(domain.ComplexityS), MinModelTier: new(domain.TierLow),
		RequiredCapabilities: routing, Budget: domain.Budget{WallCap: &limit},
		Intent: domain.IntentDraft{
			Goal: "In the provided output directory, write result.txt containing the single line ready.",
			Acceptance: []domain.Check{{ID: joinTrialCheck, Kind: domain.CheckProbe, Required: true,
				Spec: "grep -qx ready result.txt"}},
		},
	})
	if err != nil {
		return "", fmt.Errorf("could not confirm creation of the trial item: %s", truncateSkipReason(err.Error()))
	}
	return item.ID, nil
}

// Only a failure already visible on the first read allows this join to file a successor.
func followJoinTrial(ctx context.Context, client *api.Client, node, id domain.ID, existing bool, progress func(string)) (bool, error) {
	var last string
	ticker := time.NewTicker(doPoll)
	defer ticker.Stop()
	for {
		view, err := client.DossierView(ctx, id)
		if err == nil {
			done, err := joinTrialResult(view, node)
			if existing && last == "" && err != nil {
				return true, nil
			}
			if line := truncateSkipReason(doProgress(view)); line != last {
				progress(line)
				last = line
			}
			if done {
				return false, err
			}
		}
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) && last != "" {
				return false, errJoinTrialRunning
			}
			return false, fmt.Errorf("trial item %s stopped waiting: %w", id, ctx.Err())
		case <-ticker.C:
		}
	}
}

func joinTrialResult(view domain.DossierView, node domain.ID) (bool, error) {
	d := view.Dossier
	// CurrentProbes contains only checks on the current delivery and intent.
	for _, check := range view.CurrentProbes {
		if check.CheckID != joinTrialCheck || check.IntentRev != d.Intent.Rev || d.Delivery == nil ||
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

func cheapestJoinModel(runtimes []nodeagent.RuntimeSpec) string {
	type candidate struct {
		name string
		cost *float64
		tier domain.ModelTier
	}
	var models []candidate
	for _, runtime := range runtimes {
		for _, cap := range runtime.ModelCapabilities {
			if len(cap.Tags) == 1 && strings.EqualFold(cap.Tags[0], "rebase") {
				continue
			}
			model := runtime.Name + "/" + cap.Name
			if len(cap.Efforts) == 0 {
				models = append(models, candidate{model, cap.Cost, cmp.Or(cap.Tier, domain.TierMid)})
				continue
			}
			for _, effort := range cap.Efforts {
				tier, cost := cap.EffortTierCost(effort)
				models = append(models, candidate{model, cost, tier})
			}
		}
		for _, model := range runtime.Models {
			name := runtime.Name + "/" + model
			if !slices.ContainsFunc(models, func(c candidate) bool { return c.name == name }) {
				models = append(models, candidate{name, nil, domain.TierMid})
			}
		}
	}
	if len(models) == 0 {
		return ""
	}
	tiers := domain.RoutingTiers()
	priced := !slices.ContainsFunc(models, func(c candidate) bool { return c.cost == nil })
	return slices.MinFunc(models, func(a, b candidate) int {
		if priced {
			return cmp.Compare(*a.cost, *b.cost)
		}
		return cmp.Compare(slices.Index(tiers[:], a.tier), slices.Index(tiers[:], b.tier))
	}).name
}
