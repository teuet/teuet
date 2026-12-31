package cli

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/store"
)

// Stop at the first wait for more events, so silence is tested without a timer.
type newsLedger struct {
	store.Database
	cancel context.CancelFunc
}

func (db *newsLedger) Wait(ctx context.Context, cursor int64) error {
	db.cancel()
	return ctx.Err()
}

func TestCheckNews(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		queued, reopened, approved bool
	}{
		{name: "approved after rejection", approved: true},
		{name: "reopened and approved", reopened: true, approved: true, queued: true},
		{name: "reopened and waiting", reopened: true, queued: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db, err := store.OpenSQLite(ctx, ":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			ledger := &newsLedger{Database: db}
			clock := &stepClock{at: time.Date(2030, 5, 1, 9, 0, 0, 0, time.UTC)}
			ids := localIDs{"alice"}
			svc := kernel.New(ledger, clock, ids, kernel.Config{}, nil, nil)
			person := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
			supervisor := domain.Principal{ID: person.ID, Kind: domain.PrincipalL3}
			repo, err := svc.RegisterRepository(ctx, person, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			d, err := svc.CreateDossier(ctx, person, domain.DossierDraft{
				Owner: person.ID, RepoTargets: []domain.RepoTarget{{RepoID: repo.ID}},
				Intent: domain.IntentDraft{Goal: "Check pagination", Acceptance: []domain.Check{{ID: "pages", Kind: domain.CheckProbe, Required: true, Spec: "go test ./pages"}}},
			})
			if err != nil {
				t.Fatal(err)
			}
			cursor, err := svc.LatestCursor(ctx)
			if err != nil {
				t.Fatal(err)
			}
			news := func() string {
				t.Helper()
				wait, cancel := context.WithCancel(ctx)
				defer cancel()
				ledger.cancel = cancel
				result, err := svc.WaitInbox(wait, supervisor, kernel.WaitInboxRequest{Cursor: cursor})
				if err != nil {
					t.Fatal(err)
				}
				cursor = result.Cursor
				return waitLines(result)
			}
			event := func(kind domain.EventKind, entity domain.EntityKind, id domain.ID) domain.AuditRow {
				ev := domain.AuditRow{EventID: ids.NewID(), Kind: kind, EntityKind: entity, EntityID: id,
					DossierID: &d.ID, Actor: person, At: clock.at}
				if entity == domain.EntityDossier && kind != domain.EventDossierReopened {
					ev.DossierRev = &d.Rev
				}
				return ev
			}
			const reason = "Empty page loops"
			err = db.Update(ctx, func(tx store.Tx) error {
				for _, name := range []string{"first", "second"} {
					a := domain.Artifact{SHA256: domain.SHA256Hex([]byte(name)), Type: domain.ArtifactCommit, SchemaVer: 1, Size: 1, SecretScan: domain.ScanClean}
					if err := tx.InsertArtifact(ctx, a, event(domain.EventArtifactRecorded, domain.EntityArtifact, domain.ID(a.SHA256))); err != nil {
						return err
					}
				}
				if tc.reopened {
					d.Intent.Rev++
					ev := event(domain.EventDossierReopened, domain.EntityDossier, d.ID)
					ev.Detail.ReasonCode = reason
					if err := tx.AppendEvent(ctx, ev); err != nil {
						return err
					}
				} else {
					v := domain.Verdict{ID: ids.NewID(), DossierID: d.ID, IntentRev: d.Intent.Rev,
						ArtifactSHA256: domain.SHA256Hex([]byte("first")), CreatedAt: clock.at, Principal: person,
						Decision: domain.DecisionReject, Provenance: domain.VerdictHuman, Reason: reason, IdempotencyKey: "first"}
					if err := tx.InsertVerdict(ctx, v, event(domain.EventVerdictRecorded, domain.EntityVerdict, v.ID)); err != nil {
						return err
					}
				}
				d.State = domain.DossierRunning
				d.Rev++
				return tx.UpdateDossier(ctx, d.Rev-1, d, event(domain.EventDossierStateChanged, domain.EntityDossier, d.ID))
			})
			if err != nil {
				t.Fatal(err)
			}
			var asked domain.Ask
			if tc.reopened {
				// A question on this item first tells the supervisor about the reopening.
				asked, err = svc.OpenAsk(ctx, person, kernel.AskRequest{DossierIDs: []domain.ID{d.ID}, Addressee: person.ID,
					Kind: domain.AskFieldAcceptance, Question: "Which page?", Options: []string{"first", "last"}})
				if err != nil {
					t.Fatal(err)
				}
			}
			if got := news(); !strings.Contains(got, reason) || !strings.Contains(got, "by alice") {
				t.Fatalf("first news missing reason or author: %q", got)
			}
			if tc.reopened {
				_, err = svc.AnswerAsk(ctx, person, kernel.AskAnswer{AskID: asked.ID, Option: "first"})
				if err != nil {
					t.Fatal(err)
				}
			}
			view, err := svc.DossierView(ctx, d.ID)
			if err != nil {
				t.Fatal(err)
			}
			d = view.Dossier
			clock.at = clock.at.Add(time.Minute)
			start, expires := clock.at, clock.at.Add(time.Hour)
			run := domain.Run{ID: ids.NewID(), Kind: domain.KindItem, Role: domain.RunVerifier, DossierID: &d.ID, IntentRev: d.Intent.Rev, QueuedAt: start}
			err = db.Update(ctx, func(tx store.Tx) error {
				d.State = domain.DossierDelivered
				d.Rev++
				d.Delivery = &domain.Delivery{ArtifactSHA256: domain.SHA256Hex([]byte("second")), IntentRev: d.Intent.Rev, DeliveredAt: start}
				ev := event(domain.EventDossierStateChanged, domain.EntityDossier, d.ID)
				ev.Detail.ReasonCode, ev.Detail.ArtifactHashes = "run_receipt", []domain.Hash{d.Delivery.ArtifactSHA256}
				if err := tx.UpdateDossier(ctx, d.Rev-1, d, ev); err != nil {
					return err
				}
				if tc.approved {
					v := domain.Verdict{ID: ids.NewID(), DossierID: d.ID, IntentRev: d.Intent.Rev,
						ArtifactSHA256: d.Delivery.ArtifactSHA256, CreatedAt: start, Principal: person,
						Decision: domain.DecisionApprove, Provenance: domain.VerdictHuman, IdempotencyKey: "second"}
					ev := event(domain.EventVerdictRecorded, domain.EntityVerdict, v.ID)
					ev.Actor, ev.Detail.ReasonCode = supervisor, dispatch.SeenByL3Code
					if err := tx.InsertVerdict(ctx, v, ev); err != nil {
						return err
					}
				}
				ev = event(domain.EventRunQueued, domain.EntityRun, run.ID)
				if !tc.queued {
					run.NodeID, run.LeaseEpoch, run.LeasedAt, run.LeaseExpiresAt = "node-alice", 1, &start, &expires
					ev.Kind, ev.Detail.ArtifactHashes = domain.EventRunLeased, []domain.Hash{d.Delivery.ArtifactSHA256}
				}
				return tx.InsertRun(ctx, run, ev)
			})
			if err != nil {
				t.Fatal(err)
			}
			cursor, err = svc.LatestCursor(ctx)
			if err != nil {
				t.Fatal(err)
			}
			clock.at = start.Add(31 * time.Minute)
			detect := func(waits map[domain.ID]domain.DossierWait) {
				t.Helper()
				if err := db.Update(ctx, func(tx store.Tx) error {
					_, err := audit.New(ids).RunDetectors(ctx, tx, nil, waits, nil, clock.at)
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			detect(map[domain.ID]domain.DossierWait{run.ID: {LeaseCause: domain.WaitQueueTurn}})
			if got := news(); got != "" {
				t.Errorf("check woke the supervisor: %q", got)
			}
			line, err := svc.DossierStatus(ctx, person.ID, d.ID)
			if err != nil {
				t.Fatal(err)
			}
			view, err = svc.DossierView(ctx, d.ID)
			if err != nil {
				t.Fatal(err)
			}
			if tc.approved && (line.Return != nil || view.Return != nil) {
				t.Errorf("approved delivery still shows a return: %+v / %+v", line.Return, view.Return)
			}
			alert := "Check for "
			if tc.queued {
				alert = "Queued verifier"
			}
			if !strings.Contains(statusText(*line, clock.at), alert) {
				t.Errorf("missing check alert: %+v", line)
			}
			if tc.queued {
				detect(map[domain.ID]domain.DossierWait{run.ID: {WaitingOn: domain.WaitNode, LeaseCause: domain.WaitPool}})
			} else {
				clock.at = expires
				detect(nil)
			}
			if got := news(); !strings.Contains(got, alert) || strings.Contains(got, reason) {
				t.Errorf("check without a live runner: %q", got)
			}
			if !tc.queued {
				p := domain.ProbeResult{ID: ids.NewID(), DossierID: d.ID, IntentRev: d.Intent.Rev, RunID: run.ID,
					DeliverySHA256: d.Delivery.ArtifactSHA256, EvidenceSHA256: d.Delivery.ArtifactSHA256, Result: domain.VerificationFail, CheckID: "pages", RecordedAt: clock.at}
				err = db.Update(ctx, func(tx store.Tx) error {
					return tx.InsertProbeResult(ctx, p, event(domain.EventProbeRecorded, domain.EntityProbe, p.ID))
				})
				if err != nil {
					t.Fatal(err)
				}
				if got := news(); !strings.Contains(got, "pages") || strings.Contains(got, reason) {
					t.Errorf("failed check news: %q", got)
				}
			}
			if !tc.approved {
				v := domain.Verdict{ID: ids.NewID(), DossierID: d.ID, IntentRev: d.Intent.Rev, ArtifactSHA256: d.Delivery.ArtifactSHA256,
					Decision: domain.DecisionReject, Reason: "Last page missing", Provenance: domain.VerdictAgent,
					Principal: domain.Principal{ID: ids.NewID(), Kind: domain.PrincipalRun}, CreatedAt: clock.at, IdempotencyKey: "new rejection"}
				err = db.Update(ctx, func(tx store.Tx) error {
					ev := event(domain.EventVerdictRecorded, domain.EntityVerdict, v.ID)
					ev.Actor, ev.Detail.ReasonCode = v.Principal, dispatch.ReviewDispositionCode
					if err := tx.InsertVerdict(ctx, v, ev); err != nil {
						return err
					}
					d.State = domain.DossierRunning
					d.Rev++
					return tx.UpdateDossier(ctx, d.Rev-1, d, event(domain.EventDossierStateChanged, domain.EntityDossier, d.ID))
				})
				if err != nil {
					t.Fatal(err)
				}
				if got := news(); !strings.Contains(got, v.Reason) || strings.Contains(got, reason) {
					t.Errorf("new rejection news: %q", got)
				}
			}
			_, err = svc.OpenAsk(ctx, person, kernel.AskRequest{DossierIDs: []domain.ID{d.ID}, Addressee: person.ID,
				Kind: domain.AskFieldAcceptance, Question: "Include the last page?", Options: []string{"yes", "no"}})
			if err != nil {
				t.Fatal(err)
			}
			if got := news(); !strings.Contains(got, "Include the last page?") || strings.Contains(got, reason) || strings.Contains(got, "Last page missing") {
				t.Errorf("new question repeated old news or was missing: %q", got)
			}
		})
	}
}
