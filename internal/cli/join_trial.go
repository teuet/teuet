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

const joinTrialLimit = 2 * time.Minute
const joinTrialCheck = "join-trial-file"

func runJoinTrial(ctx context.Context, home string, profile remoteProfile, runtimes []nodeagent.RuntimeSpec, capabilities []string) (domain.ID, error) {
	target, err := resolveTarget(home, targetOptions{}, domain.PrincipalHuman)
	if err != nil {
		return "", err
	}
	client, err := api.NewClient(target.ClientConfig)
	if err != nil {
		return "", err
	}
	return tryJoinWork(ctx, client, profile, runtimes, capabilities, joinTrialLimit)
}

func tryJoinWork(ctx context.Context, client *api.Client, profile remoteProfile, runtimes []nodeagent.RuntimeSpec, capabilities []string, limit time.Duration) (domain.ID, error) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	token := "join-trial:" + string(domain.SHA256Hex([]byte(profile.NodeID)))
	prior, err := client.ActionResult(ctx, token)
	if err != nil {
		return "", errors.New("could not look up the machine's trial item")
	}
	id := prior.EntityID
	if !prior.Found {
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
		id = item.ID
	}

	last := "no status reported"
	ticker := time.NewTicker(doPoll)
	defer ticker.Stop()
	for {
		view, err := client.DossierView(ctx, id)
		if err == nil {
			last = truncateSkipReason(doProgress(view))
			for _, check := range view.CurrentProbes {
				if check.CheckID == joinTrialCheck && check.IntentRev == view.Dossier.Intent.Rev && check.Result != domain.VerificationPass {
					return id, fmt.Errorf("trial item %s failed its file check (%s)", id, check.Result)
				}
			}
			if view.Dossier.State == domain.DossierConfirmed {
				passed := slices.ContainsFunc(view.CurrentProbes, func(check domain.ProbeResult) bool {
					return check.CheckID == joinTrialCheck && check.IntentRev == view.Dossier.Intent.Rev && check.Result == domain.VerificationPass
				})
				workedHere := slices.ContainsFunc(view.Runs, func(run domain.Run) bool {
					return run.Role == domain.RunWorker && run.NodeID == profile.NodeID
				})
				if passed && workedHere {
					return id, nil
				}
				return id, fmt.Errorf("trial item %s was confirmed without this machine's work and a passing file check", id)
			}
			if domain.TerminalState(view.Dossier.State) || view.Dossier.State == domain.DossierParked {
				return id, fmt.Errorf("trial item %s ended: %s", id, last)
			}
		}
		select {
		case <-ctx.Done():
			return id, fmt.Errorf("trial item %s stopped waiting: %s (%s)", id, ctx.Err(), last)
		case <-ticker.C:
		}
	}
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
