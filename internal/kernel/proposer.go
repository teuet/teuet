package kernel

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/evolution"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/store"
)

const (
	repeatsBeforeProposer = 2 // times a rule was not followed before a proposer looks for more than words
	earlierRunsShown      = 5
)

// proposerCause is what earlier proposer runs of one cause saw and concluded.
type proposerCause struct {
	runs []domain.Run
	seen map[string]bool
	live bool
}

func (c command) sweepProposerTriggers() error {
	runs, err := c.tx.Runs(c.ctx, nil)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(runs, func(r domain.Run) bool { return r.Role == domain.RunProposer && r.EndedAt == nil }) {
		return nil
	}
	if last := c.s.proposerCheck.Load(); last != 0 && c.at.Sub(time.Unix(0, last)) < c.s.cfg.ProposerCheckInterval && !c.at.Before(time.Unix(0, last)) {
		return nil
	}
	c.s.proposerCheck.Store(c.at.UnixNano())
	repeated, err := c.repeatedRuleTriggers()
	if err != nil {
		return err
	}
	signals, err := c.s.cfg.Evolution.CheckProposerTriggers(c.ctx, c.tx, c.at)
	if err != nil {
		return err
	}
	return c.startProposer(append(repeated, signals...))
}

// startProposer queues one run for the first trigger with evidence that no earlier run of the same
// cause has seen, however that run ended (SPEC §6.3).
func (c command) startProposer(triggers []evolution.ProposerTrigger) error {
	if len(triggers) == 0 {
		return nil
	}
	causes, err := c.proposerCauses()
	if err != nil {
		return err
	}
	proposals, err := c.tx.Proposals(c.ctx, nil)
	if err != nil {
		return err
	}
	_, pack, err := genome.ReadPolicyPack(c.ctx, c.tx, "")
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	changes := proposalChanges(pack)
	for _, tr := range triggers {
		cause := causes[tr.Cause()]
		undecided := slices.ContainsFunc(proposals, func(p domain.Proposal) bool {
			open := p.State == domain.ProposalDraft || p.State == domain.ProposalAwaitingApproval || changes[p.ID] == domain.RuleComparing
			return open && tr.MatchesProposal(p)
		})
		if cause.live || undecided || !slices.ContainsFunc(tr.Cluster.EvidenceRefs, func(ref string) bool { return !cause.seen[ref] }) {
			continue
		}
		earlier, err := c.earlierConclusions(cause.runs, proposals, changes)
		if err != nil {
			return err
		}
		pools, err := c.currentPools()
		if err != nil {
			return err
		}
		c.actor = l0
		_, err = c.enqueueRun(nil, dispatch.EnqueueRequest{
			Role: domain.RunProposer, Provenance: domain.RunFromScheduled, Pools: pools, Now: c.at,
			TriggerKind:   "signal_cluster",
			Trigger:       &dispatch.TriggerEvidence{Cause: tr.Cause(), Refs: tr.Cluster.EvidenceRefs},
			BriefOverride: tr.Brief + earlier,
		})
		return err
	}
	return nil
}

// proposerCauses groups the proposer runs by their recorded cause, oldest first.
func (c command) proposerCauses() (map[string]proposerCause, error) {
	runs, err := c.tx.Runs(c.ctx, nil)
	if err != nil {
		return nil, err
	}
	proposers := map[domain.ID]domain.Run{}
	filter := store.AuditFilter{Kinds: []domain.EventKind{domain.EventRunQueued}}
	for _, run := range runs {
		if run.Role == domain.RunProposer {
			proposers[run.ID] = run
			filter.EntityIDs = append(filter.EntityIDs, run.ID)
			filter.At = append(filter.At, run.QueuedAt.UnixMicro())
		}
	}
	if len(proposers) == 0 {
		return nil, nil
	}
	rows, err := c.tx.Audit(c.ctx, filter)
	if err != nil {
		return nil, err
	}
	out := map[string]proposerCause{}
	for _, row := range rows {
		at := slices.IndexFunc(row.Detail.Changes, func(ch domain.FieldChange) bool { return ch.Field == dispatch.TriggerField })
		if at < 0 {
			continue
		}
		run, ok := proposers[row.EntityID]
		if !ok {
			continue
		}
		var saw dispatch.TriggerEvidence
		if err := json.Unmarshal(row.Detail.Changes[at].After, &saw); err != nil {
			return nil, err
		}
		cause := out[saw.Cause]
		if cause.seen == nil {
			cause.seen = map[string]bool{}
		}
		for _, ref := range saw.Refs {
			cause.seen[ref] = true
		}
		cause.runs = append(cause.runs, run)
		cause.live = cause.live || run.EndedAt == nil
		out[saw.Cause] = cause
	}
	return out, nil
}

// earlierConclusions tells a new run what the latest runs of its cause concluded.
func (c command) earlierConclusions(runs []domain.Run, proposals []domain.Proposal, changes map[domain.ID]domain.RuleState) (string, error) {
	if len(runs) == 0 {
		return "", nil
	}
	runs = runs[max(0, len(runs)-earlierRunsShown):]
	rows, err := c.runReceipts(runs)
	if err != nil {
		return "", err
	}
	receipts := runStopReasons(rows)
	var b strings.Builder
	b.WriteString("\nEarlier runs for the same cause, oldest first. Do not propose again what did not help or was refused:\n")
	for _, run := range runs {
		end := "ended without a result"
		if run.Outcome != nil && *run.Outcome == domain.RunSucceeded {
			end = "found no change justified"
		} else if message := receipts[run.ID].message; message != "" {
			end = "failed: " + reasonText(message)
		}
		for _, p := range proposals {
			if p.ProposerRunID != nil && *p.ProposerRunID == run.ID {
				state, reason := string(p.State), p.DecisionReason
				if _, present := changes[p.ID]; p.State == domain.ProposalPromoted && !present && p.PromotedGenomeVer != nil {
					removed, err := c.removalReason(p)
					if err != nil {
						return "", err
					}
					if removed != "" {
						state, reason = "removed", removed
					}
				}
				end = fmt.Sprintf("proposed %q on rung %d, now %s", p.Title, p.LadderRung, state)
				if reason != "" {
					end += " (" + reasonText(reason) + ")"
				}
			}
		}
		fmt.Fprintf(&b, "- %s: %s\n", run.QueuedAt.UTC().Format(time.DateOnly), end)
	}
	return b.String(), nil
}

// A proposal is still under comparison while any of its changes is comparing.
func proposalChanges(pack domain.PolicyPackPayload) map[domain.ID]domain.RuleState {
	changes := map[domain.ID]domain.RuleState{}
	for _, row := range ruleSummaries(pack) {
		if id := row.Rule.SourceProposalID; id != nil && changes[*id] != domain.RuleComparing {
			changes[*id] = row.Rule.State
		}
	}
	for _, script := range pack.VerifierScripts {
		if id := script.SourceProposalID; id != nil && changes[*id] == "" {
			changes[*id] = domain.RuleActive
		}
	}
	return changes
}

// Find the last version that took the proposal out of the pack, including a rollback.
// Source IDs also cover changes whose IDs were assigned at promotion.
func (c command) removalReason(p domain.Proposal) (string, error) {
	d := p.Diff
	if len(d.AddGlobalRules)+len(d.AddAntiPatterns)+len(d.UpsertLenses)+len(d.AddVerifierScripts) == 0 {
		return "", nil
	}
	versions, err := c.tx.GenomeVersions(c.ctx, domain.TrackPolicyPack)
	if err != nil {
		return "", err
	}
	var removed domain.GenomeVersion
	for i := len(versions) - 1; i >= 0; i-- {
		v := versions[i]
		if v.Version < *p.PromotedGenomeVer {
			break
		}
		var pack domain.PolicyPackPayload
		if err := json.Unmarshal([]byte(v.PayloadJSON), &pack); err != nil {
			return "", err
		}
		if _, present := proposalChanges(pack)[p.ID]; present && removed.Version != 0 {
			var diff domain.PolicyDiff
			if err := json.Unmarshal([]byte(removed.DiffJSON), &diff); err != nil {
				return "", err
			}
			return diff.Reason, nil
		}
		removed = v
	}
	return "", nil
}

// answeredRule returns the rule a proposer run was started for, or nil for another cause.
func (c command) answeredRule(run domain.ID) (*domain.ID, error) {
	causes, err := c.proposerCauses()
	for name, cause := range causes {
		if id, ok := strings.CutPrefix(name, evolution.ProposerTrigger{Cluster: evolution.SignalCluster{Kind: evolution.SignalRuleRepeated}}.Cause()); ok &&
			slices.ContainsFunc(cause.runs, func(r domain.Run) bool { return r.ID == run }) {
			return new(domain.ID(id)), nil
		}
	}
	return nil, err
}

// repeatedRuleTriggers returns a trigger for each rule that was not followed for the second time or
// more. Its brief holds the rule, the words of the person, the items and what was done there.
func (c command) repeatedRuleTriggers() ([]evolution.ProposerTrigger, error) {
	_, pack, err := genome.ReadPolicyPack(c.ctx, c.tx, "")
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			err = nil
		}
		return nil, err
	}
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventRuleRepeated}})
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	var out []evolution.ProposerTrigger
	for _, row := range ruleSummaries(pack) {
		rule := row.Rule
		tr := evolution.ProposerTrigger{RuleID: &rule.ID, SuggestedRung: domain.LadderProbe}
		var facts strings.Builder
		fmt.Fprintf(&facts, "A person had to say this %s again although the brief carried it.\nRule %s for %s: %s\n",
			strings.ReplaceAll(row.Kind, "_", " "), rule.ID, cmp.Or(string(rule.Role), "every run"), rule.Text)
		if rule.Person() != "" {
			fmt.Fprintf(&facts, "It is a rule of %s, first said as %q.\n", rule.Person(), rule.Relay.Quote)
		}
		for _, vs := range pack.VerifierScripts {
			if vs.RuleID != nil && *vs.RuleID == rule.ID {
				fmt.Fprintf(&facts, "Check already in effect for it: %s: %s\n", vs.Name, vs.Spec)
			}
		}
		for _, ev := range rows {
			if ev.EntityID != rule.ID || ev.Detail.ReasonCode != domain.RuleNotFollowed {
				continue
			}
			tr.Cluster.EvidenceRefs = append(tr.Cluster.EvidenceRefs, "event:"+string(ev.EventID))
			line, item, err := c.notFollowedLine(ev)
			if err != nil {
				return nil, err
			}
			facts.WriteString(line)
			if item != "" {
				tr.Cluster.DossierIDs = domain.OrderedIDs(append(tr.Cluster.DossierIDs, item))
			}
		}
		if len(tr.Cluster.EvidenceRefs) < repeatsBeforeProposer {
			continue
		}
		tr.Cluster.Kind, tr.Cluster.PatternKey, tr.Cluster.WeightedCount = evolution.SignalRuleRepeated, string(rule.ID), float64(len(tr.Cluster.EvidenceRefs))
		tr.Brief = evolution.FormatRuleBrief(facts.String())
		out = append(out, tr)
	}
	return out, nil
}

// notFollowedLine describes one repetition. The content of an item that excludes a runtime stays
// out, because a proposer run cannot honor that (SPEC §4.3).
func (c command) notFollowedLine(ev domain.AuditRow) (string, domain.ID, error) {
	day := ev.At.UTC().Format(time.DateOnly)
	quote := ""
	if ev.Detail.Relay != nil && ev.Detail.Relay.Quote != "" {
		quote = fmt.Sprintf(" The person said: %q.", ev.Detail.Relay.Quote)
	}
	if ev.DossierID == nil {
		return fmt.Sprintf("- %s, not followed by the supervisor.%s\n", day, quote), "", nil
	}
	d, err := c.tx.Dossier(c.ctx, *ev.DossierID)
	if err != nil {
		return "", "", err
	}
	if domain.ExcludesRuntime(d.RequiredCapabilities) {
		return fmt.Sprintf("- %s, not followed in an item whose content stays out.\n", day), "", nil
	}
	did := "nothing reported"
	if said := dispatch.Conclude(d.Attempts, nil); said != nil {
		did = cmp.Or(said.Changed, said.Decision, did)
	}
	return fmt.Sprintf("- %s, not followed in item %s (tags: %s), goal: %s. Done there: %s.%s\n",
		day, d.ID, strings.Join(d.Tags, ","), reasonText(d.Intent.Goal), reasonText(did), quote), d.ID, nil
}

// proposeWidening proposes more readers or tags when a new item like d would not get the rule
// either. An item that is only older than the rule needs nothing.
func (c command) proposeWidening(rule domain.RuleSummary, pack domain.PolicyPackPayload, d domain.Dossier) (*domain.Proposal, error) {
	if rule.Rule.State != domain.RuleActive && rule.Rule.State != "" {
		return nil, nil
	}
	proposals, err := c.tx.Proposals(c.ctx, new(domain.ProposalAwaitingApproval))
	if err != nil {
		return nil, err
	}
	open := slices.IndexFunc(proposals, func(p domain.Proposal) bool {
		return p.CreatedBy.Kind == domain.PrincipalKernel && p.Diff.RuleID != nil && *p.Diff.RuleID == rule.Rule.ID && c.at.Before(p.ExpiresAt)
	})
	var diff domain.PolicyDiff
	var reach string
	switch {
	case rule.Rule.Role == domain.ReaderSupervisor:
		if open >= 0 {
			return &proposals[open], nil
		}
		i := slices.IndexFunc(pack.GlobalRules, func(r domain.GlobalRule) bool { return r.ID == rule.Rule.ID })
		next := pack.GlobalRules[i]
		next.Role, reach = "supervisor,worker", "workers"
		diff.AddGlobalRules = []domain.GlobalRule{next}
	case rule.Kind == "anti_pattern":
		i := slices.IndexFunc(pack.AntiPatterns, func(ap domain.AntiPattern) bool { return ap.ID == rule.Rule.ID })
		next := pack.AntiPatterns[i]
		if open >= 0 {
			next = proposals[open].Diff.AddAntiPatterns[0]
		}
		if len(d.Tags) == 0 {
			return nil, nil
		}
		if slices.ContainsFunc(d.Tags, func(tag string) bool { return slices.Contains(next.Tags, strings.ToLower(tag)) }) {
			if open >= 0 {
				return &proposals[open], nil
			}
			return nil, nil
		}
		next.Tags, reach = slices.Concat(next.Tags, d.Tags), "items tagged "+strings.Join(d.Tags, ", ")
		diff.AddAntiPatterns = []domain.AntiPattern{next}
	default:
		return nil, nil
	}
	if open >= 0 { // the new proposal covers both items
		if _, err := c.s.cfg.Evolution.RejectProposal(c.ctx, c.tx, l0, proposals[open].ID, "replaced by a wider proposal", c.at); err != nil {
			return nil, err
		}
	}
	diff.RuleID = &rule.Rule.ID
	title := fmt.Sprintf("Let rule %s reach %s", rule.Rule.ID, reach)
	p, err := c.s.cfg.Evolution.CreateProposal(c.ctx, c.tx, l0, evolution.ProposalDraft{
		Track: domain.TrackPolicyPack, Layer: domain.LayerPolicy, LadderRung: genome.Rungs(diff)[0],
		SkipJustification: "the rule did not reach the item", Title: title, Diff: diff, NamedFailures: []domain.ID{d.ID},
	}, c.at)
	return &p, err
}

// notifyApprover tells the supervisor or the person of the rule that a proposal waits for them.
func (c command) notifyApprover(p domain.Proposal) error {
	if p.State != domain.ProposalAwaitingApproval {
		return nil
	}
	_, pack, err := genome.ReadPolicyPack(c.ctx, c.tx, "")
	if err != nil {
		return err
	}
	to := []domain.ID{}
	why := "It only makes work stricter, so the supervisor may approve it"
	if person, supervisor := evolution.Approver(pack, p); !supervisor {
		to, why = append(to, person), "It changes a rule of "+string(person)+", who decides"
	} else if to, err = c.digestAddressees(); err != nil {
		return err
	}
	for _, id := range to {
		if _, err := c.upsertOperationalAlert(domain.AlertRuleComparison, "rule_comparison:"+string(p.ID)+":proposal", id, domain.InboxP1,
			fmt.Sprintf("Proposal %s: %s. %s: teuet proposal approve %s", p.ID, p.Title, why, p.ID), nil, nil); err != nil {
			return err
		}
	}
	return nil
}
