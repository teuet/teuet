package kernel

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func tokenWasteChangeFixture(t *testing.T, option string) (*fleetFixture, domain.Dossier, func(), func(int, int64, int, bool), func() domain.Alert) {
	t.Helper()
	f, item, _, land := preparePostMergeFixture(t, "probe-1")
	ctx := t.Context()
	member := domain.Principal{ID: "bob", Kind: domain.PrincipalL3}
	unwrap(f.svc.UpsertMember(ctx, owner, UpsertMemberRequest{MemberID: member.ID, Timezone: "UTC"}))(t)
	sample := func(repeated int, repeatTokens int64, confirmed int, problem bool) {
		t.Helper()
		at := f.clock.at
		for i := range 5 {
			draft := f.draft()
			draft.Owner = member.ID
			d := unwrap(f.svc.CreateDossier(ctx, domain.Principal{ID: member.ID, Kind: domain.PrincipalHuman}, draft))(t)
			cause, tokens := domain.RunCauseFirst, int64(100)
			if i < repeated {
				cause, tokens = domain.RunCauseRejected, repeatTokens
			}
			id := f.ids.NewID()
			run := domain.Run{ID: id, DossierID: &d.ID, Role: domain.RunWorker, Runtime: "fake", Cause: cause, IntentRev: 1,
				QueuedAt: at, LeasedAt: &at, EndedAt: &at, Outcome: new(domain.RunSucceeded), Tokens: &tokens,
				Model: new("example-model"), TokenParts: domain.TokenParts{Input: &tokens, CacheRead: new(int64(0)), Output: new(int64(0))}}
			runCmd(t, f, func(c command) error {
				if err := c.tx.InsertRun(ctx, run, c.event(domain.EventRunQueued, domain.EntityRun, id, &d.ID)); err != nil {
					return err
				}
				if i >= confirmed {
					return nil
				}
				d.State = domain.DossierDelivered
				next := d
				next.State, next.ConfirmedAt = domain.DossierConfirmed, &at
				_, err := c.save(d, next, domain.EventDossierStateChanged, domain.EventDetail{})
				if err != nil || !problem || i != 0 {
					return err
				}
				return c.tx.AppendEvent(ctx, c.event(domain.EventDefectReported, domain.EntityDossier, d.ID, &d.ID))
			})
		}
	}
	f.clock.at = f.clock.at.Add(time.Hour)
	runCmd(t, f, func(c command) error { return c.touch(item) })
	sample(1, 100, 5, false)
	check(t, f.svc.Sweep(ctx))
	alerts := unwrap(f.db.tx.Alerts(ctx, new(domain.AlertOpen)))(t)
	at := slices.IndexFunc(alerts, func(a domain.Alert) bool { return a.Kind == domain.AlertTokenWaste && a.Addressee == member.ID })
	if at < 0 {
		t.Fatal("initial token-waste alert missing")
	}
	id := alerts[at].ID
	// Decode using the request wire shape to exercise compatibility with the earlier service.
	var answer AlertAnswerRequest
	check(t, json.Unmarshal([]byte(`{"change_item":"`+string(item.ID)+`"}`), &answer))
	answer.AlertID, answer.Option, answer.Reason = id, option, "The review instructions were considered."
	if option == "accepted" {
		answer.ChangeItem = ""
	}
	unwrap(f.svc.AnswerAlert(ctx, member, answer))(t)
	alert := func() domain.Alert { return unwrap(f.db.tx.Alert(ctx, id))(t) }

	return f, item, land, sample, alert
}

func TestTokenWasteChangeWaitsForLanding(t *testing.T) {
	f, item, land, sample, alert := tokenWasteChangeFixture(t, "changed")
	f.clock.at = f.clock.at.Add(10 * time.Hour)
	land()
	equal(t, "change confirmed", f.dossier(item.ID).State, domain.DossierConfirmed)
	f.clock.at = f.clock.at.Add(14 * time.Hour)
	sample(1, 100, 5, false)
	check(t, f.svc.Sweep(t.Context()))
	equal(t, "answer still stands 24 hours after answering", alert().State, domain.AlertResolved)

	f.clock.at = f.clock.at.Add(10 * time.Hour)
	check(t, f.svc.Sweep(t.Context()))
	equal(t, "unchanged share reopens 24 hours after landing", alert().State, domain.AlertOpen)
}

func TestTokenWasteChangeComparesQuality(t *testing.T) {
	for _, tc := range []struct {
		name      string
		repeated  int
		confirmed int
		problem   bool
		want      string
	}{
		{name: "improved", repeated: 1, confirmed: 5, want: "improved"},
		{name: "more repeated rounds", repeated: 2, confirmed: 5, want: "did not improve"},
		{name: "more post-confirmation problems", repeated: 1, problem: true, confirmed: 5, want: "did not improve"},
		{name: "too few items", repeated: 1, confirmed: 4, want: "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f, item, land, sample, alert := tokenWasteChangeFixture(t, "changed")
			equal(t, "change item on answer", alert().Answer.ChangeItem, item.ID)
			f.clock.at = f.clock.at.Add(10 * time.Hour)
			land()
			landed := f.clock.at
			f.clock.at = f.clock.at.Add(24 * time.Hour)
			sample(tc.repeated, 20, tc.confirmed, tc.problem)
			// Even a late sweep uses the first full day after landing.
			f.clock.at = f.clock.at.Add(2 * time.Hour)
			check(t, f.svc.Sweep(ctx))
			got := alert()
			if got.Answer.Result != tc.want {
				t.Fatalf("result %q, want %q: %+v", got.Answer.Result, tc.want, got.Answer.After)
			}
			equal(t, "landing time", got.Answer.LandedAt.Equal(landed), true)
			equal(t, "confirmed before", got.Answer.Before.Problems.Total, int64(5))
			equal(t, "repeated after", got.Answer.After.Repeated.Count, int64(tc.repeated))
			equal(t, "waste fell", *got.Answer.After.Waste.Percent < *got.Answer.Before.Waste.Percent, true)
			if tc.want == "improved" {
				equal(t, "improved stays resolved", got.State, domain.AlertResolved)
			} else {
				equal(t, "failed or unknown reopens", got.State, domain.AlertOpen)
				for _, part := range []string{string(item.ID), "waste ", "repeated rounds ", "post-confirmation problems "} {
					if !strings.Contains(got.Message, part) {
						t.Fatalf("missing %q in %q", part, got.Message)
					}
				}
			}
			if tc.problem {
				equal(t, "confirmed item with a later problem", got.Answer.After.Problems.Count, int64(1))
			}
			if tc.confirmed == 4 {
				equal(t, "insufficient confirmation count", got.Answer.After.Problems.Total, int64(tc.confirmed))
				equal(t, "insufficient problem share", got.Answer.After.Problems.Percent, (*float64)(nil))
			}
			view := unwrap(f.svc.DossierView(ctx, item.ID))(t)
			if len(view.TokenWasteChanges) != 1 || view.TokenWasteChanges[0].Result != tc.want {
				t.Fatalf("item comparison = %+v", view.TokenWasteChanges)
			}
			eff := unwrap(f.svc.EfficiencyView(ctx, domain.TimeRange{}))(t)
			if len(eff.TokenWasteChanges) != 1 || eff.TokenWasteChanges[0].Result != tc.want {
				t.Fatalf("efficiency comparison = %+v", eff.TokenWasteChanges)
			}
		})
	}
}

func TestTokenWasteChangeItemLifecycle(t *testing.T) {
	t.Run("reopened", func(t *testing.T) {
		f, item, land, sample, alert := tokenWasteChangeFixture(t, "changed")
		ctx := t.Context()
		f.clock.at = f.clock.at.Add(time.Hour)
		land()
		check(t, f.svc.Sweep(ctx))
		f.clock.at = f.clock.at.Add(time.Hour)
		unwrap(f.svc.ReopenDossier(ctx, owner, ReopenRequest{DossierID: item.ID, Reason: "Check the published result", Evidence: []string{"file.go:1"}}))(t)
		check(t, f.svc.Sweep(ctx))
		equal(t, "landing cleared during rework", alert().Answer.LandedAt, (*time.Time)(nil))
		f.clock.at = f.clock.at.Add(12 * time.Hour)
		closed := unwrap(f.svc.CloseAsRight(ctx, owner, CloseAsRightRequest{DossierID: item.ID, Reason: "The published result is correct", Evidence: []string{"file.go:1"}}))(t)
		f.clock.at = f.clock.at.Add(11 * time.Hour)
		check(t, f.svc.Sweep(ctx))
		equal(t, "old landing is no longer due", alert().State, domain.AlertResolved)
		equal(t, "new confirmation controls the wait", alert().Answer.LandedAt.Equal(*closed.ConfirmedAt), true)
		f.clock.at = f.clock.at.Add(13 * time.Hour)
		sample(1, 100, 5, false)
		check(t, f.svc.Sweep(ctx))
		equal(t, "new confirmation is due", alert().State, domain.AlertOpen)
	})

	t.Run("parked", func(t *testing.T) {
		f, item, _, sample, alert := tokenWasteChangeFixture(t, "changed")
		f.steer(f.dossier(item.ID), domain.SteerPark, domain.SteerPayload{Park: &domain.ParkReason{Kind: domain.ParkSteer, Text: "Wait on the checks"}})
		f.clock.at = f.clock.at.Add(24 * time.Hour)
		sample(1, 100, 5, false)
		check(t, f.svc.Sweep(t.Context()))
		equal(t, "parked covers the same share", alert().State, domain.AlertResolved)
		f.clock.at = f.clock.at.Add(24 * time.Hour)
		sample(2, 100, 5, false)
		check(t, f.svc.Sweep(t.Context()))
		equal(t, "parked exposes higher waste", alert().State, domain.AlertOpen)
	})

	t.Run("cancelled", func(t *testing.T) {
		f, item, _, sample, alert := tokenWasteChangeFixture(t, "changed")
		f.steer(f.dossier(item.ID), domain.SteerCancel, domain.SteerPayload{})
		f.clock.at = f.clock.at.Add(time.Hour)
		sample(1, 100, 5, false)
		check(t, f.svc.Sweep(t.Context()))
		equal(t, "cancel ends the wait", alert().State, domain.AlertOpen)
		equal(t, "cancel kept the answer", alert().Answer.ChangeItem, item.ID)
	})
}

func TestTokenWasteChangeAnsweredAfterLanding(t *testing.T) {
	f, item, land, sample, alert := tokenWasteChangeFixture(t, "changed")
	ctx := t.Context()
	f.clock.at = f.clock.at.Add(time.Hour)
	land()
	f.clock.at = f.clock.at.Add(24 * time.Hour)
	sample(1, 100, 5, false)
	check(t, f.svc.Sweep(ctx))
	equal(t, "unchanged share reopens", alert().State, domain.AlertOpen)

	f.clock.at = f.clock.at.Add(30 * time.Hour)
	sample(3, 100, 5, false)
	unwrap(f.svc.AnswerAlert(ctx, alert().Answer.By, AlertAnswerRequest{
		AlertID: alert().ID, Option: "changed", Reason: "The change already landed.", ChangeItem: item.ID,
	}))(t)
	equal(t, "repeated rounds before the landing", alert().Answer.Before.Repeated.Count, int64(1))
	f.clock.at = f.clock.at.Add(time.Hour)
	check(t, f.svc.Sweep(ctx))
	equal(t, "worse days after landing are no baseline", alert().Answer.Result, "did not improve")
	equal(t, "alert reopens", alert().State, domain.AlertOpen)
}

func TestTokenWasteChangeAcrossUnitsIsUnknown(t *testing.T) {
	f, _, land, sample, alert := tokenWasteChangeFixture(t, "changed")
	ctx := t.Context()
	f.clock.at = f.clock.at.Add(time.Hour)
	land()
	declareWasteTestPrice(t, f)
	f.clock.at = f.clock.at.Add(23 * time.Hour)
	sample(1, 50, 5, false)
	f.clock.at = f.clock.at.Add(time.Hour)
	check(t, f.svc.Sweep(ctx))
	got := alert()
	if got.State != domain.AlertOpen || got.Answer.Result != "unknown" || !strings.Contains(got.Message, "waste units differ (tokens and usd)") {
		t.Fatalf("comparison across units = %+v, answer %+v", got, got.Answer)
	}
}

func declareWasteTestPrice(t *testing.T, f *fleetFixture) {
	t.Helper()
	unwrap(f.svc.ReportProbe(t.Context(), f.nodeAct, ReportProbeRequest{
		PoolID: "pool-a", NodeID: f.node.ID, Runtime: "fake", OK: true,
		ModelCapabilities: []domain.ModelCapability{{Name: "example-model", Price: &domain.ModelPrice{Input: 20, CacheRead: 1, Output: 40}}},
	}))(t)
}

func TestTokenWasteAcceptanceTakesNewUnitAsBaseline(t *testing.T) {
	f, _, _, sample, alert := tokenWasteChangeFixture(t, "accepted")
	ctx := t.Context()
	equal(t, "original token baseline", *alert().Answer.Baseline, 20.0)
	declareWasteTestPrice(t, f)
	f.clock.at = f.clock.at.Add(25 * time.Hour)
	sample(1, 300, 0, false)
	for range 2 {
		check(t, f.svc.Sweep(ctx))
		got := alert()
		if got.State != domain.AlertResolved || got.Answer.Baseline == nil || *got.Answer.Baseline < 42 {
			t.Fatalf("acceptance did not adopt the new baseline: %+v, answer %+v", got, got.Answer)
		}
		f.clock.at = f.clock.at.Add(time.Hour)
	}
}
