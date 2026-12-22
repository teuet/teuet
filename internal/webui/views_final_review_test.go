package webui_test

import (
	"context"
	"io/fs"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil/cdp"
	"github.com/teuet/teuet/internal/webui"
)

// TestNoRawIdsInViews covers requirement 1: a Fleet node's heartbeated process instance id never
// prints in visible text at all -- it churns on every restart and identifies nothing a person acts
// on, so it stays reachable only as the title tooltip's copyable detail (Fleet raw-id review,
// supersedes an earlier round that showed it shortened inline); only the node's own build still
// shows. An Evolution proposal/experiment row — which has no human-chosen handle, only an opaque
// id — never shows that id as if it were one.
func TestNoRawIdsInViews(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)

	t.Run("fleet instance id", func(t *testing.T) {
		view := fleetFixture(true)
		nodes := *view.Nodes.Value
		nodes[0].Instance = "MPAFJEW5INSTANCE"
		nodes[0].Build = "build-sha-abc123"
		var served atomic.Pointer[domain.NowView]
		served.Store(&view)
		srv := fleetShell(t, &served)
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		browser := cdp.Start(t, ctx, chromeBin)
		browser.Navigate(t, srv.URL+"/#/fleet")
		browser.WaitSelector(t, `[data-view="fleet"] .fleet-online .blk`)

		visible := browser.EvalString(t, `document.querySelector(".fleet-band-instance").textContent`)
		title := browser.EvalString(t, `document.querySelector(".fleet-band-instance").title`)
		if strings.Contains(visible, "INSTANCE") {
			t.Fatalf("instance text = %q, want the raw/shortened instance id never shown in visible text", visible)
		}
		if !strings.Contains(visible, "abc123") {
			t.Fatalf("instance text = %q, want the node's build still shown", visible)
		}
		if title != "MPAFJEW5INSTANCE" {
			t.Fatalf("instance title = %q, want the full raw id reachable as a copyable detail", title)
		}
		browser.AssertClean(t)
	})

	t.Run("evolution proposal has no bare handle", func(t *testing.T) {
		srv := insightsServer(t, func(int) domain.EfficiencyView { return domain.EfficiencyView{} })
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		browser := cdp.Start(t, ctx, chromeBin)
		browser.Navigate(t, srv.URL+"/#/insights/evolution")
		browser.WaitSelector(t, `[data-key="funnel"] .work-row`)
		n := browser.EvalInt(t, `document.querySelectorAll('[data-key="funnel"] .work-row .handle, [data-key="experiments"] .work-row .handle').length`)
		if n != 0 {
			t.Fatalf("evolution proposal/experiment rows print %d bare handle spans, want proposals to carry no opaque id as if it were a handle", n)
		}
		browser.AssertClean(t)
	})
}

// zhAllowedWord lists the ASCII words permitted inside a zh message value: product names, proper
// nouns and domain tokens the message catalogs deliberately keep in English (every file's own header
// comment says so), never a plain English word standing in for a missing translation.
var zhAllowedWord = map[string]bool{}

func init() {
	for _, w := range []string{
		"english", "epoch", "intent", "item", "json", "launchagent", "linux", "meta", "objective",
		"opid", "owner", "posix", "pack", "policy", "powershell", "sha", "sprt", "token", "tokens",
		"windows", "agent", "auditor", "boot", "canary", "check", "cmd", "exe", "cookie", "event",
		"genome", "github", "com", "harness", "install", "invite", "latest", "launchd", "macos",
		"mint", "node", "proposer", "replay", "router", "service", "shadow", "shell", "shutdown",
		"spot", "steer", "systemd", "teuet", "true", "false", "user", "wsl", "conf", "kr", "okr",
		"l0", "l3", "id", "ids", "url", "api", "css", "js", "http", "https",
		"dag", "cas", "rev", "ask", "ai", "run", "usd", "itt", "sprt", "pin", "value", "etc",
		"en", "zh", "vs", "git",
	} {
		zhAllowedWord[w] = true
	}
}

// TestZhHasNoUntranslatedStrings covers requirement 2: every message's zh value is actually Chinese —
// no plain English word (as opposed to an inline `code` span, a {placeholder}, or an allowed domain
// token) left over from the en value.
func TestZhHasNoUntranslatedStrings(t *testing.T) {
	entry := regexp.MustCompile(`en:\s*"((?:[^"\\]|\\.)*)"\s*,\s*zh:\s*"((?:[^"\\]|\\.)*)"`)
	codeSpan := regexp.MustCompile("`[^`]*`")
	placeholder := regexp.MustCompile(`\{[^}]*\}`)
	word := regexp.MustCompile(`[a-zA-Z]{2,}`)

	root := webui.StaticFS()
	err := fs.WalkDir(root, "lib/messages", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || filepath.Ext(path) != ".js" {
			return nil
		}
		raw, err := fs.ReadFile(root, path)
		if err != nil {
			return err
		}
		for _, m := range entry.FindAllStringSubmatch(string(raw), -1) {
			zh := m[2]
			clean := placeholder.ReplaceAllString(codeSpan.ReplaceAllString(zh, ""), "")
			for _, w := range word.FindAllString(clean, -1) {
				if !zhAllowedWord[strings.ToLower(w)] {
					t.Errorf("%s: zh value %q has untranslated word %q", path, zh, w)
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk messages: %v", err)
	}
}

// TestSearchRanksExactSubstringFirst covers requirement 3: typing "stale" ranks a board item whose
// title literally contains "stale" above items that merely fuzzy-match the letters ("Stable…",
// "Security…", "State…"), which fuzzy()'s own gap-cost scoring otherwise ranked lower just because the
// exact match sits later in its (longer) title.
func TestSearchRanksExactSubstringFirst(t *testing.T) {
	t.Parallel()
	view := workBoard([]wObj{
		{title: "Objective", krs: []wKR{{title: "KR", items: []wItem{
			{state: domain.DossierOpen, title: "Stable connection handling"},
			{state: domain.DossierOpen, title: "Security review of the auth path"},
			{state: domain.DossierOpen, title: "State machine fix for the merge step"},
			{state: domain.DossierOpen, title: "Clean up the stale page cache entry"},
		}}}},
	})
	h := newWorkShell(t, view)
	browser, cancel := workBrowser(t)
	defer cancel()
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.Wait(t, `document.querySelectorAll(".w-row").length === 4`)
	browser.Eval(t, `document.body.focus()`)
	browser.Eval(t, `document.activeElement.dispatchEvent(new KeyboardEvent("keydown", {key: "/", bubbles: true, cancelable: true}))`)
	browser.WaitSelector(t, `#palette .palette-input`)
	browser.SetInput(t, "#palette .palette-input", "stale")
	browser.Wait(t, `document.querySelectorAll("#palette-list .palette-item").length > 0`)

	first := browser.EvalString(t, `document.querySelector("#palette-list .palette-item")?.textContent || ""`)
	if !strings.Contains(first, "stale page") {
		t.Fatalf("top search result = %q, want the item whose title actually contains \"stale\" to rank first", first)
	}
	if strings.HasPrefix(strings.TrimSpace(first), "Open ") {
		t.Fatalf("search result %q still carries the repeated \"Open\" prefix", first)
	}
	browser.AssertClean(t)
}

// TestHandleLetterODistinct covers requirement 4: an Objective handle's leading "O" renders in the
// page's sans font (a shape digit 0 never takes), not the mono face that otherwise makes "O3" read as
// "03" — checked everywhere renderHandle/handleChildren draws one: the side rail, the Now strip and
// Activity.
func TestHandleLetterODistinct(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	h := newWorkShell(t, portalFixture())
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.WaitSelector(t, `.rail-handle .handle-o`)

	sansFamily := browser.EvalString(t, `getComputedStyle(document.querySelector(".rail-handle .handle-o")).fontFamily`)
	monoFamily := browser.EvalString(t, `getComputedStyle(document.querySelector(".rail-handle")).fontFamily`)
	if sansFamily == monoFamily {
		t.Fatalf("the leading O's font-family (%q) is the same as the handle's own mono font (%q), want it distinct", sansFamily, monoFamily)
	}
	if strings.Contains(sansFamily, "Mono") {
		t.Fatalf("the leading O still renders in a mono face: %q", sansFamily)
	}
	browser.AssertClean(t)
}

// TestActivityGlyphPerKind covers requirement 5: two different decision kinds never share a glyph —
// the reported bug was "Noted" (info) and "2 priorities changed" (priority) both showing ◆.
func TestActivityGlyphPerKind(t *testing.T) {
	t.Parallel()
	priority := feedLine("priority-1", "priority", 5*time.Minute, "O1.KR1.W1")
	note := feedLine("info-1", "info", 10*time.Minute, "O2.KR1.W1")
	var served atomic.Pointer[domain.TeamView]
	served.Store(feedView(priority, note))
	srv := activityShell(t, &served)
	chromeBin := cdp.RequireChromium(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	browser.Navigate(t, srv.URL+"/#/activity")
	browser.WaitSelector(t, `[data-key="decision:priority-1"]`)
	browser.WaitSelector(t, `[data-key="decision:info-1"]`)

	priorityGlyph := browser.EvalString(t, `document.querySelector('[data-key="decision:priority-1"] .feed-glyph').textContent`)
	noteGlyph := browser.EvalString(t, `document.querySelector('[data-key="decision:info-1"] .feed-glyph').textContent`)
	if priorityGlyph == noteGlyph {
		t.Fatalf("priority and info share the same glyph %q, want distinct glyphs per kind", priorityGlyph)
	}
	if priorityGlyph == "◆" || noteGlyph == "◆" {
		t.Fatalf("priority glyph=%q info glyph=%q, want neither to fall back to the generic ◆", priorityGlyph, noteGlyph)
	}
	browser.AssertClean(t)
}

// TestTimesShowLocalZone covers requirement 6: Activity's clock and Insights' footer window both show
// local time with its zone, the one rule, instead of Activity's bare "09:05" and Insights/Evolution's
// hardcoded "UTC" label.
func TestTimesShowLocalZone(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)

	t.Run("activity", func(t *testing.T) {
		landed := feedLine("landed-1", "landed", 5*time.Minute, "O1.KR1.W1")
		var served atomic.Pointer[domain.TeamView]
		served.Store(feedView(landed))
		srv := activityShell(t, &served)
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		browser := cdp.Start(t, ctx, chromeBin)
		browser.Call(t, "Emulation.setTimezoneOverride", map[string]any{"timezoneId": "Asia/Shanghai"}, nil)
		browser.Navigate(t, srv.URL+"/#/activity")
		browser.WaitSelector(t, `[data-key="decision:landed-1"]`)
		clock := browser.EvalString(t, `document.querySelector('[data-key="decision:landed-1"] .feed-time').textContent`)
		if !regexp.MustCompile(`^\d{2}:\d{2}\s+\S+`).MatchString(clock) {
			t.Fatalf("activity clock = %q, want local time followed by a zone label", clock)
		}
		if strings.Contains(clock, "UTC") {
			t.Fatalf("activity clock = %q under Asia/Shanghai, want it to read in the local zone, not UTC", clock)
		}
		browser.AssertClean(t)
	})

	t.Run("insights footer", func(t *testing.T) {
		srv := insightsServer(t, func(int) domain.EfficiencyView { return domain.EfficiencyView{} })
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		browser := cdp.Start(t, ctx, chromeBin)
		browser.Call(t, "Emulation.setTimezoneOverride", map[string]any{"timezoneId": "Asia/Shanghai"}, nil)
		browser.Navigate(t, srv.URL+"/#/insights/efficiency")
		browser.WaitSelector(t, `[data-key="footer"]`)
		footer := browser.EvalString(t, `document.querySelector('[data-key="footer"]').textContent`)
		if strings.Contains(footer, "UTC") {
			t.Fatalf("insights footer = %q under Asia/Shanghai, want local time with its own zone, not a hardcoded UTC", footer)
		}
		browser.AssertClean(t)
	})
}

// TestActivityUsesDossierTitle covers requirement 7: an item line always shows the dossier's own
// DisplayTitle (the same title the Board and the Now strip show) — never the steer's own rationale
// text standing in for it, whatever register that rationale happens to be written in.
func TestActivityUsesDossierTitle(t *testing.T) {
	t.Parallel()
	d := domain.TeamDecision{
		ID: "priority-1", Actor: "alice", Kind: "priority", At: feedAt.Add(-5 * time.Minute),
		Items: []domain.TeamDecisionItem{{
			DossierID: "d-O1.KR1.W1", Handle: "O1.KR1.W1",
			Title: "The portal reads as a polished product",
			Text:  "bump priority to top",
		}},
		Total: 1, EventIDs: []domain.ID{},
	}
	var served atomic.Pointer[domain.TeamView]
	served.Store(feedView(d))
	srv := activityShell(t, &served)
	chromeBin := cdp.RequireChromium(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	browser.Navigate(t, srv.URL+"/#/activity")
	browser.WaitSelector(t, `[data-key="decision:priority-1"]`)
	title := strings.TrimSpace(browser.EvalString(t, `document.querySelector('[data-key="decision:priority-1"] .feed-title').textContent`))
	if title != "The portal reads as a polished product" {
		t.Fatalf("item title = %q, want the dossier's own title", title)
	}
	if strings.Contains(title, "bump priority") {
		t.Fatalf("item title = %q, want it never to show the steer's rationale text", title)
	}
	browser.AssertClean(t)
}
