package kernel

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/store"
)

const (
	deliverySpotCheckPrefix   = "delivery_spot_check:"
	deliverySpotCheckApproval = "spotcheck_approval:"
	spotCheckWindow           = 24 * time.Hour
)

func spotCheckEligible(d domain.Dossier) bool {
	return d.State == domain.DossierDelivered && d.Weight == domain.WeightLight && d.Delivery != nil &&
		d.Delivery.IntentRev == d.Intent.Rev && !slices.ContainsFunc(d.Intent.Acceptance, func(check domain.Check) bool {
		return check.Kind == domain.CheckProbe || check.Kind == domain.CheckMutation ||
			(check.Kind == domain.CheckHuman && check.Required)
	})
}

func currentSpotCheckMember(d domain.Dossier, member domain.SpotCheckMember) bool {
	return spotCheckEligible(d) && *d.Delivery == member.Delivery
}

func (c command) sweepSpotChecks() error {
	dossiers, err := c.tx.Dossiers(c.ctx)
	if err != nil {
		return err
	}
	asks, err := c.tx.Asks(c.ctx, nil)
	if err != nil {
		return err
	}
	var since time.Time
	for _, d := range dossiers {
		if spotCheckEligible(d) && (since.IsZero() || d.Delivery.DeliveredAt.Before(since)) {
			since = d.Delivery.DeliveredAt
		}
	}
	for _, ask := range asks {
		if (ask.State == domain.AskOpen || ask.State == domain.AskTimedOut) &&
			strings.HasPrefix(ask.RootCauseKey, deliverySpotCheckPrefix) &&
			(since.IsZero() || ask.OpenedAt.Before(since)) {
			since = ask.OpenedAt
		}
	}
	if since.IsZero() {
		return nil
	}
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{
		Window: domain.TimeRange{From: since},
		Kinds:  []domain.EventKind{domain.EventSpotCheckBatchSampled, domain.EventSpotCheckBatchConfirmed},
	})
	if err != nil {
		return err
	}
	superseded := make(map[domain.ID]bool)
	covered := make(map[domain.ID]domain.Delivery)
	for _, row := range rows {
		if row.Kind == domain.EventSpotCheckBatchSampled {
			round := row.Detail.SpotCheck
			superseded[round.Replaces] = true
		} else {
			superseded[row.Detail.RelatedIDs[0]] = true
		}
	}
	for _, row := range rows {
		if row.Kind != domain.EventSpotCheckBatchSampled || superseded[row.EventID] {
			continue
		}
		if err := c.advanceSpotCheckRound(row); err != nil {
			return err
		}
		for _, member := range row.Detail.SpotCheck.Members {
			covered[member.DossierID] = member.Delivery
		}
	}

	if len(rows) > 0 {
		dossiers, err = c.tx.Dossiers(c.ctx)
		if err != nil {
			return err
		}
	}
	type window struct {
		kr    domain.ID
		start time.Time
	}
	groups := make(map[window][]domain.Dossier)
	var windows []window
	for _, d := range dossiers {
		if !spotCheckEligible(d) || covered[d.ID] == *d.Delivery {
			continue
		}
		start := d.Delivery.DeliveredAt.Truncate(spotCheckWindow)
		if c.at.Before(start.Add(spotCheckWindow)) {
			continue
		}
		ready, err := c.confirmationReady(d, domain.ConfirmSpotCheck)
		if err != nil {
			return err
		}
		if !ready {
			continue
		}
		key := window{d.KRID, start}
		if len(groups[key]) == 0 {
			windows = append(windows, key)
		}
		groups[key] = append(groups[key], d)
	}
	rates := make(map[string]float64)
	for _, key := range windows {
		var rate float64
		for _, d := range groups[key] {
			pin := d.PolicyPackVer
			if _, ok := rates[pin]; !ok {
				_, policy, err := genome.ReadPolicyPack(c.ctx, c.tx, pin)
				if err != nil && !errors.Is(err, store.ErrNotFound) {
					return err
				}
				rates[pin] = policy.Thresholds.SpotCheckRate
				if rates[pin] == 0 {
					rates[pin] = genome.DefaultSpotCheckRate
				}
			}
			rate = max(rate, rates[pin])
		}
		if err := c.sampleSpotChecks(key.kr, groups[key], rate, ""); err != nil {
			return err
		}
	}
	return nil
}

func (c command) sampleSpotChecks(kr domain.ID, dossiers []domain.Dossier, rate float64, replaces domain.ID) error {
	c.actor = l0
	ev := c.event(domain.EventSpotCheckBatchSampled, domain.EntityKeyResult, kr, nil)
	round := domain.SpotCheckRound{Rate: rate, Replaces: replaces}
	count := max(1, int(math.Ceil(float64(len(dossiers))*rate)))
	ranks := make(map[domain.ID]domain.Hash, len(dossiers))
	for _, d := range dossiers {
		ranks[d.ID] = domain.SHA256Hex([]byte(string(ev.EventID) + ":" + string(d.ID)))
	}
	slices.SortFunc(dossiers, func(a, b domain.Dossier) int {
		if order := cmp.Compare(ranks[a.ID], ranks[b.ID]); order != 0 {
			return order
		}
		return cmp.Compare(a.ID, b.ID)
	})
	for i, d := range dossiers {
		member := domain.SpotCheckMember{DossierID: d.ID, Delivery: *d.Delivery}
		if i < count {
			question := []string{fmt.Sprintf("Spot-check the delivery %s against its intent and acceptance criteria.", d.Delivery.ArtifactSHA256)}
			for _, check := range d.Intent.Acceptance {
				if check.Kind == domain.CheckSpotCheck {
					question = append(question, check.Spec)
				}
			}
			ask, err := c.insertAsk(domain.Ask{
				Kind: domain.AskFieldAcceptance, Addressee: d.Owner, DossierIDs: []domain.ID{d.ID},
				RootCauseKey: deliverySpotCheckPrefix + string(ev.EventID),
				Question:     strings.Join(question, "\n"), Options: []string{"approve", "reject"},
				Deadline: c.at.Add(askDuration(domain.AskFieldAcceptance)), TimeoutDefault: domain.TimeoutKeepWaiting,
				Tier: domain.InboxP1, State: domain.AskOpen, OpenedAt: c.at,
			})
			if err != nil {
				return err
			}
			member.AskID = ask.ID
		}
		round.Members = append(round.Members, member)
		ev.Detail.RelatedIDs = append(ev.Detail.RelatedIDs, d.ID)
	}
	ev.Detail.SpotCheck = &round
	return c.tx.AppendEvent(c.ctx, ev)
}

func (c command) deliverySpotCheckRound(ask domain.Ask, d domain.Dossier) (domain.AuditRow, error) {
	id := domain.ID(strings.TrimPrefix(ask.RootCauseKey, deliverySpotCheckPrefix))
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{
		Window: domain.TimeRange{From: ask.OpenedAt, To: ask.OpenedAt.Add(time.Microsecond)},
		Kinds:  []domain.EventKind{domain.EventSpotCheckBatchSampled},
	})
	if err != nil {
		return domain.AuditRow{}, err
	}
	for _, row := range rows {
		if row.EventID == id && row.EntityID == d.KRID &&
			slices.ContainsFunc(row.Detail.SpotCheck.Members, func(member domain.SpotCheckMember) bool {
				return member.AskID == ask.ID && member.DossierID == d.ID && currentSpotCheckMember(d, member)
			}) {
			return row, nil
		}
	}
	return domain.AuditRow{}, fmt.Errorf("spot check no longer matches the delivery: %w", store.ErrConflict)
}

func (c command) answerDeliverySpotCheck(ask domain.Ask, decision domain.Decision) (domain.Ask, error) {
	d, err := c.tx.Dossier(c.ctx, ask.DossierIDs[0])
	if err != nil {
		return domain.Ask{}, err
	}
	if !spotCheckEligible(d) {
		return domain.Ask{}, store.ErrConflict
	}
	_, err = c.recordVerdict(VerdictRequest{
		DossierID: d.ID, IntentRev: d.Intent.Rev, ArtifactSHA256: d.Delivery.ArtifactSHA256,
		Decision: decision, Provenance: domain.VerdictHuman, AskID: &ask.ID,
		IdempotencyKey: deliverySpotCheckPrefix + string(c.s.ids.NewID()),
	}, nil)
	if err != nil {
		return domain.Ask{}, err
	}
	return c.tx.Ask(c.ctx, ask.ID)
}

func (c command) advanceSpotCheckRound(row domain.AuditRow) error {
	// A human verdict can complete the round; the batch outcome for the other
	// dossiers is still L0's decision, not that human's.
	c.actor = l0
	round := row.Detail.SpotCheck
	var survivors []domain.Dossier
	var outstanding []domain.Ask
	var rejected, replace bool
	for _, member := range round.Members {
		d, err := c.tx.Dossier(c.ctx, member.DossierID)
		if err != nil {
			return err
		}
		current := currentSpotCheckMember(d, member)
		if member.AskID != "" {
			ask, err := c.tx.Ask(c.ctx, member.AskID)
			if err != nil {
				return err
			}
			switch {
			case ask.State == domain.AskAnswered && ask.AnswerOption != nil && *ask.AnswerOption == "reject":
				rejected = true
				continue
			case ask.State == domain.AskAnswered && ask.AnswerOption != nil && *ask.AnswerOption == "approve" && ask.AnswerVerdict != nil && current:
			case ask.State == domain.AskOpen && current && c.at.Before(ask.Deadline):
				outstanding = append(outstanding, ask)
			default:
				replace = true
				if ask.State == domain.AskOpen || ask.State == domain.AskTimedOut {
					outstanding = append(outstanding, ask)
				}
			}
		}
		if current {
			survivors = append(survivors, d)
		}
	}
	if rejected || replace {
		for _, ask := range outstanding {
			if _, err := c.closeAsk(ask, domain.AskWithdrawn, nil, nil, false, ""); err != nil {
				return err
			}
		}
		rate := round.Rate
		if rejected {
			rate = min(1, rate*2)
		}
		if len(survivors) > 0 {
			return c.sampleSpotChecks(row.EntityID, survivors, rate, row.EventID)
		}
		return nil
	}
	if len(outstanding) > 0 || len(survivors) == 0 {
		return nil
	}
	for _, d := range survivors {
		ready, err := c.confirmationReady(d, domain.ConfirmSpotCheck)
		if err != nil || !ready {
			return err
		}
	}
	ev := c.event(domain.EventSpotCheckBatchConfirmed, domain.EntityKeyResult, row.EntityID, nil)
	ev.Detail.RelatedIDs = []domain.ID{row.EventID}
	for _, d := range survivors {
		evidence := domain.EventDetail{
			RelatedIDs:     []domain.ID{ev.EventID},
			ArtifactHashes: []domain.Hash{d.Delivery.ArtifactSHA256},
		}
		if _, err := c.confirmDelivery(d, domain.ConfirmSpotCheck, evidence); err != nil {
			return err
		}
		ev.Detail.RelatedIDs = append(ev.Detail.RelatedIDs, d.ID)
	}
	return c.tx.AppendEvent(c.ctx, ev)
}
