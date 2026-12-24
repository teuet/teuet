package webui_test

import (
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestWorkKnownEntriesDesktopPhoneAndI18n(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	dosID := domain.ID("dos-12345678")
	board := workBoard([]wObj{{title: "Release 1.0", krs: []wKR{{title: "Ship safely", items: landed(1)}}}})
	board.Known = &domain.KnownPage{
		Version:   2,
		UpdatedAt: &now,
		UpdatedBy: &alice,
		Entries: []domain.KnownEntry{
			{
				ID: "k1", Text: "Freeze billing schema until release cut",
				Source: domain.KnownSourcePerson, Whose: "alice", Date: "2026-12-23",
				SourceMsgID: "msg-42", Quote: "Freeze billing schema",
			},
			{
				ID: "k2", Text: "Staging DB resets nightly at 02:00 UTC",
				Source: domain.KnownSourceSupervisor, Whose: "bob", Date: "2026-12-23",
				DossierID: &dosID,
			},
		},
		Bytes: 180, MaxBytes: domain.KnownMaxBytes,
	}

	h := newWorkShell(t, board)
	page, cancel := workBrowser(t)
	defer cancel()

	// 1280px desktop, English.
	setViewport(t, page, 1280, 900, false)
	page.Navigate(t, h.srv.URL+"/#/work")
	page.WaitSelector(t, `.known-strip:not([hidden]) .known-item`)
	enText := page.EvalString(t, `document.querySelector('.known-strip').innerText`)
	for _, want := range []string{"WHAT HOLDS NOW", "v2", "k1", "Freeze billing schema until release cut", "said by alice", "k2", "concluded by supervisor bob"} {
		if !strings.Contains(strings.ToUpper(enText), strings.ToUpper(want)) {
			t.Errorf("desktop EN known block missing %q:\n%s", want, enText)
		}
	}
	if overflow := page.EvalString(t, `String(document.documentElement.scrollWidth > 1280)`); overflow != "false" {
		t.Errorf("desktop 1280px has horizontal overflow")
	}

	// Switch to Chinese and verify both entries translate cleanly.
	page.Eval(t, `document.getElementById('btn-lang').click()`)
	page.Wait(t, `document.querySelector('.known-title')?.textContent === '当前共识'`)
	zhText := page.EvalString(t, `document.querySelector('.known-strip').innerText`)
	for _, want := range []string{"当前共识", "由 alice 提出", "由主管 bob 总结"} {
		if !strings.Contains(zhText, want) {
			t.Errorf("ZH known block missing %q:\n%s", want, zhText)
		}
	}

	// 390px phone: no horizontal overflow and entries stay visible and read-only.
	setViewport(t, page, 390, 844, true)
	page.Wait(t, `window.innerWidth <= 400`)
	if overflow := page.EvalString(t, `String(document.documentElement.scrollWidth > 390)`); overflow != "false" {
		t.Errorf("phone 390px has horizontal overflow")
	}
	if inputs := page.EvalString(t, `String(document.querySelectorAll('.known-strip input, .known-strip textarea, .known-strip button').length)`); inputs != "0" {
		t.Errorf("known block should be read-only, found %s controls", inputs)
	}
}

func TestActivityKnownShowsWhoWhatWhyDesktopAndPhone(t *testing.T) {
	t.Parallel()
	var view atomic.Pointer[domain.TeamView]
	view.Store(feedView(
		domain.TeamDecision{
			ID: "ev-known-1", Actor: "bob (supervisor)", Kind: "known", At: feedAt.Add(-5 * time.Minute),
			EventIDs: []domain.ID{"ev-known-1"}, Total: 1,
			Items: []domain.TeamDecisionItem{{Text: "removed k1: Freeze billing schema — Release finished"}},
		},
		domain.TeamDecision{
			ID: "ev-known-bulk", Actor: "bob (supervisor)", Kind: "known", At: feedAt.Add(-20 * time.Minute),
			EventIDs: []domain.ID{"ev-known-2", "ev-known-3"}, Total: 2,
			Items: []domain.TeamDecisionItem{
				{Text: "added k2: Staging DB resets nightly"},
				{Text: "replaced k2 with k3: Staging DB resets at 02:00 UTC — Clarified time"},
			},
		},
	))
	srv := activityShell(t, &view)
	page, cancel := workBrowser(t)
	defer cancel()

	for _, vp := range []struct {
		name   string
		w, h   int
		mobile bool
	}{
		{"desktop-1280", 1280, 900, false},
		{"phone-390", 390, 844, true},
	} {
		setViewport(t, page, vp.w, vp.h, vp.mobile)
		page.Navigate(t, srv.URL+"/#/activity")
		page.WaitSelector(t, `.feed-entry .feed-title-wrap`)
		text := page.EvalString(t, `document.querySelector('.feed').innerText`)
		for _, want := range []string{
			"bob (supervisor)",
			"Freeze billing schema",
			"Release finished",
			"Staging DB resets nightly",
			"Staging DB resets at 02:00 UTC",
			"Clarified time",
		} {
			if !strings.Contains(text, want) {
				t.Errorf("%s: Activity feed missing %q:\n%s", vp.name, want, text)
			}
		}
		if overflow := page.EvalString(t, `String(document.documentElement.scrollWidth > window.innerWidth)`); overflow != "false" {
			t.Errorf("%s: horizontal overflow in Activity feed", vp.name)
		}
		// Ensure wrapped known text is not horizontally clipped by ellipsis.
		if clipped := page.EvalString(t, `String([...document.querySelectorAll('.feed-title-wrap')].some(el => el.scrollWidth > el.clientWidth + 1))`); clipped != "false" {
			t.Errorf("%s: known entry text is horizontally clipped", vp.name)
		}
	}
}
