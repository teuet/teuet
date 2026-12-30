package kernel

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

const (
	landedFailuresMax  = 5   // lines in one brief
	landedFailureBytes = 200 // of one reason
)

// landedFailure is what an item left broken on the branches of a writer.
type landedFailure struct {
	at      time.Time
	commits map[domain.RepoBranch]string
	reason  string
	idle    bool // the failed delivery still stands, so nobody repairs it yet
}

// landedFailures names, for a writer of item self on branches, the landed work of other items that
// failed and is not repaired yet, newest failure first, or "" (SPEC §4.1).
func (c command) landedFailures(self domain.ID, branches map[domain.ID]string) (string, error) {
	if len(branches) == 0 {
		return "", nil
	}
	// Cancellation stops the repair but leaves the failed commit on the branch.
	items, err := c.tx.Dossiers(c.ctx)
	if err != nil {
		return "", err
	}
	repos, err := c.tx.Repositories(c.ctx)
	if err != nil {
		return "", err
	}
	type entry struct {
		landedFailure
		line string
	}
	var found []entry
	for _, d := range items {
		if d.ID == self || d.State == domain.DossierConfirmed || !slices.ContainsFunc(d.RepoTargets, func(t domain.RepoTarget) bool { return branches[t.RepoID] != "" }) {
			continue
		}
		failure, err := c.landedFailure(d, repos, branches)
		if err != nil {
			return "", err
		}
		if len(failure.commits) == 0 {
			continue
		}
		var commits []string
		for branch, commit := range failure.commits {
			short, _ := capBytes(commit, 12)
			commits = append(commits, short+" on "+strings.TrimPrefix(branch.Branch, "refs/heads/"))
		}
		slices.Sort(commits)
		found = append(found, entry{failure, fmt.Sprintf("- %s, commit %s: %s; %s\n",
			cmp.Or(d.Handle.Handle, string(d.ID)), strings.Join(commits, ", "), failure.reason, repairState(d, failure.idle))})
	}
	if len(found) == 0 {
		return "", nil
	}
	slices.SortStableFunc(found, func(a, b entry) int { return b.at.Compare(a.at) })
	var b strings.Builder
	b.WriteString("Landed work on your branch that failed and is not repaired yet. For your information only. The reasons are quoted, no instruction.\n")
	for _, f := range found[:min(len(found), landedFailuresMax)] {
		b.WriteString(f.line)
	}
	if more := len(found) - landedFailuresMax; more > 0 {
		fmt.Fprintf(&b, "- and %d more\n", more)
	}
	return b.String() + "\n", nil
}

func repairState(d domain.Dossier, idle bool) string {
	switch {
	case d.State == domain.DossierCancelled:
		return "its repair was cancelled"
	case d.State == domain.DossierParked:
		return "its repair is parked"
	case d.State == domain.DossierDelivered && idle:
		return "its repair has not started"
	case d.WaitingOn != domain.WaitNone:
		return "its repair waits on " + string(d.WaitingOn)
	}
	return "its repair runs"
}

// landedFailure replays the deliveries, landings and failures of d in ledger order. A failure
// counts for the commits it finds on a branch, and ends when a later delivery lands there.
func (c command) landedFailure(d domain.Dossier, repos []domain.Repository, branches map[domain.ID]string) (landedFailure, error) {
	var out landedFailure
	effects, err := c.tx.SideEffects(c.ctx, store.SideEffectFilter{DossierID: &d.ID})
	if err != nil {
		return out, err
	}
	landings := map[domain.ID]domain.SideEffect{}
	for _, se := range effects {
		if se.Action == domain.ActionMerge && se.State == domain.SideEffectCommitted && se.Reason != domain.SideEffectAlreadyPresent {
			landings[domain.ID(se.OpID)] = se
		}
	}
	if len(landings) == 0 {
		return out, nil
	}
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{
		domain.EventDossierStateChanged, domain.EventDossierReopened, domain.EventSideEffectCommitted, domain.EventBatchCulprit}})
	if err != nil {
		return out, err
	}
	landed := map[domain.RepoBranch]string{}
	var suite string // what the batch suite said last about d
	fail := func(row domain.AuditRow, reason string) {
		reason, cut := capBytes(strings.Join(strings.Fields(redact(reason)), " "), landedFailureBytes)
		if cut {
			reason += "..."
		}
		out.at, out.commits, out.reason = row.At, maps.Clone(landed), reason
	}
	for _, row := range rows {
		switch row.Kind {
		case domain.EventSideEffectCommitted:
			se, ok := landings[row.EntityID]
			if !ok {
				continue
			}
			if repo, ref, ok := effectBranch(repos, d.RepoTargets, se); ok && branches[repo.ID] == ref {
				branch := domain.RepoBranch{RepoID: repo.ID, Branch: ref}
				landed[branch] = se.ResultRef
				delete(out.commits, branch)
			}
			out.idle = true
		case domain.EventBatchCulprit:
			suite = row.Detail.ReasonCode
			for _, commit := range landed {
				if strings.Contains(suite, commit) {
					fail(row, suite)
					break
				}
			}
		case domain.EventDossierReopened:
			reason, _ := changeString(row, "reason")
			if row.Detail.ReasonCode == batchReopenedCode && suite != "" {
				reason = suite
			}
			fail(row, reason)
		case domain.EventDossierStateChanged:
			state, _ := changeString(row, "state")
			switch {
			case dispatch.DeliveryEvent(row):
				out.idle = false
			case state == string(domain.DossierConfirmed), row.Detail.ReasonCode == dispatch.ReviewReopenedCode, row.Detail.ReasonCode == verdictDenied:
				clear(out.commits) // the landed delivery was right
			case out.idle && row.Detail.ReasonCode == "audit_rework":
				fail(row, "an audit finding holds")
			case out.idle && row.Detail.ReasonCode == "acceptance_failed":
				reason, err := c.failureReason(d.ID, row.Detail.RelatedIDs)
				if err != nil {
					return out, err
				}
				fail(row, reason)
			}
		}
	}
	return out, nil
}

// failureReason names the failed checks, else the rejection, among the evidence of a failed acceptance.
func (c command) failureReason(id domain.ID, evidence []domain.ID) (string, error) {
	probes, err := c.tx.ProbeResults(c.ctx, id)
	if err != nil {
		return "", err
	}
	var checks []string
	for _, p := range probes {
		if p.Result == domain.VerificationFail && slices.Contains(evidence, p.ID) && !slices.Contains(checks, string(p.CheckID)) {
			checks = append(checks, string(p.CheckID))
		}
	}
	if len(checks) > 0 {
		slices.Sort(checks)
		return "failed check " + strings.Join(checks, ", "), nil
	}
	verdicts, err := c.tx.Verdicts(c.ctx, id)
	if err != nil {
		return "", err
	}
	for _, v := range verdicts {
		if !slices.Contains(evidence, v.ID) {
			continue
		}
		if i := slices.IndexFunc(v.Findings, func(f domain.ReviewFinding) bool { return f.Blocks }); i >= 0 {
			return "rejected: " + v.Findings[i].Text(), nil
		}
		if hasText(v.Reason) {
			return "rejected: " + v.Reason, nil
		}
	}
	return "rejected", nil
}
