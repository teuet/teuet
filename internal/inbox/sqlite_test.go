package inbox_test

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/inbox"
	"github.com/teuet/teuet/internal/store"
)

func TestSQLiteTimeoutEffects(t *testing.T) {
	deadline := time.Date(2026, 4, 1, 8, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name     string
		kind     domain.AskKind
		timeout  domain.AskTimeout
		options  []string
		reason   string
		park     bool
		escalate bool
	}{
		{name: "park", kind: domain.AskProductTradeoff, timeout: domain.TimeoutPark, reason: "park", park: true},
		{name: "keep waiting records only", kind: domain.AskFieldAcceptance, timeout: domain.TimeoutKeepWaiting, reason: "keep_waiting"},
		{name: "route to deputy", kind: domain.AskFieldAcceptance, timeout: domain.TimeoutRouteToDeputy, reason: "route_to_deputy", escalate: true},
		{name: "product fallback escalates", kind: domain.AskProductTradeoff, timeout: domain.TimeoutTakeFallback, reason: "take_fallback", escalate: true},
		{name: "irreversible fallback is not approval", kind: domain.AskIrreversibleRisk, timeout: domain.TimeoutTakeFallback, options: []string{"approve", "hold"}, reason: "timeout_not_approved", escalate: true},
		{name: "authorization fallback is not approval", kind: domain.AskAuthorization, timeout: domain.TimeoutTakeFallback, options: []string{"approve"}, reason: "timeout_not_approved", escalate: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := openLedger(t, deadline.Add(-24*time.Hour))
			f.addDossier("d-run", domain.DossierRunning, nil)
			f.addAsk("ask-1", tc.kind, tc.timeout, deadline, []domain.ID{"d-run"}, tc.options)
			life := &timeoutLife{}
			var lifecycle inbox.Lifecycle
			if tc.park || tc.escalate {
				lifecycle = life
			}
			result, err := sweep(t, f.db, &seq{}, lifecycle, deadline)
			if err != nil {
				t.Fatal(err)
			}
			if len(result.TimedOut) != 1 || result.TimedOut[0].ID != "ask-1" || result.TimedOut[0].State != domain.AskTimedOut {
				t.Fatalf("sweep closed %+v", result.TimedOut)
			}
			if result.TimedOut[0].AnswerOption != nil || result.TimedOut[0].AnswerVerdict != nil {
				t.Fatalf("timeout selected an answer: %+v", result.TimedOut[0])
			}
			got := f.ask("ask-1")
			if got.State != domain.AskTimedOut || got.ClosedAt == nil || !got.ClosedAt.Equal(deadline) || got.AnswerOption != nil || got.AnswerVerdict != nil {
				t.Fatalf("persisted ask = %+v", got)
			}
			if slices.Contains(tc.options, "approve") && !slices.Contains(got.Options, "approve") {
				t.Fatalf("options = %v", got.Options)
			}
			if tc.park {
				if !slices.Equal(life.parks, []domain.ID{"d-run"}) {
					t.Fatalf("parks = %v", life.parks)
				}
			} else if len(life.parks) != 0 {
				t.Fatalf("parks = %v", life.parks)
			}
			if tc.escalate != (len(life.escalated) == 1) || (tc.escalate && life.escalated[0] != "ask-1") {
				t.Fatalf("escalations = %v", life.escalated)
			}
			f.assertTimeoutAudit(t, "ask-1", tc.reason, []domain.ID{"d-run"}, "d-run")
			if f.dossierState("d-run") != domain.DossierRunning {
				t.Fatalf("timeout changed dossier state to %s", f.dossierState("d-run"))
			}
		})
	}
}

func TestSQLiteTimeoutBoundaries(t *testing.T) {
	deadline := time.Date(2026, 4, 1, 8, 0, 0, 0, time.UTC)
	f := openLedger(t, deadline.Add(-24*time.Hour))
	f.addDossier("d-run", domain.DossierRunning, nil)
	f.addDossier("d-done", domain.DossierConfirmed, &deliveryHash)
	f.addAsk("ask-due", domain.AskProductTradeoff, domain.TimeoutPark, deadline, []domain.ID{"d-run", "d-done"}, nil)
	f.addAsk("ask-later", domain.AskFieldAcceptance, domain.TimeoutKeepWaiting, deadline.Add(time.Microsecond), []domain.ID{"d-run"}, nil)

	early, err := sweep(t, f.db, nil, nil, deadline.Add(-time.Microsecond))
	if err != nil || len(early.TimedOut) != 0 {
		t.Fatalf("early sweep = %+v, %v", early.TimedOut, err)
	}
	if len(f.events(domain.EventAskTimedOut)) != 0 {
		t.Fatal("early sweep wrote a timeout")
	}

	life := &timeoutLife{}
	ids := &seq{}
	loc := time.FixedZone("UTC+8", 8*60*60)
	result, err := sweep(t, f.db, ids, life, deadline.Add(400*time.Nanosecond).In(loc))
	if err != nil {
		t.Fatal(err)
	}
	if len(result.TimedOut) != 1 || result.TimedOut[0].ID != "ask-due" {
		t.Fatalf("sweep closed %+v", result.TimedOut)
	}
	if !slices.Equal(life.parks, []domain.ID{"d-run"}) || len(life.escalated) != 0 {
		t.Fatalf("parks=%v escalations=%v", life.parks, life.escalated)
	}
	due := f.ask("ask-due")
	if due.State != domain.AskTimedOut || due.ClosedAt == nil || !due.ClosedAt.Equal(deadline) || due.AnswerOption != nil {
		t.Fatalf("due ask = %+v", due)
	}
	later := f.ask("ask-later")
	if later.State != domain.AskOpen || later.ClosedAt != nil {
		t.Fatalf("future ask = %+v", later)
	}
	if f.dossierState("d-run") != domain.DossierRunning || f.dossierState("d-done") != domain.DossierConfirmed {
		t.Fatalf("states %s %s", f.dossierState("d-run"), f.dossierState("d-done"))
	}
	f.assertTimeoutAudit(t, "ask-due", "park", []domain.ID{"d-done", "d-run"}, "d-done")

	minted := ids.n
	again, err := sweep(t, f.db, ids, life, deadline)
	if err != nil || len(again.TimedOut) != 0 || ids.n != minted || len(life.parks) != 1 {
		t.Fatalf("second sweep = %+v err=%v ids=%d parks=%v", again.TimedOut, err, ids.n, life.parks)
	}
	if len(f.events(domain.EventAskTimedOut)) != 1 {
		t.Fatalf("second sweep added timeout events: %d", len(f.events(domain.EventAskTimedOut)))
	}
}

func TestSQLiteTimeoutRollback(t *testing.T) {
	deadline := time.Date(2026, 4, 1, 8, 0, 0, 0, time.UTC)
	f := openLedger(t, deadline.Add(-24*time.Hour))
	f.addDossier("d-run", domain.DossierRunning, nil)
	f.addAsk("ask-1", domain.AskProductTradeoff, domain.TimeoutPark, deadline, []domain.ID{"d-run"}, nil)
	before := len(f.events(""))
	life := &timeoutLife{fail: errors.New("park refused")}
	_, err := sweep(t, f.db, &seq{}, life, deadline)
	if err == nil || !strings.Contains(err.Error(), "park refused") || !life.saw {
		t.Fatalf("rollback sweep returned %v saw=%v", err, life.saw)
	}
	got := f.ask("ask-1")
	if got.State != domain.AskOpen || got.ClosedAt != nil {
		t.Fatalf("rolled-back ask = %+v", got)
	}
	if len(f.events("")) != before || len(f.events(domain.EventAskTimedOut)) != 0 || f.hasEvent("lifecycle-write") {
		t.Fatalf("rollback left timeout rows behind")
	}
}

func TestSQLiteTimeoutGuards(t *testing.T) {
	deadline := time.Date(2026, 4, 1, 8, 0, 0, 0, time.UTC)
	f := openLedger(t, deadline.Add(-24*time.Hour))
	f.addDossier("d-run", domain.DossierRunning, nil)
	f.addAsk("ask-park", domain.AskProductTradeoff, domain.TimeoutPark, deadline, []domain.ID{"d-run"}, nil)
	f.addAsk("ask-wait", domain.AskFieldAcceptance, domain.TimeoutKeepWaiting, deadline, nil, nil)
	before := len(f.events(""))

	_, err := sweep(t, f.db, &seq{}, nil, deadline)
	if err == nil || !strings.Contains(err.Error(), "lifecycle is not configured") {
		t.Fatalf("nil lifecycle returned %v", err)
	}
	if f.ask("ask-park").State != domain.AskOpen || f.ask("ask-wait").State != domain.AskOpen || len(f.events("")) != before {
		t.Fatal("nil lifecycle wrote a timeout")
	}

	_, err = sweep(t, f.db, nil, &timeoutLife{}, deadline)
	if err == nil || !strings.Contains(err.Error(), "ID generator") {
		t.Fatalf("nil ids returned %v", err)
	}
	if len(f.events("")) != before {
		t.Fatal("nil id generator wrote a timeout")
	}
}

type timeoutLife struct {
	parks     []domain.ID
	escalated []domain.ID
	saw       bool
	fail      error
}

func (l *timeoutLife) ParkForAskTimeout(ctx context.Context, tx store.Tx, dossierID, askID domain.ID, now time.Time) error {
	return l.observe(ctx, tx, dossierID, askID, now, true)
}

func (l *timeoutLife) EscalateAskTimeout(ctx context.Context, tx store.Tx, ask domain.Ask, now time.Time) error {
	if ask.State != domain.AskTimedOut || ask.AnswerOption != nil || ask.AnswerVerdict != nil {
		return fmt.Errorf("escalation received ask %+v", ask)
	}
	return l.observe(ctx, tx, "", ask.ID, now, false)
}

func (l *timeoutLife) observe(ctx context.Context, tx store.Tx, dossierID, askID domain.ID, now time.Time, park bool) error {
	ask, err := tx.Ask(ctx, askID)
	if err != nil {
		return err
	}
	if ask.State != domain.AskTimedOut || ask.AnswerOption != nil || ask.AnswerVerdict != nil || ask.ClosedAt == nil {
		return fmt.Errorf("callback observed ask %+v", ask)
	}
	l.saw = true
	if park {
		l.parks = append(l.parks, dossierID)
	} else {
		l.escalated = append(l.escalated, askID)
	}
	if l.fail == nil {
		return nil
	}
	side := domain.AuditRow{
		EventID: "lifecycle-write", Kind: domain.EventInboxPushed, EntityKind: domain.EntityAsk, EntityID: askID,
		Actor: domain.Principal{ID: "l0", Kind: domain.PrincipalKernel}, At: now,
	}
	if err := tx.AppendEvent(ctx, side); err != nil {
		return err
	}
	return l.fail
}

var deliveryHash = domain.Hash(strings.Repeat("b", 64))

type ledgerFix struct {
	t     *testing.T
	db    store.Database
	n     int
	at    time.Time
	actor domain.Principal
}

func openLedger(t *testing.T, at time.Time) *ledgerFix {
	t.Helper()
	db, err := store.OpenSQLite(t.Context(), filepath.Join(t.TempDir(), "ledger.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	f := &ledgerFix{t: t, db: db, at: at, actor: domain.Principal{ID: "human-1", Kind: domain.PrincipalHuman}}
	f.tx(func(tx store.Tx) error {
		o := domain.Objective{ID: "o-1", Title: "Example objective", CreatedBy: f.actor, CreatedAt: at}
		if err := tx.InsertObjective(t.Context(), o, f.event(domain.EventOKREntered, domain.EntityObjective, o.ID)); err != nil {
			return err
		}
		kr := domain.KeyResult{ID: "kr-1", ObjectiveID: o.ID, Title: "Example result", CreatedBy: f.actor, CreatedAt: at}
		return tx.InsertKeyResult(t.Context(), kr, f.event(domain.EventOKREntered, domain.EntityKeyResult, kr.ID))
	})
	return f
}

func (f *ledgerFix) tx(fn func(store.Tx) error) {
	f.t.Helper()
	if err := f.db.Update(f.t.Context(), fn); err != nil {
		f.t.Fatal(err)
	}
}

func (f *ledgerFix) event(kind domain.EventKind, entity domain.EntityKind, id domain.ID) domain.AuditRow {
	f.n++
	return domain.AuditRow{
		EventID: domain.ID(fmt.Sprintf("ev-%02d", f.n)), Kind: kind, EntityKind: entity, EntityID: id,
		Actor: f.actor, At: f.at,
	}
}

func (f *ledgerFix) addDossier(id domain.ID, state domain.DossierState, hash *domain.Hash) {
	f.t.Helper()
	d := domain.Dossier{
		ID: id, KRID: "kr-1", Owner: "human-1", Rev: 1,
		Intent: domain.Intent{Rev: 1, IntentDraft: domain.IntentDraft{Goal: "Deliver the example"},
			SHA256: domain.Hash(strings.Repeat("a", 64))},
		Weight: domain.WeightLight, State: state, WaitingOn: domain.WaitNone, PolicyPackVer: "phase0-v1",
		CreatedBy: f.actor, CreatedAt: f.at, LastEventAt: f.at,
	}
	if hash != nil {
		basis := domain.ConfirmProbe
		d.ConfirmedAt = &f.at
		d.ConfirmBasis = &basis
		d.Delivery = &domain.Delivery{ArtifactSHA256: *hash, IntentRev: 1, DeliveredAt: f.at}
	}
	ev := f.event(domain.EventDossierCreated, domain.EntityDossier, d.ID)
	ev.DossierID = &d.ID
	rev := d.Rev
	ev.DossierRev = &rev
	f.tx(func(tx store.Tx) error {
		if hash != nil {
			art := domain.Artifact{
				SHA256: *hash, Type: domain.ArtifactCommit, SchemaVer: 1,
				CASRef: "cas:sha256:" + string(*hash), Size: 16, RetentionClass: "delivery", SecretScan: domain.ScanClean,
			}
			artEv := f.event(domain.EventArtifactRecorded, domain.EntityArtifact, domain.ID(*hash))
			if err := tx.InsertArtifact(f.t.Context(), art, artEv); err != nil {
				return err
			}
		}
		return tx.InsertDossier(f.t.Context(), d, ev)
	})
}

func (f *ledgerFix) addAsk(id domain.ID, kind domain.AskKind, timeout domain.AskTimeout, deadline time.Time, dossiers []domain.ID, options []string) {
	f.t.Helper()
	ask := domain.Ask{
		ID: id, Kind: kind, Addressee: "human-1", DossierIDs: dossiers, Question: "Choose how to proceed",
		Options: options, Deadline: deadline, TimeoutDefault: timeout, Tier: domain.InboxP1,
		State: domain.AskOpen, OpenedAt: deadline.Add(-time.Hour),
	}
	ev := f.event(domain.EventAskOpened, domain.EntityAsk, ask.ID)
	ev.At = ask.OpenedAt
	f.tx(func(tx store.Tx) error {
		return tx.InsertAsk(f.t.Context(), ask, ev)
	})
}

func (f *ledgerFix) ask(id domain.ID) domain.Ask {
	f.t.Helper()
	var ask domain.Ask
	if err := f.db.View(f.t.Context(), func(r store.Reader) error {
		var err error
		ask, err = r.Ask(f.t.Context(), id)
		return err
	}); err != nil {
		f.t.Fatal(err)
	}
	return ask
}

func (f *ledgerFix) dossierState(id domain.ID) domain.DossierState {
	f.t.Helper()
	var d domain.Dossier
	if err := f.db.View(f.t.Context(), func(r store.Reader) error {
		var err error
		d, err = r.Dossier(f.t.Context(), id)
		return err
	}); err != nil {
		f.t.Fatal(err)
	}
	return d.State
}

func (f *ledgerFix) events(kind domain.EventKind) []domain.AuditRow {
	f.t.Helper()
	var rows []domain.AuditRow
	if err := f.db.View(f.t.Context(), func(r store.Reader) error {
		var err error
		filter := store.AuditFilter{}
		if kind != "" {
			filter.Kinds = []domain.EventKind{kind}
		}
		rows, err = r.Audit(f.t.Context(), filter)
		return err
	}); err != nil {
		f.t.Fatal(err)
	}
	return rows
}

func (f *ledgerFix) hasEvent(id domain.ID) bool {
	f.t.Helper()
	for _, row := range f.events("") {
		if row.EventID == id {
			return true
		}
	}
	return false
}

func (f *ledgerFix) assertTimeoutAudit(t *testing.T, askID domain.ID, reason string, related []domain.ID, dossier domain.ID) {
	t.Helper()
	rows := f.events(domain.EventAskTimedOut)
	if len(rows) != 1 {
		t.Fatalf("timeout events = %+v", rows)
	}
	ev := rows[0]
	if ev.EntityKind != domain.EntityAsk || ev.EntityID != askID || ev.Kind != domain.EventAskTimedOut {
		t.Fatalf("timeout event = %+v", ev)
	}
	if ev.Actor.ID != "l0" || ev.Actor.Kind != domain.PrincipalKernel || ev.Detail.HumanIntervention || ev.Detail.ReasonCode != reason {
		t.Fatalf("timeout actor/reason = %+v", ev)
	}
	if ev.DossierRev != nil || ev.DossierID == nil || *ev.DossierID != dossier || !slices.Equal(ev.Detail.RelatedIDs, related) {
		t.Fatalf("timeout links = dossier %v related %v", ev.DossierID, ev.Detail.RelatedIDs)
	}
	var box []domain.OutboxRow
	if err := f.db.View(t.Context(), func(r store.Reader) error {
		var err error
		box, err = r.Outbox(t.Context(), 0, 100)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	matched := 0
	for _, row := range box {
		if row.Event.Kind != domain.EventAskTimedOut {
			continue
		}
		matched++
		if row.Event.EventID != ev.EventID {
			t.Fatalf("outbox event %s != audit %s", row.Event.EventID, ev.EventID)
		}
	}
	if matched != 1 {
		t.Fatalf("outbox timeout rows = %d", matched)
	}
}

func sweep(t *testing.T, db store.Database, ids domain.IDGenerator, life inbox.Lifecycle, at time.Time) (inbox.TimeoutResult, error) {
	t.Helper()
	var result inbox.TimeoutResult
	err := db.Update(t.Context(), func(tx store.Tx) error {
		var sweepErr error
		result, sweepErr = inbox.New(ids).Timeouts(t.Context(), tx, life, at)
		return sweepErr
	})
	return result, err
}
