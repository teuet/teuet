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
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/nodeagent"
)

const joinTrialLimit = 5 * time.Minute

var errJoinTrialRunning = errors.New("trial is still running")

func runJoinTrial(ctx context.Context, home string, profile remoteProfile, runtimes []nodeagent.RuntimeSpec, progress func(string)) (domain.ID, error) {
	target, err := resolveTarget(home, targetOptions{}, domain.PrincipalHuman)
	if err != nil {
		return "", err
	}
	client, err := api.NewClient(target.ClientConfig)
	if err != nil {
		return "", err
	}
	return tryJoinWork(ctx, client, profile, runtimes, joinTrialLimit, progress)
}

func tryJoinWork(ctx context.Context, client *api.Client, profile remoteProfile, runtimes []nodeagent.RuntimeSpec, limit time.Duration, progress func(string)) (domain.ID, error) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	id, err := client.JoinTrial(ctx, kernel.JoinTrialRequest{NodeID: profile.NodeID, Model: cheapestJoinModel(runtimes)})
	if err != nil {
		return "", fmt.Errorf("could not confirm creation of the trial item: %s", truncateSkipReason(err.Error()))
	}
	return id, followJoinTrial(ctx, client, profile.NodeID, id, progress)
}

func followJoinTrial(ctx context.Context, client *api.Client, node, id domain.ID, progress func(string)) error {
	var last string
	ticker := time.NewTicker(doPoll)
	defer ticker.Stop()
	for {
		view, err := client.DossierView(ctx, id)
		if err == nil {
			done, err := kernel.JoinTrialResult(view, node)
			if line := truncateSkipReason(doProgress(view)); line != last {
				progress(line)
				last = line
			}
			if done {
				return err
			}
		}
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) && last != "" {
				return errJoinTrialRunning
			}
			return fmt.Errorf("trial item %s stopped waiting: %w", id, ctx.Err())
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
