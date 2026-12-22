package kernel

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
)

func TestWaitTimeNamesInstant(t *testing.T) {
	f := newWaitFixture(t)
	d := f.create()
	at := f.clock.at.Add(time.Hour)
	f.steer(d, domain.SteerPark, domain.SteerPayload{Park: &domain.ParkReason{
		Text: "Maintenance window", ReactivateWhen: &at,
	}})
	equal(t, "stored time wait", string(f.dossier(d.ID).WaitingOn), "time")
	w, _ := nowWait(t, f, d.ID)
	if w.Detail == nil || !strings.Contains(w.Detail.Token, utc(at).Format(time.RFC3339Nano)) ||
		!strings.Contains(w.Detail.Token, "Maintenance window") {
		t.Fatalf("time wait = %+v, detail = %+v", w, w.Detail)
	}
}

func TestWaitExternalNamesCause(t *testing.T) {
	t.Run("outside dependency", func(t *testing.T) {
		f := newWaitFixture(t)
		d := f.create("upstream-release")
		w, _ := nowWait(t, f, d.ID)
		equal(t, "external wait", string(w.WaitingOn), "external")
		if w.Detail == nil || w.Detail.Ref != "upstream-release" {
			t.Fatalf("outside dependency detail = %+v", w.Detail)
		}
		d.WaitingOn = domain.WaitDeps
		legacy := dossierWaits([]domain.Dossier{d}, nil, nil, nil, nil)[0]
		equal(t, "legacy outside wait", string(legacy.WaitingOn), "external")
		if legacy.Detail == nil || legacy.Detail.Ref != "upstream-release" || secondaryWaitDetail(t, legacy) != (domain.WaitDetail{}) {
			t.Fatalf("legacy outside wait = %+v", legacy)
		}
	})
	t.Run("external check", func(t *testing.T) {
		f := newWaitFixture(t)
		d := f.create()
		f.steer(d, domain.SteerPark, domain.SteerPayload{Park: &domain.ParkReason{
			Kind: "external", Text: "Registry review",
		}})
		w, _ := nowWait(t, f, d.ID)
		equal(t, "external wait", string(w.WaitingOn), "external")
		if w.Detail == nil || w.Detail.Token != "Registry review" {
			t.Fatalf("external check detail = %+v", w.Detail)
		}
	})
}

func TestKnownHoldNotMaskedByExternal(t *testing.T) {
	f := newWaitFixture(t)
	dep := f.create()
	d := f.create(dep.ID, "upstream-release")
	w, _ := nowWait(t, f, d.ID)
	equal(t, "known dependency wins", w.WaitingOn, domain.WaitDeps)
	if w.Detail == nil || w.Detail.Ref != dep.ID ||
		secondaryWaitDetail(t, w).Ref != "upstream-release" {
		t.Fatalf("ordered wait detail = %+v", w.Detail)
	}
	asked := f.create("upstream-review")
	ask := unwrap(f.svc.OpenAsk(t.Context(), owner, askRequest(asked)))(t)
	w, _ = nowWait(t, f, asked.ID)
	equal(t, "decision wins", w.WaitingOn, domain.WaitHuman)
	if w.Detail == nil || w.Detail.Ref != ask.ID || secondaryWaitDetail(t, w).Ref != "upstream-review" {
		t.Fatalf("decision detail = %+v, secondary = %+v", w.Detail, secondaryWaitDetail(t, w))
	}

	quota := f.create()
	quota = unwrap(write(t.Context(), f.svc.(*service), owner, func(c command) (domain.Dossier, error) {
		return c.setWaiting(quota, domain.WaitQuota, "quota_exhausted")
	}))(t)
	at := f.clock.at.Add(time.Hour)
	f.steer(quota, domain.SteerPark, domain.SteerPayload{Park: &domain.ParkReason{
		Text: "Maintenance window", ReactivateWhen: &at,
	}})
	w, _ = nowWait(t, f, quota.ID)
	equal(t, "quota wins", w.WaitingOn, domain.WaitQuota)
	if w.Detail == nil || w.Detail.Token != "quota_exhausted" ||
		!strings.Contains(secondaryWaitDetail(t, w).Token, at.Format(time.RFC3339Nano)) {
		t.Fatalf("quota detail = %+v, secondary = %+v", w.Detail, secondaryWaitDetail(t, w))
	}

	escalated := f.create("upstream-audit")
	unwrap(write(t.Context(), f.svc.(*service), owner, func(c command) (domain.Dossier, error) {
		return c.setWaiting(escalated, domain.WaitL3, "review_required")
	}))(t)
	w, _ = nowWait(t, f, escalated.ID)
	equal(t, "escalation wins", w.WaitingOn, domain.WaitL3)
	if w.Detail == nil || w.Detail.Token != "review_required" || secondaryWaitDetail(t, w).Ref != "upstream-audit" {
		t.Fatalf("escalation detail = %+v, secondary = %+v", w.Detail, secondaryWaitDetail(t, w))
	}
}

func TestTimedParkPreservesKnownHolds(t *testing.T) {
	t.Run("new", func(t *testing.T) {
		f := newWaitFixture(t)
		at := f.clock.at.Add(time.Hour)
		dep := f.create()
		blocked := f.create("outside", dep.ID)
		asked := f.create()
		ask := unwrap(f.svc.OpenAsk(t.Context(), owner, askRequest(asked)))(t)
		for _, d := range []domain.Dossier{blocked, asked} {
			f.steer(f.dossier(d.ID), domain.SteerPark, domain.SteerPayload{Park: &domain.ParkReason{
				Text: "Maintenance", ReactivateWhen: &at,
			}})
		}
		assertTimedParkHold(t, f, blocked.ID, domain.WaitDeps, dep.ID, "open", at)
		assertTimedParkHold(t, f, asked.ID, domain.WaitHuman, ask.ID, string(ask.Kind), at)
	})
	t.Run("schema 5 upgrade", func(t *testing.T) {
		ctx := t.Context()
		path := filepath.Join(t.TempDir(), "ledger.db")
		raw := unwrap(sql.Open("sqlite", path))(t)
		defer raw.Close()
		for _, name := range []string{
			"0001_baseline.sql", "0002_node_upgrade.sql", "0003_l3_journal.sql",
			"0004_instruction_drift.sql", "0005_l3_switch.sql",
		} {
			script := unwrap(os.ReadFile(filepath.Join("..", "store", "migrations", name)))(t)
			unwrap(raw.ExecContext(ctx, string(script)))(t)
		}
		clock := &manualClock{at: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)}
		at := clock.at.Add(time.Hour)
		unwrap(raw.ExecContext(ctx, `
			CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY) STRICT;
			INSERT INTO schema_migrations VALUES (1),(2),(3),(4),(5);
			INSERT INTO objectives (id,title,priority,created_by,created_at) VALUES ('o','Objective',1,'alice',?1);
			INSERT INTO key_results (id,objective_id,title,paused,created_by,created_at)
				VALUES ('kr','o','Result',0,'alice',?1);
			INSERT INTO dossiers (id,kr_id,owner,rev,intent_rev,intent_goal,acceptance_json,intent_sha256,weight,
				repo_targets_json,state,waiting_on,attempts_json,rework_count,policy_pack_ver,approach,
				created_by,created_by_kind,created_at,last_event_at)
			SELECT value,'kr','alice',1,1,'Goal','[]',printf('%064d',0),'standard','[]','open','none','[]',0,'v1','',
				'alice','human',?1,?1 FROM json_each('["upstream","blocked","asked","answered","withdrawn","notice"]');
			UPDATE dossiers SET state='parked',park_kind='steer',park_text='Maintenance',reactivate_when=?2
				WHERE id <> 'upstream';
			INSERT INTO dossier_dependencies VALUES ('blocked','outside'),('blocked','upstream');
			INSERT INTO asks (id,kind,addressee,root_cause_key,question,options_json,deadline,
				timeout_default,tier,state,opened_at,closed_at,answer_option)
			VALUES
				('ask','irreversible_risk','alice',NULL,'Proceed?','["yes","no"]',?1,
					'keep_waiting','P1','timed_out',?1,?1,NULL),
				('other-question','irreversible_risk','alice',NULL,'Deploy?','["yes","no"]',?2,
					'keep_waiting','P1','answered',?3,?3,'yes'),
				('answer','irreversible_risk','alice',NULL,'Proceed?','["yes","no"]',?2,
					'keep_waiting','P1','answered',?3,?3,'yes'),
				('withdrawal','irreversible_risk','alice',NULL,'Proceed?','["yes","no"]',?2,
					'keep_waiting','P1','withdrawn',?3,?3,NULL),
				('notice','irreversible_risk','alice',?4,'Proceed?','["yes","no"]',?1,
					'keep_waiting','P1','timed_out',?1,?1,NULL);
			INSERT INTO ask_dossiers VALUES ('ask','asked'),('ask','answered'),('ask','withdrawn'),
				('other-question','asked'),('answer','answered'),('withdrawal','withdrawn'),('notice','notice');
		`, clock.at.UnixMicro(), at.UnixMicro(), clock.at.Add(time.Minute).UnixMicro(),
			domain.RelayedSpotCheckAskPrefix+"example"))(t)
		check(t, raw.Close())

		db := unwrap(store.OpenSQLite(ctx, path))(t)
		t.Cleanup(func() { check(t, db.Close()) })
		if version := unwrap(store.SQLiteSchemaVersion(ctx, path))(t); version < 6 {
			t.Fatalf("schema version = %d, want at least 6", version)
		}
		f := &fixture{t: t, store: db, clock: clock, svc: New(db, clock, &sequentialIDs{}, Config{}, nil, nil)}
		assertTimedParkHold(t, f, "blocked", domain.WaitDeps, "upstream", "open", at)
		assertTimedParkHold(t, f, "asked", domain.WaitHuman, "ask", "irreversible_risk", at)
		for _, id := range []domain.ID{"answered", "withdrawn", "notice"} {
			w, _ := nowWait(t, f, id)
			view := unwrap(f.svc.DossierView(ctx, id))(t)
			for _, wait := range []*domain.DossierWait{&w, view.Wait} {
				if wait == nil || string(wait.WaitingOn) != "time" || wait.Detail == nil ||
					wait.Detail.Token != "Maintenance until "+at.Format(time.RFC3339Nano) {
					t.Fatalf("%s wait = %+v, want only the time cause", id, wait)
				}
				equal(t, "secondary cause", secondaryWaitDetail(t, *wait), domain.WaitDetail{})
			}
		}
		for _, id := range []domain.ID{"blocked", "asked", "answered", "withdrawn", "notice"} {
			equal(t, "stored wait after queries", f.dossier(id).WaitingOn, domain.WaitNone)
		}
	})
}

func assertTimedParkHold(t *testing.T, f *fixture, id domain.ID, kind domain.WaitingOn, ref domain.ID, token string, at time.Time) {
	t.Helper()
	w, _ := nowWait(t, f, id)
	view := unwrap(f.svc.DossierView(t.Context(), id))(t)
	for _, wait := range []*domain.DossierWait{&w, view.Wait} {
		if wait == nil || wait.WaitingOn != kind || wait.Detail == nil ||
			wait.Detail.Ref != ref || wait.Detail.Token != token || wait.DetailUnavailable != "" {
			t.Fatalf("%s wait = %+v, want %s with %s (%s)", id, wait, kind, ref, token)
		}
		equal(t, "secondary time cause", secondaryWaitDetail(t, *wait).Token, "Maintenance until "+at.Format(time.RFC3339Nano))
	}
}

func newWaitFixture(t *testing.T) *fixture {
	t.Helper()
	db := unwrap(store.OpenSQLite(t.Context(), ":memory:"))(t)
	t.Cleanup(func() { check(t, db.Close()) })
	clock := &manualClock{at: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)}
	ids := &sequentialIDs{}
	svc := New(db, clock, ids, Config{}, steer.New(ids), nil)
	o := unwrap(svc.CreateObjective(t.Context(), owner, "Objective", 2))(t)
	kr := unwrap(svc.CreateKeyResult(t.Context(), owner, o.ID, "Result"))(t)
	return &fixture{t: t, store: db, clock: clock, svc: svc, kr: kr}
}

func secondaryWaitDetail(t *testing.T, w domain.DossierWait) domain.WaitDetail {
	t.Helper()
	var decoded struct {
		SecondaryDetail domain.WaitDetail `json:"secondary_detail"`
	}
	data := unwrap(json.Marshal(w))(t)
	check(t, json.Unmarshal(data, &decoded))
	return decoded.SecondaryDetail
}
