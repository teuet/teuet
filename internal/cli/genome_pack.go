package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/evolution"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/kernel"
)

func parseGenomePack(args []string) (func(context.Context, commandClient) (opResult, error), outputMode, error) {
	p := newOperatorOptions("genome " + args[0])
	var track, out *string
	var version **int64
	exporting := args[0] == "export"
	if exporting {
		track = p.text("track", "genome track (policy_pack)")
		version = optional(p, "ver", "version to export (defaults to the active version)", positiveInt64)
		out = p.text("out", "archive output file")
	} else {
		p.maxPositional, p.positionalUsage = 1, "FILE"
	}
	if err := p.parse(args[1:]); err != nil {
		return nil, outputAuto, err
	}
	if exporting {
		if *track != string(domain.TrackPolicyPack) {
			return nil, outputAuto, errors.New("--track must be policy_pack")
		}
		return func(ctx context.Context, client commandClient) (opResult, error) {
			return exportGenomePack(ctx, client, *version, *out)
		}, p.outputMode(), nil
	}
	if len(p.positionals) != 1 {
		return nil, outputAuto, errors.New("genome import requires an archive FILE")
	}
	return func(ctx context.Context, client commandClient) (opResult, error) {
		return importGenomePack(ctx, client, p.positionals[0])
	}, p.outputMode(), nil
}

func exportGenomePack(ctx context.Context, client commandClient, version *int64, file string) (opResult, error) {
	view, err := client.EvolutionView(ctx)
	if err != nil {
		return opResult{}, err
	}
	pack := view.ActivePolicy
	if version != nil {
		i := slices.IndexFunc(view.PolicyVersions, func(v domain.GenomeVersion) bool { return v.Version == *version })
		if i < 0 {
			return opResult{}, fmt.Errorf("policy_pack version %d was not found", *version)
		}
		pack = &view.PolicyVersions[i]
	}
	if pack == nil {
		return opResult{}, errors.New("there is no active policy_pack to export")
	}
	data, err := genome.ExportPolicyPack(*pack)
	if err != nil {
		return opResult{}, err
	}
	if err := writeAtomicFile(file, append(data, '\n'), false); err != nil {
		return opResult{}, err
	}
	return summary(struct {
		Version int64       `json:"ver"`
		SHA256  domain.Hash `json:"sha256"`
		File    string      `json:"file"`
	}{pack.Version, pack.SHA256, file}, "Exported policy_pack v%d to %s", pack.Version, file), nil
}

func importGenomePack(ctx context.Context, client commandClient, file string) (opResult, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return opResult{}, err
	}
	if _, err := genome.DecodePolicyPackArchive(data); err != nil {
		return opResult{}, err
	}
	proposal, err := client.SubmitProposal(ctx, kernel.SubmitProposalRequest{
		Draft: evolution.ProposalDraft{PolicyPackArchive: data},
	})
	if err != nil {
		if errors.Is(err, kernel.ErrForbidden) {
			return opResult{}, fmt.Errorf("use a person or supervisor credential to import a policy pack: %w", err)
		}
		return opResult{}, err
	}
	if proposal.ID == "" {
		const message = "Policy pack already matches the active version."
		return summary(map[string]string{"message": message}, "%s", message), nil
	}
	if proposal.DecisionReason == domain.ManualVerifierImport {
		return summary(proposal, "Applied verifier scripts from policy_pack proposal %s", shortID(proposal.ID)), nil
	}
	return summary(proposal, "Created policy_pack proposal %s (%s)", shortID(proposal.ID), proposal.State), nil
}
