package kernel

import (
	"fmt"
	"slices"
	"strings"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/inbox"
	"github.com/teuet/teuet/internal/store"
)

type digestItem struct {
	id      domain.ID
	summary string
}

func (c command) sweepRelayedDigests() error {
	if c.s.cfg.Notifier == nil {
		return nil
	}
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{
		Window: domain.TimeRange{From: c.at.Add(-domain.RelayedDenyWindow)},
		Kinds: []domain.EventKind{
			domain.EventVerdictRecorded, domain.EventAskAnswered, domain.EventSteerApplied,
			domain.EventPolicyPromoted, domain.EventRuleRepeated, domain.EventDigestRelayedSent,
		},
	})
	if err != nil {
		return err
	}
	existing, err := c.tx.Digests(c.ctx, domain.DigestRelayedDaily)
	if err != nil {
		return err
	}
	period := c.at.Format("2006-01-02")
	sentToday := make(map[domain.ID]bool)
	delivered := make(map[domain.ID]domain.ID)
	for _, digest := range existing {
		if digest.PeriodKey == period {
			sentToday[digest.Addressee] = true
		}
		if digest.Delivered {
			delivered[digest.ID] = digest.Addressee
		}
	}
	// The audit event records the queued contents. Only acknowledgement marks them sent.
	sent := make(map[domain.ID]map[domain.ID]bool)
	for _, row := range rows {
		human, ok := delivered[row.EntityID]
		if row.Kind != domain.EventDigestRelayedSent || !ok {
			continue
		}
		if sent[human] == nil {
			sent[human] = make(map[domain.ID]bool)
		}
		for _, id := range row.Detail.RelatedIDs {
			sent[human][id] = true
		}
	}
	items := make(map[domain.ID][]digestItem)
	add := func(human domain.ID, item digestItem) {
		if !sentToday[human] && !sent[human][item.id] {
			items[human] = append(items[human], item)
		}
	}
	verdicts := make(map[domain.ID][]domain.Verdict)
	steers := make(map[domain.ID][]domain.Steer)
	if slices.ContainsFunc(rows, func(row domain.AuditRow) bool { return row.Kind == domain.EventRuleRepeated }) {
		owners, err := c.digestAddressees()
		if err != nil {
			return err
		}
		for _, human := range owners {
			if sentToday[human] {
				continue
			}
			repeated, err := c.repeatedRules(rows, sent[human])
			if err != nil {
				return err
			}
			if len(repeated) > 0 {
				items[human] = repeated
			}
		}
	}
	seen := make(map[domain.ID]bool)
	for _, row := range rows {
		if seen[row.EntityID] || row.Kind == domain.EventRuleRepeated {
			continue
		}
		if row.Kind == domain.EventPolicyPromoted && (row.Actor.Kind == domain.PrincipalL3 || row.Actor.Kind == domain.PrincipalKernel || row.Detail.ReasonCode == "owner_veto") && row.Detail.ReasonCode != "seed" {
			owners, err := c.digestAddressees()
			if err != nil {
				return err
			}
			summary := fmt.Sprintf("Policy %s updated by %s", row.EntityID, row.Actor)
			if row.Detail.ReasonCode != "" {
				summary += " (" + row.Detail.ReasonCode + ")"
			}
			for _, human := range owners {
				add(human, digestItem{row.EntityID, summary})
			}
			seen[row.EntityID] = true
			continue
		}
		if row.DossierID == nil || row.Actor.Kind != domain.PrincipalL3 {
			continue
		}
		dossierID := *row.DossierID
		switch row.Kind {
		case domain.EventVerdictRecorded:
			if _, ok := verdicts[dossierID]; !ok {
				verdicts[dossierID], err = c.tx.Verdicts(c.ctx, dossierID)
				if err != nil {
					return err
				}
			}
			for _, v := range verdicts[dossierID] {
				if v.ID != row.EntityID || !relayedVerdict(v.Provenance) {
					continue
				}
				human, err := verdictHuman(c.ctx, c.tx, v)
				if err != nil {
					return err
				}
				if human != "" {
					add(human, digestItem{v.ID, fmt.Sprintf("Verdict %s on dossier %s (%s)", v.ID, dossierID, v.Decision)})
				}
			}
		case domain.EventAskAnswered:
			if row.Detail.ReasonCode != delegatedAnswerCode || len(row.Detail.RelatedIDs) == 0 {
				continue
			}
			grant, err := c.tx.Grant(c.ctx, row.Detail.RelatedIDs[len(row.Detail.RelatedIDs)-1])
			if err != nil {
				return err
			}
			add(grant.HumanID, digestItem{row.EntityID, fmt.Sprintf("Ask %s on dossier %s answered by L3 under grant %s", row.EntityID, dossierID, grant.ID)})
		case domain.EventSteerApplied:
			if _, ok := steers[dossierID]; !ok {
				steers[dossierID], err = c.tx.Steers(c.ctx, dossierID)
				if err != nil {
					return err
				}
			}
			for _, steer := range steers[dossierID] {
				if steer.ID == row.EntityID && steer.OnBehalfOf != nil {
					human := *steer.OnBehalfOf
					add(human, digestItem{steer.ID, fmt.Sprintf("Steer %s on dossier %s (%s)", steer.ID, dossierID, steer.Scope)})
				}
			}
		}
		seen[row.EntityID] = true
	}
	var addressees []domain.ID
	for id := range items {
		addressees = append(addressees, id)
	}
	for _, human := range domain.OrderedIDs(addressees) {
		ev := c.event(domain.EventDigestRelayedSent, domain.EntityDigest, c.s.ids.NewID(), nil)
		lines := []string{fmt.Sprintf("Relayed activity for %s", human)}
		for _, item := range items[human] {
			ev.Detail.RelatedIDs = append(ev.Detail.RelatedIDs, item.id)
			if item.summary != "" {
				lines = append(lines, item.summary)
			}
		}
		if err := c.recordRelayedDigest(ev, human, period, strings.Join(lines, "\n")); err != nil {
			return err
		}
	}
	return nil
}

// repeatedRules returns the repetitions no digest named yet, the most repeated rule first. Only the
// first of each rule carries the line.
func (c command) repeatedRules(rows []domain.AuditRow, sent map[domain.ID]bool) ([]digestItem, error) {
	rows = slices.DeleteFunc(slices.Clone(rows), func(row domain.AuditRow) bool {
		return row.Kind != domain.EventRuleRepeated || sent[row.EventID]
	})
	if len(rows) == 0 {
		return nil, nil
	}
	_, pack, err := genome.ReadPolicyPack(c.ctx, c.tx, "")
	if err != nil {
		return nil, err
	}
	rules, err := withRepeats(c.ctx, c.tx, ruleSummaries(pack))
	if err != nil {
		return nil, err
	}
	var out []digestItem
	for _, rule := range rules {
		line := fmt.Sprintf("Rule %s %s: %s", rule.Rule.ID, rule.RuleRepeats, rule.Rule.Text)
		for _, row := range rows {
			if row.EntityID == rule.Rule.ID {
				out = append(out, digestItem{row.EventID, line})
				line = ""
			}
		}
	}
	return out, nil
}

func (c command) recordRelayedDigest(ev domain.AuditRow, human domain.ID, period, text string) error {
	const reason = "delivery_pending"
	digest := domain.Digest{
		ID: ev.EntityID, Kind: domain.DigestRelayedDaily, Addressee: human, PeriodKey: period,
		ItemCount: len(ev.Detail.RelatedIDs), Unavailable: reason, SentAt: c.at,
	}
	ev.Detail.ReasonCode = reason
	if err := c.tx.InsertDigest(c.ctx, digest, ev); err != nil {
		return err
	}
	push := c.event(domain.EventInboxPushRequested, domain.EntityDigest, digest.ID, nil)
	text, _ = domain.RedactText(text)
	member, err := c.notificationMember(human)
	if err != nil {
		return err
	}
	return inbox.QueuePush(c.ctx, c.tx, push, domain.InboxP1, text, member.ID)
}
