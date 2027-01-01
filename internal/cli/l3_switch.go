package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
)

type l3Options struct {
	kernel.L3SwitchRequest
	newSession string
}

func parseL3Control(action string, args []string) (l3Options, outputMode, error) {
	p := newOperatorOptions("l3 " + action)
	var req l3Options
	if action == "switch" || action == "pause" {
		req.ExpectedEpoch = p.Int64("expected-epoch", -1, "current member epoch")
		req.Mode = domain.L3Paused
	}
	if action == "switch" {
		p.StringVar(&req.Mode, "mode", domain.L3Manual, "manual or hosted")
		p.StringVar(&req.newSession, "new-session", "", "create a private manual session file")
		p.StringVar(&req.Runtime, "runtime", "", "selected runtime, required for a manual session; a hosted one defaults to that of the host")
	}
	if err := p.parse(args); err != nil {
		return req, outputAuto, err
	}
	if req.ExpectedEpoch != nil && *req.ExpectedEpoch < 0 {
		return req, outputAuto, errors.New("--expected-epoch is required")
	}
	if action == "switch" && req.Mode != domain.L3Hosted && (req.Mode != domain.L3Manual || req.Runtime == "") {
		return req, outputAuto, errors.New("switch requires hosted mode, or manual mode and --runtime NAME")
	}
	if (req.Mode == domain.L3Manual) != (req.newSession != "") {
		return req, outputAuto, errors.New("--new-session FILE is required only for manual switch")
	}
	return req, p.outputMode(), nil
}

func l3Control(ctx context.Context, target clientTarget, action string, req l3Options) (opResult, error) {
	client, err := api.NewClient(target.ClientConfig)
	if err != nil {
		return opResult{}, err
	}
	var lease domain.HostedL3Lease
	switch action {
	case "status":
		lease, err = client.L3Status(ctx)
	case "renew":
		if target.L3Session == "" {
			return opResult{}, errors.New("renew requires --l3-session FILE")
		}
		lease, err = client.RenewL3(ctx)
	default:
		if req.newSession != "" {
			req.ProofHash, err = createL3Session(req.newSession, *req.ExpectedEpoch+1)
			if err != nil {
				return opResult{}, err
			}
		}
		lease, err = client.SwitchL3(ctx, req.L3SwitchRequest)
		if err != nil && req.newSession != "" {
			_ = os.Remove(req.newSession)
		}
	}
	if err != nil {
		return opResult{}, err
	}
	text := fmt.Sprintf("member=%s epoch=%d mode=%s runtime=%s node=%s expires=%s\n", lease.MemberID, lease.Epoch, lease.Mode, lease.Runtime, lease.NodeID, lease.ExpiresAt.UTC().Format(time.RFC3339))
	if lease.Problem != "" {
		text += "problem: " + lease.Problem + "\n"
	}
	if lease.Waiting != "" {
		text += lease.Waiting + "\n"
	}
	return opResult{data: lease, text: text}, nil
}

// Never replace a file that another process may still be using.
func createL3Session(path string, epoch int64) (domain.Hash, error) {
	proof, hash, err := api.GenerateToken()
	if err != nil {
		return "", err
	}
	file, err := openPrivate(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
	if err != nil {
		return "", err
	}
	_, err = fmt.Fprintf(file, "%d.%s\n", epoch, proof)
	if err = errors.Join(err, file.Sync(), file.Close()); err != nil {
		_ = os.Remove(path)
		return "", err
	}
	return hash, nil
}
