package metrics_test

import (
	"context"
	"fmt"
	"os"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/metrics"
	"github.com/teuet/teuet/internal/store"
)

func TestEfficiencyItemElapsed(t *testing.T) {
	t0 := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	at := func(sec int) time.Time { return t0.Add(time.Duration(sec) * time.Second) }
	window := domain.TimeRange{From: at(20), To: at(40)}
	rd := &reader{}
	reporter := metrics.New(&snapshot{reader: rd}, &fixedClock{at: at(50)}, 0)
	addRun := func(id domain.ID, role domain.RunRole, start, end int) *domain.Run {
		run := domain.Run{ID: domain.ID(fmt.Sprint(len(rd.runs))), DossierID: &id, Role: role,
			QueuedAt: at(start - 1), LeasedAt: new(at(start)), EndedAt: new(at(end))}
		rd.runs = append(rd.runs, run)
		return &rd.runs[len(rd.runs)-1]
	}

	// The first worker starts before the selected window. Both current worker rounds,
	// overlapping checks, and the tail of the merge are clipped or shared as needed.
	id := domain.ID("reopened")
	rd.dossiers = append(rd.dossiers, confirmed(id, at(42), domain.ConfirmProbe))
	rd.events = append(rd.events,
		domain.AuditRow{Kind: domain.EventDossierStateChanged, DossierID: &id, At: at(25),
			Detail: domain.EventDetail{Changes: []domain.FieldChange{{Field: "state", After: []byte(`"confirmed"`)}}}},
		domain.AuditRow{Kind: domain.EventDossierReopened, DossierID: &id, At: at(29)},
		domain.AuditRow{Kind: domain.EventDossierStateChanged, DossierID: &id, At: at(42),
			Detail: domain.EventDetail{ReasonCode: "acceptance_satisfied"}},
	)
	addRun(id, domain.RunWorker, 5, 9)
	addRun(id, domain.RunWorker, 11, 14)
	addRun(id, domain.RunVerifier, 8, 15)
	addRun(id, domain.RunVerifier, 13, 16)
	addRun(id, domain.RunReviewer, 12, 18)
	addRun(id, domain.RunMerge, 17, 20)
	addRun(id, domain.RunMerge, 22, 50).EndedAt = nil
	addRun(id, domain.RunReviewer, 20, 22).TriggerKind = string(domain.TriggerRandomSample)
	addRun(id, domain.RunAuditor, 20, 22)
	addRun(id, domain.RunCoordinator, 20, 22)
	addRun(id, domain.RunWorker, 30, 40)
	addRun(id, domain.RunWorker, 1, 4).ShadowProposalID = new(domain.ID("proposal"))

	missing := domain.ID("no-worker-start")
	rd.dossiers = append(rd.dossiers, confirmed(missing, at(26), domain.ConfirmHuman))
	addRun(missing, domain.RunWorker, 10, 11).LeasedAt = nil
	addRun(missing, domain.RunWorker, 27, 28)

	read := func(w domain.TimeRange) domain.ItemElapsed {
		t.Helper()
		rd.runReads = 0
		v, err := reporter.Efficiency(t.Context(), w)
		if err != nil {
			t.Fatal(err)
		}
		if v.ItemElapsed == nil {
			t.Fatal("missing item elapsed time")
		}
		if rd.runReads != 1 {
			t.Fatalf("run queries = %d, want one for the shared snapshot", rd.runReads)
		}
		return *v.ItemElapsed
	}
	check := func(r domain.Reading[float64], want float64) {
		t.Helper()
		if r.Value == nil || *r.Value != want {
			t.Errorf("reading = %+v, want %g", r, want)
		}
	}
	report := read(window)
	if current := report.Current; current.Confirmed != 2 || current.Measured != 1 || current.P90Seconds.Value != nil || current.P90Seconds.Unavailable == "" {
		t.Fatalf("current = %+v", current)
	}
	check(report.Current.MedianSeconds, 20)
	parts := []domain.ItemElapsedPart{
		{Name: "waiting", MedianSeconds: 2, TotalSeconds: 2},
		{Name: "writing", MedianSeconds: 7, TotalSeconds: 7},
		{Name: "checks", MedianSeconds: 4, TotalSeconds: 4},
		{Name: "review", MedianSeconds: 2, TotalSeconds: 2},
		{Name: "landing", MedianSeconds: 5, TotalSeconds: 5},
	}
	if !reflect.DeepEqual(report.Current.Parts, parts) {
		t.Fatalf("parts = %+v, want %+v", report.Current.Parts, parts)
	}
	if p := report.Prior; p == nil || p.Confirmed != 0 || p.MedianSeconds.Value != nil || p.MedianSeconds.Unavailable == "" || len(p.Parts) != 0 {
		t.Fatalf("empty prior = %+v", p)
	}
	if open := read(domain.TimeRange{From: window.From}); open.Prior != nil || open.PriorUnavailable == "" || open.Current.Confirmed != 2 {
		t.Fatalf("open window = %+v", open)
	}

	// Confirmations at the join belong only to the selected window. Put nine
	// more measurements there so nearest rank differs from the maximum.
	for i := range 10 {
		id := domain.ID(fmt.Sprintf("measured-%d", i))
		end := 20
		if i == 9 {
			end = 19
		}
		rd.dossiers = append(rd.dossiers, confirmed(id, at(end), domain.ConfirmProbe))
		addRun(id, domain.RunWorker, end-i-1, end)
	}
	report = read(window)
	if report.Current.Confirmed != 11 || report.Current.Measured != 10 || report.Prior.Confirmed != 1 {
		t.Fatalf("window membership = %+v (prior %+v)", report.Current, report.Prior)
	}
	check(report.Current.MedianSeconds, 5.5)
	check(report.Current.P90Seconds, 9)
	check(report.Prior.MedianSeconds, 10)
}

func TestEfficiencyItemElapsedLiveSize(t *testing.T) {
	if os.Getenv("TEUET_PERF") != "1" {
		t.Skip("set TEUET_PERF=1 to check the elapsed time budget")
	}
	db := openPriorLedger(t)
	ctx := t.Context()
	end := time.Date(2026, 2, 2, 0, 0, 0, 0, time.UTC)
	win := domain.TimeRange{From: end.Add(-24 * time.Hour), To: end}
	at := end.Add(-time.Minute)
	actor := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	hash := domain.Hash(strings.Repeat("b", 64))
	event := func(id domain.ID, kind domain.EventKind, entity domain.EntityKind, entityID, item domain.ID) domain.AuditRow {
		row := domain.AuditRow{EventID: id, Kind: kind, EntityKind: entity, EntityID: entityID, Actor: actor, At: at}
		if item != "" {
			row.DossierID = &item
		}
		if entity == domain.EntityDossier {
			row.DossierRev = new(domain.Revision(1))
		}
		return row
	}
	if err := db.Update(ctx, func(tx store.Tx) error {
		artifact := domain.Artifact{SHA256: hash, Type: domain.ArtifactCommit, SchemaVer: 1, CASRef: "cas:sha256:" + string(hash), RetentionClass: "delivery", SecretScan: domain.ScanClean}
		if err := tx.InsertArtifact(ctx, artifact, event("artifact", domain.EventArtifactRecorded, domain.EntityArtifact, domain.ID(hash), "")); err != nil {
			return err
		}
		for i := range 2500 {
			id := domain.ID(fmt.Sprintf("item-%d", i))
			d := confirmed(id, at, domain.ConfirmProbe)
			d.KRID, d.Owner, d.Rev, d.WaitingOn = "kr-prior", actor.ID, 1, domain.WaitNone
			d.Intent = domain.Intent{Rev: 1, IntentDraft: domain.IntentDraft{Goal: "Deliver " + string(id)}, SHA256: hash}
			d.Delivery = &domain.Delivery{ArtifactSHA256: hash, IntentRev: 1, DeliveredAt: at}
			d.CreatedBy, d.CreatedAt, d.LastEventAt = actor, at.Add(-time.Hour), at
			e := event("confirm-"+id, domain.EventDossierStateChanged, domain.EntityDossier, id, id)
			e.Detail.ReasonCode = "acceptance_satisfied"
			if err := tx.InsertDossier(ctx, d, e); err != nil {
				return err
			}
			for j, role := range []domain.RunRole{domain.RunWorker, domain.RunVerifier, domain.RunReviewer, domain.RunMerge, domain.RunAuditor} {
				if j == 4 && i >= 2000 {
					break
				}
				runID := domain.ID(fmt.Sprintf("%s-run-%d", id, j))
				start := at.Add(time.Duration(j-5) * time.Minute)
				run := domain.Run{ID: runID, DossierID: &id, Role: role, Runtime: "local", NodeID: "node-a", LeaseEpoch: 1, IntentRev: 1,
					QueuedAt: start, LeasedAt: &start, EndedAt: new(start.Add(30 * time.Second)), Outcome: new(domain.RunSucceeded)}
				if err := tx.InsertRun(ctx, run, event("end-"+runID, domain.EventRunCompleted, domain.EntityRun, runID, id)); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	runtime.GC() // Keep allocations from seeding the ledger outside the measured read.
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	started := time.Now()
	view, err := metrics.New(db, &fixedClock{at: end}, 0).Efficiency(ctx, win)
	elapsed := time.Since(started)
	if err != nil || elapsed >= time.Second {
		t.Fatalf("efficiency took %s: %v", elapsed, err)
	}
	if view.ItemElapsed.Current.Measured != 2500 {
		t.Fatalf("measured %d items, want 2500", view.ItemElapsed.Current.Measured)
	}
	t.Logf("efficiency over 2,500 items and 12,000 runs took %s", elapsed)
}
