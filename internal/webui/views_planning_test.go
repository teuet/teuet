package webui_test

import (
	"database/sql"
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
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "ledger.sqlite")
	db, err := store.OpenSQLite(ctx, path)
	db = planningValue(t, db, err)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	clock := coldClock{time.Date(2030, 1, 10, 12, 0, 0, 0, time.UTC)}
	seq := 0
	ids := coldIDs(func() domain.ID {
		seq++
		return domain.ID(fmt.Sprintf("entry-%d", seq))
	})
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	service := func(db store.Store) kernel.Service {
		return kernel.New(db, clock, ids, kernel.Config{}, steer.New(ids), nil)
	}
	handler := func(svc kernel.Service) http.Handler {
		server, err := api.NewServer(api.Config{Service: svc, LocalOwner: &alice, WebUI: webui.Handler()})
		return planningValue(t, server, err).Handler(api.TransportUnix)
	}

	svc := service(db)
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
	inherited := item(kr.ID, "Check packaged releases")
	own := item(kr.ID, "Check source releases")
	plain := item(unset.ID, "Keep the existing smoke test")

	// Upgrading a ledger with existing records keeps their view output when the fields are unset.
	get := func(h http.Handler, route string) string {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, route, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: %d %s", route, rec.Code, rec.Body)
		}
		return rec.Body.String()
	}
	routes := []string{"/api/v1/views/board", "/api/v1/views/goals", "/api/v1/views/dossiers/" + string(plain.ID)}
	prior := make([]string, len(routes))
	for i, route := range routes {
		prior[i] = get(handler(svc), route)
	}
	check(db.Close())
	previous, err := sql.Open("sqlite", path)
	previous = planningValue(t, previous, err)
	// Recreate the pre-0014 schema around the fixture records.
	_, err = previous.ExecContext(ctx, `
		ALTER TABLE objectives DROP COLUMN owner;
		ALTER TABLE objectives DROP COLUMN due_on;
		ALTER TABLE key_results DROP COLUMN owner;
		ALTER TABLE key_results DROP COLUMN due_on;
		ALTER TABLE key_results DROP COLUMN target_value;
		ALTER TABLE key_results DROP COLUMN current_value;
		ALTER TABLE dossiers DROP COLUMN due_on;

		ALTER TABLE dossier_dependencies DROP COLUMN kind;
		ALTER TABLE dossiers DROP COLUMN order_json;
		ALTER TABLE dossiers DROP COLUMN first_json;
		DROP TABLE run_limits;
		ALTER TABLE runs DROP COLUMN input_tokens;
		ALTER TABLE runs DROP COLUMN cache_read_tokens;
		ALTER TABLE runs DROP COLUMN output_tokens;
		ALTER TABLE runs DROP COLUMN turns;
		DELETE FROM schema_migrations WHERE version >= 14;
	`)
	check(previous.Close())
	check(err)
	db, err = store.OpenSQLite(ctx, path)
	db = planningValue(t, db, err)
	t.Cleanup(func() { check(db.Close()) })
	svc = service(db)
	h := handler(svc)
	for i, route := range routes {
		got := get(h, route)
		if got != prior[i] {
			t.Errorf("%s changed after upgrading the ledger", route)
		}
		for _, key := range []string{"due_on", "deadline", "target_value", "current_value", "due_soon", "overdue"} {
			if strings.Contains(got, fmt.Sprintf("%q:", key)) {
				t.Errorf("%s emitted unset %s", route, key)
			}
		}
	}

	date, soon, late := "2030-01-17", "2030-01-12", "2030-01-09"
	current, target := "4 checks", "10 checks"
	bob := domain.ID("bob")
	check(svc.EditObjective(ctx, alice, obj.ID, "", domain.GoalFields{Owner: &alice.ID, DueOn: &date}))
	check(svc.EditKeyResult(ctx, alice, kr.ID, "", domain.GoalFields{Owner: &bob, DueOn: &soon, CurrentValue: &current, TargetValue: &target}))
	_, err = svc.RetitleDossier(ctx, alice, own.ID, "", domain.GoalFields{DueOn: &late})
	check(err)

	server := httptest.NewServer(h)
	t.Cleanup(server.Close)
	browser, cancel := workBrowser(t)
	defer cancel()

	for _, lang := range []struct {
		id, objective, result, inherited, own string
	}{
		{"en", "Owner: alice · Due 2030-01-17", "Owner: bob · Due 2030-01-12 · Current 4 checks · Target 10 checks · Due soon",
			"Due 2030-01-12 (from key result) · Due soon", "Due 2030-01-09 · Overdue"},
		{"zh", "负责人：alice · 截止 2030-01-17", "负责人：bob · 截止 2030-01-12 · 当前值 4 checks · 目标值 10 checks · 即将到期",
			"截止 2030-01-12（来自关键结果） · 即将到期", "截止 2030-01-09 · 已逾期"},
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
				expect(row(inherited)+" .planning", lang.inherited)
				expect(row(own)+" .planning", lang.own)
				browser.Wait(t, fmt.Sprintf(`document.querySelector(%q) !== null`, row(plain)))
				absent(row(plain) + " .planning")
				absent(fmt.Sprintf(`.kr[data-kr-id="%s"] .planning`, unset.ID))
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
						absent(panel + " .ip-ctx-kr + .planning")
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
