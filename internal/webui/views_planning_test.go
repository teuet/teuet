package webui_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/webui"
)

func planningValue[T any](t *testing.T, value T, err error) T {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func TestWorkPlanningFields(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, err := store.OpenSQLite(ctx, filepath.Join(t.TempDir(), "ledger.sqlite"))
	db = planningValue(t, db, err)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { check(db.Close()) })
	clock := coldClock{time.Date(2030, 1, 10, 12, 0, 0, 0, time.UTC)}
	seq := 0
	ids := coldIDs(func() domain.ID {
		seq++
		return domain.ID(fmt.Sprintf("entry-%d", seq))
	})
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	svc := kernel.New(db, clock, ids, kernel.Config{}, steer.New(ids), nil)
	backend, err := api.NewServer(api.Config{Service: svc, LocalOwner: &alice, WebUI: webui.Handler()})
	h := planningValue(t, backend, err).Handler(api.TransportUnix)
	for _, id := range []domain.ID{"alice", "bob"} {
		_, err := svc.UpsertMember(ctx, alice, kernel.UpsertMemberRequest{MemberID: id})
		check(err)
	}
	obj, err := svc.CreateObjective(ctx, alice, "Improve release checks", 1)
	obj = planningValue(t, obj, err)
	kr, err := svc.CreateKeyResult(ctx, alice, obj.ID, "Cover release paths")
	kr = planningValue(t, kr, err)
	unset, err := svc.CreateKeyResult(ctx, alice, obj.ID, "Keep existing checks")
	unset = planningValue(t, unset, err)
	item := func(kr domain.ID, goal string) domain.Dossier {
		d, err := svc.CreateDossier(ctx, alice, domain.DossierDraft{
			KRID: kr, Owner: alice.ID, Intent: domain.IntentDraft{Goal: goal},
		})
		return planningValue(t, d, err)
	}
	checked, err := svc.CreateKeyResult(ctx, alice, obj.ID, "Check what closed", domain.GoalFields{Recheck: new("100")})
	checked = planningValue(t, checked, err)
	check(db.Update(ctx, func(tx store.Tx) error {
		event := func(kind domain.EventKind, entity domain.EntityKind, id domain.ID) domain.AuditRow {
			return domain.AuditRow{EventID: ids.NewID(), Kind: kind, EntityKind: entity, EntityID: id, Actor: alice, At: clock.at}
		}
		a := domain.Artifact{SHA256: domain.SHA256Hex([]byte("closed")), Type: domain.ArtifactCommit, SchemaVer: 1,
			CASRef: "cas://closed", Size: 1, RetentionClass: "standard", SecretScan: domain.ScanClean}
		if err := tx.InsertArtifact(ctx, a, event(domain.EventArtifactRecorded, domain.EntityArtifact, domain.ID(a.SHA256))); err != nil {
			return err
		}
		for i, state := range []domain.BlindSampleState{domain.BlindSampleReviewedClean, domain.BlindSampleMissedDrift, domain.BlindSampleOpen, ""} {
			id := domain.ID(fmt.Sprintf("closed-%d", i))
			d := domain.Dossier{ID: id, Rev: 1, KRID: checked.ID, Owner: alice.ID, State: domain.DossierConfirmed, WaitingOn: domain.WaitNone,
				Intent:      domain.Intent{Rev: 1, SHA256: domain.SHA256Hex([]byte(id)), IntentDraft: domain.IntentDraft{Goal: "Closed release check"}},
				Handle:      domain.NewHandle(checked.Handle.Handle, "W", i+1),
				Delivery:    &domain.Delivery{ArtifactSHA256: a.SHA256, IntentRev: 1, DeliveredAt: clock.at},
				ConfirmedAt: &clock.at, ConfirmBasis: new(domain.ConfirmHuman), CreatedBy: alice, CreatedAt: clock.at, LastEventAt: clock.at}
			if state != "" {
				d.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}}
			}
			created := event(domain.EventDossierCreated, domain.EntityDossier, id)
			created.DossierID, created.DossierRev = &d.ID, &d.Rev
			if err := tx.InsertDossier(ctx, d, created); err != nil || state == "" {
				return err
			}
			s := domain.BlindSample{ID: "sample-" + id, WeekKey: domain.CloseKey(1), DossierID: id, State: state, EvidenceRefs: []string{}, SelectedAt: clock.at}
			if state != domain.BlindSampleOpen {
				s.ReviewedAt, s.Reviewer = &clock.at, &alice
			}
			if state == domain.BlindSampleMissedDrift {
				s.MissedCategory = new(domain.AuditIntentDeviation)
			}
			if err := tx.InsertBlindSample(ctx, s, event(domain.EventBlindSampleSelected, domain.EntityBlindSample, s.ID)); err != nil {
				return err
			}
		}
		return nil
	}))
	inherited := item(kr.ID, "Check packaged releases")
	own := item(kr.ID, "Check source releases")
	plain := item(unset.ID, "Keep the existing smoke test")

	get := func(route string) string {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, route, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: %d %s", route, rec.Code, rec.Body)
		}
		return rec.Body.String()
	}
	routes := []string{"/api/v1/views/board", "/api/v1/views/goals", "/api/v1/views/dossiers/" + string(plain.ID)}
	for _, route := range routes {
		got := get(route)
		for _, key := range []string{"starts_on", "difference", "due_on", "deadline", "target_value", "current_value", "due_soon", "overdue"} {
			if strings.Contains(got, fmt.Sprintf("%q:", key)) {
				t.Errorf("%s emitted unset %s", route, key)
			}
		}
	}

	date, soon, late := "2030-01-17", "2030-01-12", "2030-01-09"
	current, target := "4 checks", "10 checks"
	bob := domain.ID("bob")
	check(svc.EditObjective(ctx, alice, obj.ID, "", domain.GoalFields{Owner: &alice.ID, StartsOn: new("2030-01-03"), DueOn: &date,
		Expected: &[]domain.ExpectedPoint{{On: "2030-01-15", Value: 1}}}))
	check(svc.EditKeyResult(ctx, alice, kr.ID, "", domain.GoalFields{Owner: &bob, DueOn: &soon, CurrentValue: &current, TargetValue: &target,
		Expected: &[]domain.ExpectedPoint{{On: "2030-01-02"}, {On: "2030-01-12", Value: 10}}}))
	check(svc.EditKeyResult(ctx, alice, checked.ID, "", domain.GoalFields{CurrentValue: new("Measuring"), TargetValue: new("4")}))
	_, err = svc.RetitleDossier(ctx, alice, own.ID, "", domain.GoalFields{DueOn: &late})
	check(err)

	server := httptest.NewServer(h)
	t.Cleanup(server.Close)
	browser, cancel := workBrowser(t)
	defer cancel()

	for _, lang := range []struct {
		id, objective, result, inherited, own, checks, unset string
	}{
		{"en", "Owner: alice · Start 2030-01-03 · Due 2030-01-17 · 50% of time passed · Expected values start 2030-01-15 · Expected values set by alice (human) on 2030-01-10", "Owner: bob · Start unknown · Due 2030-01-12 · Current 4 checks · Target 10 checks · Expected today 8 · Difference −4 · Expected values set by alice (human) on 2030-01-10 · Due soon",
			"Due 2030-01-12 (from key result) · Due soon", "Due 2030-01-09 · Overdue",
			"Start unknown · Current Measuring · Current value or target is non-numeric · Target 4 · No expected values given · Recheck 100% · Closed 4: 1 checked right, 1 judged wrong, 1 not checked yet, 1 cannot be checked",
			"Start unknown · No expected values given"},
		{"zh", "负责人：alice · 开始 2030-01-03 · 截止 2030-01-17 · 时间已过 50% · 预期值从 2030-01-15 开始 · 预期值由 alice (人类) 于 2030-01-10 设定", "负责人：bob · 开始日期未知 · 截止 2030-01-12 · 当前值 4 checks · 目标值 10 checks · 今日预期 8 · 差值 −4 · 预期值由 alice (人类) 于 2030-01-10 设定 · 即将到期",
			"截止 2030-01-12（来自关键结果） · 即将到期", "截止 2030-01-09 · 已逾期",
			"开始日期未知 · 当前值 Measuring · 当前值或目标值不是数字 · 目标值 4 · 未给出预期值 · 复查 100% · 已关闭 4：1 复查正确, 1 判为错误, 1 尚未复查, 1 无法复查",
			"开始日期未知 · 未给出预期值"},
	} {
		for _, width := range []int{1280, 390} {
			t.Run(fmt.Sprintf("%s-%d", lang.id, width), func(t *testing.T) {
				base := fmt.Sprintf("%s/?width=%d&lang=%s", server.URL, width, lang.id)
				setViewport(t, browser, width, 900, width == 390)
				browser.Navigate(t, base+"#/work")
				browser.Eval(t, fmt.Sprintf("localStorage.setItem('teuet.lang', %q)", lang.id))
				browser.Navigate(t, base+"&reload=1#/work")
				row := func(d domain.Dossier) string {
					return fmt.Sprintf(`.w-row[data-key="w:%s"]`, d.ID)
				}
				expect := func(selector, want string) {
					t.Helper()
					browser.Wait(t, fmt.Sprintf(`document.querySelector(%q)?.textContent === %q`, selector, want))
				}
				absent := func(selector string) {
					t.Helper()
					if browser.Eval(t, fmt.Sprintf(`document.querySelector(%q) === null`, selector)) != true {
						t.Errorf("unexpected planning line at %s", selector)
					}
				}
				fits := func(selector string) {
					t.Helper()
					overflow := browser.EvalString(t, fmt.Sprintf(`[document.documentElement, ...document.querySelectorAll(%q)]
						.filter(e => e.scrollWidth > e.clientWidth)
						.map(e => e.className || e.tagName).join(", ")`, selector))
					if overflow != "" {
						t.Errorf("horizontal overflow at %s", overflow)
					}
				}

				expect(".o-head > .planning", lang.objective)
				expect(".kr-band-inner > .planning", lang.result)
				expect(fmt.Sprintf(`.kr[data-kr-id="%s"] .kr-band-inner > .planning`, checked.ID), lang.checks)
				expect(row(inherited)+" .planning", lang.inherited)
				expect(row(own)+" .planning", lang.own)
				browser.Wait(t, fmt.Sprintf(`document.querySelector(%q) !== null`, row(plain)))
				absent(row(plain) + " .planning")
				expect(fmt.Sprintf(`.kr[data-kr-id="%s"] .kr-band-inner > .planning`, unset.ID), lang.unset)
				fits(".work-main, .o-head, .w-main, .planning")

				for _, entry := range []struct {
					item domain.Dossier
					text string
				}{{inherited, lang.inherited}, {own, lang.own}, {plain, ""}} {
					browser.Eval(t, fmt.Sprintf(`void (location.hash = "#/work/%s?full=1")`, entry.item.Handle.Handle))
					panel := fmt.Sprintf(`[data-item-panel][data-handle="%s"][data-full="1"]`, entry.item.Handle.Handle)
					browser.Wait(t, fmt.Sprintf(`document.querySelector(%q) !== null`, panel+" .ip-goal-text"))
					expect(panel+" .ip-ctx-o + .planning", lang.objective)
					if entry.text == "" {
						absent(panel + " .ip-intro .planning")
						expect(panel+" .ip-ctx-kr + .planning", lang.unset)
					} else {
						expect(panel+" .ip-ctx-kr + .planning", lang.result)
						expect(panel+" .ip-intro .planning", entry.text)
					}
					fits(panel + " .ip-body, " + panel + " .ip-context, " + panel + " .planning")
				}
			})
		}
	}
	browser.AssertClean(t)
}
