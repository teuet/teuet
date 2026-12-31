package kernel

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// nodeHoldRetry is the wait for one retry before asking the supervisor.
const nodeHoldRetry = 30 * time.Minute

// releaseNodeHold reruns the latest inconclusive verifier on request, or replaces
// an inconclusive-check question with one fresh verifier after a node build changes.
func (c command) releaseNodeHold(d domain.Dossier, ask *domain.Ask) (domain.Dossier, error) {
	if d.State != domain.DossierDelivered {
		return d, nil
	}
	inconclusive, err := inconclusiveVerifiers(c.ctx, c.tx, d)
	if err != nil {
		return d, err
	}
	if ask != nil {
		_, runID := ask.About()
		if _, ok := inconclusive[domain.ID(runID)]; !ok {
			_, err := c.closeAskWithReason(*ask, domain.AskWithdrawn, nil, nil, false, "", "obsolete")
			if err != nil {
				return d, err
			}
			return c.tx.Dossier(c.ctx, d.ID)
		}
	}
	if len(inconclusive) == 0 {
		return d, nil
	}
	runs, err := c.tx.Runs(c.ctx, &d.ID)
	if err != nil {
		return d, err
	}
	var last *domain.Run
	for _, role := range []domain.RunRole{domain.RunMerge, domain.RunVerifier} {
		finished := finishedChecks(d, runs, role)
		if len(finished) == 0 || checksRunning(runs, d, role) {
			continue
		}
		candidate := &finished[len(finished)-1]
		if _, ok := inconclusive[candidate.ID]; !ok || ask != nil && ask.RootCauseKey != domain.AboutInconclusive.Key(string(candidate.ID)) {
			continue
		}
		if last == nil || !candidate.QueuedAt.Before(last.QueuedAt) {
			last = candidate
		}
	}
	if last == nil {
		return d, nil
	}
	recorded := inconclusive[last.ID]
	if ask != nil {
		changed, err := c.nodeBuildChangedSince(recorded.at)
		if err != nil || !changed {
			return d, err
		}
		if _, err := c.closeAskWithReason(*ask, domain.AskWithdrawn, nil, nil, false, d.ID, "node_build_changed"); err != nil {
			return d, err
		}
	}
	pools, err := c.currentPools()
	if err != nil {
		return d, err
	}
	if _, err := c.tryEnqueue(d, last.Role, &last.ID, domain.RunFromScheduled, pools); err != nil {
		return d, err
	}
	return c.tx.Dossier(c.ctx, d.ID)
}

func (c command) nodeBuildChangedSince(at time.Time) (bool, error) {
	beats, err := c.tx.NodeHeartbeats(c.ctx)
	return slices.ContainsFunc(beats, func(hb domain.NodeHeartbeat) bool {
		return hb.BuildChangedAt != nil && hb.BuildChangedAt.After(at)
	}), err
}

// askAboutInconclusive compares the same check in adjacent verifier rounds. Once
// a held check has had its extra run, any further inconclusive output needs a decision.
func (c command) askAboutInconclusive(d domain.Dossier, key string, latest, previous inconclusiveProbe, retriedHold bool) (bool, error) {
	for _, probe := range latest.checks {
		red, err := dispatch.RedScopedBase(c.ctx, c.tx, probe)
		if err != nil {
			return false, err
		}
		if red != "" {
			continue
		}
		out, err := c.inconclusiveOutput(probe)
		if err != nil {
			return false, err
		}
		if !retriedHold {
			i := slices.IndexFunc(previous.checks, func(p domain.ProbeResult) bool { return p.CheckID == probe.CheckID })
			if i < 0 || out == nil || previous.scoped.ScopedTimeout != nil {
				continue
			}
			red, err := dispatch.RedScopedBase(c.ctx, c.tx, previous.checks[i])
			if err != nil {
				return false, err
			}
			if red != "" {
				continue
			}
			prior, err := c.inconclusiveOutput(previous.checks[i])
			if err != nil {
				return false, err
			}
			if prior == nil || !sameInconclusiveOutput(*out, *prior) {
				continue
			}
		}
		detail := "exit code unavailable"
		if out != nil {
			detail = fmt.Sprintf("exit code %d", out.ExitCode)
			if tail := outputEnd(*out); tail != "" {
				detail += "\n" + tail
			}
		}
		if err := c.revokeRunsWhere(d.ID, "inconclusive_check", func(run domain.Run) bool {
			return run.Role != domain.RunReviewer || run.Kind != domain.KindItem || run.LeasedAt != nil
		}); err != nil {
			return false, err
		}
		question := fmt.Sprintf("Required check %s gave no verdict. Run it again, revise the item's acceptance, or park the item.\n%s", probe.CheckID, detail)
		return true, c.openHoldAsk(d, key, question, domain.RerunCheckOption, "park")
	}
	return false, nil
}

func (c command) inconclusiveOutput(probe domain.ProbeResult) (*checkOutput, error) {
	artifact, err := c.tx.Artifact(c.ctx, probe.EvidenceSHA256)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	body := c.checkBody(artifact)
	if len(body) == 0 {
		return nil, nil
	}
	out, _, _ := readEvidence(body)
	return &out, nil
}

func sameInconclusiveOutput(a, b checkOutput) bool {
	if a.ExitCode != b.ExitCode {
		return false
	}
	if a.Stdout == "" && a.Stderr == "" || b.Stdout == "" && b.Stderr == "" {
		return true
	}
	ignoreDigit := func(r rune) rune {
		if unicode.IsDigit(r) {
			return -1
		}
		return r
	}
	return strings.Map(ignoreDigit, a.Stdout) == strings.Map(ignoreDigit, b.Stdout) &&
		strings.Map(ignoreDigit, a.Stderr) == strings.Map(ignoreDigit, b.Stderr)
}
