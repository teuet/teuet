package kernel

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/coord"
	"github.com/teuet/teuet/internal/domain"
)

// When the open findings of closed items in one key result go to L2 (SPEC §5.3).
const (
	findingBatchMin = 10
	findingBatchMax = 20
	findingBatchAge = 24 * time.Hour
)

const findingRef = "finding:"

func (c command) decideFinding(f domain.AuditFinding, action domain.FindingState, reason string) error {
	_, err := c.s.cfg.Audit.DecideFinding(c.ctx, c.tx, c.actor, audit.FindingDecision{FindingID: f.ID, Action: action, Reason: redact(reason)}, c.at)
	return err
}

// answerClaims records what a reviewer found about the open findings of d and returns those that
// hold, for the changes it requests. An approval leaves a finding that holds open.
func (c command) answerClaims(d domain.Dossier, run domain.Run, r ReviewDisposition) (string, error) {
	if len(r.FindingAnswers) == 0 || c.s.cfg.Audit == nil {
		return "", nil
	}
	c.actor = domain.Principal{ID: run.ID, Kind: domain.PrincipalRun}
	findings, err := c.tx.AuditFindings(c.ctx, &d.ID)
	if err != nil {
		return "", err
	}
	var held strings.Builder
	for _, f := range findings {
		decision, reason := answerFor(r.FindingAnswers, f.ID)
		if !f.Claim() || reason == "" {
			continue
		}
		switch {
		case decision == "does_not_hold":
			err = c.decideFinding(f, domain.FindingDismissed, reason)
		case decision == "holds" && r.Decision == domain.DecisionReject:
			fmt.Fprintf(&held, "\nAudit finding that holds: %s. The reviewer: %s", redact(f.Text()), redact(reason))
			err = c.decideFinding(f, domain.FindingActed, reason)
		}
		if err != nil {
			return "", err
		}
	}
	return held.String(), nil
}

func answerFor(answers []domain.CommentAnswer, id domain.ID) (decision, reason string) {
	for _, a := range answers {
		if a.ID == string(id) {
			return a.Decision, strings.TrimSpace(a.Reason)
		}
	}
	return "", ""
}

// answerClosedFindings applies what L2 decided about the findings of a closed item it was woken
// for. What it leaves out, is unsure about or cannot repair goes to the supervisor.
func (c command) answerClosedFindings(d domain.Dossier, run domain.Run, answers []domain.CommentAnswer) error {
	triggers, err := c.tx.WakeTriggers(c.ctx, run.ShardKey, false)
	if err != nil {
		return err
	}
	var repair []domain.AuditFinding
	var reasons []string
	for _, tr := range triggers {
		if tr.Cause != domain.WakeClosedFindings || tr.DossierID != d.ID || tr.ConsumedByRunID == nil || *tr.ConsumedByRunID != run.ID {
			continue
		}
		f, err := c.tx.AuditFinding(c.ctx, wokenFinding(tr))
		if err != nil {
			return err
		}
		if !f.Claim() {
			continue
		}
		decision, reason := answerFor(answers, f.ID)
		switch {
		case decision == "act" && reason != "" && d.State == domain.DossierConfirmed:
			repair, reasons = append(repair, f), append(reasons, reason)
			err = c.decideFinding(f, domain.FindingActed, reason)
		case decision == "dismiss" && reason != "":
			err = c.decideFinding(f, domain.FindingDismissed, reason)
		default:
			err = c.passOn(f, cmp.Or(reason, "L2 gave no answer"))
		}
		if err != nil {
			return err
		}
	}
	if len(repair) == 0 {
		return nil
	}
	c.actor = l0
	return c.repairClosed(d, strings.Join(reasons, "\n"), repair...)
}

// repairClosed reopens a closed item for findings that hold, as a recheck does that judges it wrong.
func (c command) repairClosed(d domain.Dossier, reason string, findings ...domain.AuditFinding) error {
	var evidence []string
	for _, f := range findings {
		evidence = append(append(evidence, findingRef+string(f.ID)), f.EvidenceRefs...)
	}
	_, err := c.reopen(d, redact(reason), evidence, nil)
	return err
}

// passOn leaves a finding to the supervisor.
func (c command) passOn(f domain.AuditFinding, reason string) error {
	c.actor = l0
	return c.decideFinding(f, domain.FindingAcknowledged, reason)
}

// wokenFinding is the finding a closed_findings wake is about: its detail is the finding's text.
func wokenFinding(tr domain.WakeTrigger) domain.ID {
	id, _, _ := strings.Cut(tr.Detail, " ")
	return domain.ID(id)
}

// sweepClosedFindings wakes L2 once for a batch of open findings on the closed items of one key
// result, or passes the batch to the supervisor where L2 cannot take it (SPEC §5.3).
func (c command) sweepClosedFindings() error {
	if c.s.cfg.Audit == nil {
		return nil
	}
	findings, err := c.tx.AuditFindings(c.ctx, nil)
	if err != nil {
		return err
	}
	type claim struct {
		domain.AuditFinding
		item domain.Dossier
	}
	byKR := map[domain.ID][]claim{}
	var krs []domain.ID
	for _, f := range findings {
		if !f.Claim() {
			continue
		}
		d, err := c.tx.Dossier(c.ctx, f.DossierID)
		if err != nil {
			return err
		}
		if domain.TerminalState(d.State) {
			byKR[d.KRID] = append(byKR[d.KRID], claim{f, d})
			krs = append(krs, d.KRID)
		}
	}
	if len(krs) == 0 {
		return nil
	}
	asked, err := c.askedFindings()
	if err != nil {
		return err
	}
	takes, err := c.l2TakesFindings()
	if err != nil {
		return err
	}
	for _, kr := range domain.OrderedIDs(krs) {
		var fresh []claim
		waiting := false
		for _, f := range byKR[kr] {
			pending, was := asked[f.ID]
			if !was {
				fresh = append(fresh, f)
				continue
			}
			able, err := takes(f.item)
			if err != nil {
				return err
			}
			if pending && able {
				waiting = true
				continue
			}
			if pending {
				if err := c.endWakes(f.item, nil); err != nil {
					return err
				}
			}
			if err := c.passOn(f.AuditFinding, "L2 did not decide it"); err != nil {
				return err
			}
		}
		slices.SortFunc(fresh, func(a, b claim) int {
			return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.ID, b.ID))
		})
		if waiting || len(fresh) == 0 || len(fresh) < findingBatchMin && c.at.Before(fresh[0].CreatedAt.Add(findingBatchAge)) {
			continue
		}
		for _, f := range fresh[:min(len(fresh), findingBatchMax)] {
			able, err := takes(f.item)
			if err != nil {
				return err
			}
			if able {
				res, err := c.s.cfg.Coord.NoteTrigger(c.ctx, c.tx, coord.TriggerRequest{
					DossierID: f.DossierID, Cause: domain.WakeClosedFindings, Detail: redact(f.Text()), Now: c.at,
				})
				if err != nil {
					return err
				}
				able = !res.EscalatedToL3
			}
			if !able {
				if err := c.passOn(f.AuditFinding, "L2 does not take it"); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// askedFindings returns the findings L2 was woken for, true while it can still answer.
func (c command) askedFindings() (map[domain.ID]bool, error) {
	triggers, err := c.tx.WakeTriggers(c.ctx, "", false)
	if err != nil {
		return nil, err
	}
	asked := map[domain.ID]bool{}
	for _, tr := range triggers {
		if tr.Cause != domain.WakeClosedFindings {
			continue
		}
		pending := tr.ConsumedByRunID == nil
		if !pending {
			run, err := c.tx.Run(c.ctx, *tr.ConsumedByRunID)
			if err != nil {
				return nil, err
			}
			pending = run.EndedAt == nil
		}
		id := wokenFinding(tr)
		asked[id] = asked[id] || pending
	}
	return asked, nil
}

// l2TakesFindings returns whether L2 can decide the findings of an item: it is on, has a pool, and
// the key result is open.
func (c command) l2TakesFindings() (func(domain.Dossier) (bool, error), error) {
	configured, err := c.coordinatorPoolConfigured()
	if err != nil {
		return nil, err
	}
	switches, err := c.l2Switches()
	if err != nil {
		return nil, err
	}
	return func(d domain.Dossier) (bool, error) {
		if !configured || c.s.cfg.Coord == nil || c.s.cfg.Dispatch == nil || d.KRID == "" {
			return false, nil
		}
		if closed, err := coord.ShardClosed(c.ctx, c.tx, "KR:"+string(d.KRID)); err != nil || closed {
			return false, err
		}
		off, err := c.l2OffFor(d, switches)
		return off == "", err
	}, nil
}
