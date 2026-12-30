package cli

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/store"
)

func TestShowMatchesOverviewWithoutReadingProjectHistory(t *testing.T) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	db, err := store.OpenSQLite(ctx, filepath.Join(t.TempDir(), "ledger.sqlite"))
	check(err)
	defer db.Close()
	counts := &showReadCounts{Store: db}
	ids := localIDs{"test"}
	svc := kernel.New(db, fixedClock{}, ids, kernel.Config{ReadDB: counts}, nil, nil)
	obj, err := svc.CreateObjective(ctx, testActor, "Example objective", 1)
	check(err)
	kr, err := svc.CreateKeyResult(ctx, testActor, obj.ID, "Example result")
	check(err)

	event := func(kind domain.EventKind, entity domain.EntityKind, id, dossier domain.ID) domain.AuditRow {
		return domain.AuditRow{EventID: ids.NewID(), Kind: kind, EntityKind: entity, EntityID: id, Actor: testActor, At: testTime, DossierID: &dossier}
	}
	create := func(title string, state domain.DossierState, wait domain.WaitingOn, deps ...domain.ID) domain.Dossier {
		t.Helper()
		d, err := svc.CreateDossier(ctx, testActor, domain.DossierDraft{KRID: kr.ID, Owner: testActor.ID,
			Intent: domain.IntentDraft{Title: title, Goal: title}, DependsOn: deps})
		check(err)
		check(db.Update(ctx, func(tx store.Tx) error {
			at := testTime.Add(-time.Minute)
			d.State, d.WaitingOn, d.Rev = state, wait, d.Rev+1
			switch state {
			case domain.DossierParked:
				d.ParkReason = &domain.ParkReason{Kind: domain.ParkSteer, Text: "Pause requested"}
			case domain.DossierDelivered, domain.DossierConfirmed:
				hash := domain.SHA256Hex([]byte(title))
				a := domain.Artifact{SHA256: hash, Type: domain.ArtifactPatch, SchemaVer: 1, CASRef: string(hash), RetentionClass: "normal", SecretScan: "clean"}
				if err := tx.InsertArtifact(ctx, a, event(domain.EventArtifactRecorded, domain.EntityArtifact, domain.ID(hash), d.ID)); err != nil {
					return err
				}
				d.Delivery = &domain.Delivery{ArtifactSHA256: hash, IntentRev: d.Intent.Rev, DeliveredAt: at}
				if state == domain.DossierConfirmed {
					d.ConfirmedAt, d.ConfirmBasis = &at, ptr(domain.ConfirmHuman)
				}
			}
			changed := event(domain.EventDossierStateChanged, domain.EntityDossier, d.ID, d.ID)
			changed.DossierRev = &d.Rev
			if err := tx.UpdateDossier(ctx, d.Rev-1, d, changed); err != nil {
				return err
			}
			run := domain.Run{ID: ids.NewID(), DossierID: &d.ID, Role: domain.RunWorker, NodeID: "node", LeaseEpoch: 1,
				IntentRev: d.Intent.Rev, QueuedAt: at, LeasedAt: &at}
			if state != domain.DossierRunning {
				run.EndedAt, run.Outcome = &at, ptr(domain.RunSucceeded)
			}
			return tx.InsertRun(ctx, run, event(domain.EventRunLeased, domain.EntityRun, run.ID, d.ID))
		}))
		return d
	}

	running := create("Running", domain.DossierRunning, domain.WaitNone)
	waiting := create("Waiting", domain.DossierOpen, domain.WaitDeps, running.ID)
	delivered := create("Delivered", domain.DossierDelivered, domain.WaitHuman)
	parked := create("Parked", domain.DossierParked, domain.WaitNone)
	closed := create("Closed", domain.DossierConfirmed, domain.WaitNone)
	asked := create("Question", domain.DossierOpen, domain.WaitNone)
	_, err = svc.OpenAsk(ctx, testActor, kernel.AskRequest{Kind: domain.AskProductTradeoff, Addressee: testActor.ID,
		DossierIDs: []domain.ID{asked.ID}, RootCauseKey: "question-root", Question: "Which option?", Options: []string{"A", "B"}, Deadline: ptr(testTime.Add(time.Hour))})
	check(err)

	now, err := svc.Now(ctx, testActor.ID)
	check(err)
	op := &operator{l0: svc, actor: testActor, clock: fixedClock{}}
	const note = "Check the second example after the dependency lands"
	_, err = runOperatorArgs(ctx, op, []string{"steer", string(waiting.ID), "--scope", "info", "--note", note})
	check(err)
	show := func(id domain.ID) opResult {
		t.Helper()
		result, err := runOperatorArgs(ctx, op, []string{"show", string(id)})
		check(err)
		return result
	}
	output := func(result opResult, json bool) []byte {
		t.Helper()
		var buf bytes.Buffer
		check(writeOperationOutput(&buf, result, json))
		return buf.Bytes()
	}

	before := make(map[domain.ID][3]int)
	for _, tc := range []struct {
		item domain.Dossier
		why  string
	}{
		{running, "running"}, {waiting, "waiting"}, {delivered, "decision"},
		{parked, "parked"}, {closed, ""}, {asked, "ask"},
	} {
		t.Run(tc.item.DisplayTitle(), func(t *testing.T) {
			view, err := svc.DossierView(ctx, tc.item.ID)
			check(err)
			want := encodeDossier(view)
			index := slices.IndexFunc(now.Status, func(line domain.StatusLine) bool { return line.DossierID == tc.item.ID })
			if index >= 0 {
				want.Status = &now.Status[index]
			}
			if (want.Status == nil) != (tc.why == "") || want.Status != nil && want.Status.Why != tc.why {
				t.Fatalf("overview did not produce the expected %q line: %+v", tc.why, want.Status)
			}
			if tc.item.ID == waiting.ID && (len(want.Status.WaitsFor) != 1 || want.Status.WaitsFor[0].DossierID != running.ID) {
				t.Fatalf("overview omitted the dependency: %+v", want.Status)
			}
			counts.rows = [3]int{}
			got := show(tc.item.ID)
			if tc.item.ID == waiting.ID && !strings.Contains(got.text, fmt.Sprintf("%s  %s — %s", testTime.Format(time.RFC3339), testActor, note)) {
				t.Errorf("show omitted the note: %s", got.text)
			}
			before[tc.item.ID] = counts.rows
			for _, json := range []bool{false, true} {
				expected := opResult{data: want, text: formatDossierViewMode(want, testTime, false)}
				if got, want := output(got, json), output(expected, json); !bytes.Equal(got, want) {
					t.Fatalf("json=%t\ngot  %s\nwant %s", json, got, want)
				}
			}
		})
	}
	for i := range 6 {
		create(fmt.Sprintf("Unrelated item %d", i), domain.DossierConfirmed, domain.WaitNone)
	}
	for _, item := range []domain.Dossier{running, waiting, delivered, parked, closed, asked} {
		counts.rows = [3]int{}
		show(item.ID)
		if counts.rows != before[item.ID] {
			t.Errorf("%s: doubling the project changed dossier, run, and audit rows read from %v to %v", item.DisplayTitle(), before[item.ID], counts.rows)
		}
	}
	t.Logf("waiting item's dossier, run, and audit rows before and after doubling: %v", before[waiting.ID])
}

type showReadCounts struct {
	store.Store
	rows [3]int
}

func (c *showReadCounts) View(ctx context.Context, read func(store.Reader) error) error {
	return c.Store.View(ctx, func(r store.Reader) error { return read(showCountingReader{r, &c.rows}) })
}

type showCountingReader struct {
	store.Reader
	rows *[3]int
}

func (r showCountingReader) Dossier(ctx context.Context, id domain.ID) (domain.Dossier, error) {
	d, err := r.Reader.Dossier(ctx, id)
	if err == nil {
		r.rows[0]++
	}
	return d, err
}

func (r showCountingReader) Dossiers(ctx context.Context) ([]domain.Dossier, error) {
	rows, err := r.Reader.Dossiers(ctx)
	r.rows[0] += len(rows)
	return rows, err
}

func (r showCountingReader) Runs(ctx context.Context, id *domain.ID) ([]domain.Run, error) {
	rows, err := r.Reader.Runs(ctx, id)
	r.rows[1] += len(rows)
	return rows, err
}

func (r showCountingReader) Audit(ctx context.Context, filter store.AuditFilter) ([]domain.AuditRow, error) {
	rows, err := r.Reader.Audit(ctx, filter)
	r.rows[2] += len(rows)
	return rows, err
}
