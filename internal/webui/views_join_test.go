package webui_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/testutil/cdp"
	"github.com/teuet/teuet/internal/webui"
)

// TestJoinPageShowsCommandsFromFragment covers the one-link team join: the public /join page
// (no sign-in) must read the invite token from the URL fragment — never send it to the server —
// and show, per platform tab, the install command, the exact `teuet join` command, the node
// service install command, and a self-contained prompt for a coding agent to follow.
func TestJoinPageShowsCommandsFromFragment(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)

	mux := http.NewServeMux()
	mux.Handle("/", webui.Handler())
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)

	const token = "test-invite-token-0123456789abcdef"
	browser.Navigate(t, srv.URL+"/join#member=alice&token="+token)
	browser.WaitSelector(t, `[data-view="join"]`)
	browser.AssertClean(t)

	// The chrome that assumes a signed-in session (nav tabs, account menu) has no place here.
	if browser.EvalString(t, `String(document.querySelector(".topbar"))`) != "null" {
		t.Fatal("the public join page still shows the signed-in chrome")
	}

	text := func() string {
		return browser.EvalString(t, `document.querySelector('[data-view="join"]').textContent`)
	}

	// The default (first) platform tab already shows every required block.
	for _, want := range []string{
		"go install github.com/teuet/teuet/cmd/teuet@latest",
		"teuet join",
		"whole link",
		"On a shared machine",
		"Everyone on the team shares one server. You get your own supervisor, and your own work runs on your own machine. Running items of teammates is optional and off.",
	} {
		if body := text(); !strings.Contains(body, want) {
			t.Errorf("join page missing %q in:\n%s", want, body)
		}
	}

	// Switching platform tabs re-renders the panel with the same commands (teuet is one binary
	// everywhere, so the three tabs differ only in label, not in content).
	browser.Click(t, `[role="tab"][data-platform="linux"]`)
	browser.Wait(t, `document.querySelector('[data-panel]')?.dataset.panel === "linux"`)
	if strings.Contains(text(), token) || !strings.Contains(text(), "teuet join") {
		t.Fatal("switching platform tabs exposed the token or lost the join command")
	}
	for _, request := range browser.NetworkRequests(t) {
		if strings.HasPrefix(request.URL, srv.URL+"/api/") {
			t.Errorf("public join page requested an API: %s", request.URL)
		}
	}

	// The token travels only in the fragment: a plain GET of the page path never carries it.
	resp, err := http.Get(srv.URL + "/join")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /join (no fragment) = %d", resp.StatusCode)
	}
}

// TestJoinWithoutInviteHasGuidance covers requirement 8: opening /join with no invite token in the
// fragment (an expired or mistyped link) is not a dead end — the missing-token message renders its
// backtick-quoted command as code, never with literal backticks in the text, and the page always
// offers a link back into the app.
func TestJoinWithoutInviteHasGuidance(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	mux := http.NewServeMux()
	mux.Handle("/", webui.Handler())
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	browser.Navigate(t, srv.URL+"/join")
	browser.WaitSelector(t, `[data-view="join"]`)
	browser.AssertClean(t)

	body := browser.EvalString(t, `document.querySelector('[data-view="join"]').textContent`)
	if !strings.Contains(body, "teuet invite NAME") {
		t.Fatalf("missing-token message lost its own guidance:\n%s", body)
	}
	if strings.Contains(body, "`") {
		t.Fatalf("missing-token message still has literal backticks:\n%s", body)
	}
	if n := browser.EvalInt(t, `document.querySelectorAll('[data-view="join"] code').length`); n == 0 {
		t.Fatal("the quoted command does not render as code")
	}
	href := browser.EvalString(t, `document.querySelector('[data-view="join"] a[href^="#/"]')?.getAttribute('href') || ""`)
	if href == "" {
		t.Fatal("no link home from the missing-token page")
	}
}

// A complete link works at the hidden prompt. A bare token needs a fresh invitation.
func TestJoinPageRequiresCompleteLink(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)

	mux := http.NewServeMux()
	mux.Handle("/", webui.Handler())
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)

	const member = "alice"
	const token = "test-invite-token-0123456789abcdef"
	browser.Navigate(t, srv.URL+"/join#member="+member+"&token="+token)
	browser.WaitSelector(t, `[data-view="join"]`)
	browser.AssertClean(t)

	text := func() string {
		return browser.EvalString(t, `document.querySelector('[data-view="join"]').textContent`)
	}

	body := text()
	if !strings.Contains(body, "teuet join") || !strings.Contains(body, "this machine is ready") || strings.Contains(body, token) {
		t.Errorf("expected the hidden prompt and readiness message without the token:\n%s", body)
	}
	if strings.Contains(body, "--member") || strings.Contains(body, "--token-file") {
		t.Errorf("expected the whole-link prompt:\n%s", body)
	}

	// A bare token cannot be passed to the whole-link prompt.
	browser.Navigate(t, srv.URL+"/join#"+token)
	browser.WaitSelector(t, `[data-view="join"]`)
	body = text()
	if strings.Contains(body, token) {
		t.Errorf("old-format fragment: token exposed on page")
	}
	if !strings.Contains(body, "fresh link") || strings.Contains(body, "--token-file") {
		t.Errorf("old-format fragment: expected a fresh link request:\n%s", body)
	}
	if href := browser.EvalString(t, `document.querySelector('a[href$="SETUP.md#join-a-team"]')?.href || ""`); href == "" {
		t.Error("missing link to the joining guide")
	}
}

// TestJoinPageUsesInstaller covers step 1: the release installer, not `go install`, is the
// command to run, with `go install` kept only as a one-line fallback note.
func TestJoinPageUsesInstaller(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)

	mux := http.NewServeMux()
	mux.Handle("/", webui.Handler())
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)

	const token = "test-invite-token-0123456789abcdef"
	browser.Navigate(t, srv.URL+"/join#member=alice&token="+token)
	browser.WaitSelector(t, `[data-view="join"]`)
	browser.AssertClean(t)

	installBlock := browser.EvalString(t, `document.querySelector('[data-panel] pre[data-join-cmd]')?.textContent || ""`)
	if !strings.Contains(installBlock, "curl -fsSL https://raw.githubusercontent.com/teuet/teuet/main/scripts/install.sh | sh") {
		t.Errorf("install step does not run the release installer:\n%s", installBlock)
	}
	if strings.Contains(installBlock, "go install") {
		t.Errorf("install step's command block still runs `go install` instead of the installer:\n%s", installBlock)
	}

	body := browser.EvalString(t, `document.querySelector('[data-view="join"]').textContent`)
	if !strings.Contains(body, "go install github.com/teuet/teuet/cmd/teuet@latest") {
		t.Errorf("page dropped the `go install` fallback note entirely:\n%s", body)
	}

	// The heading above step 1 renders the same way as the other step headings (an <h3>), not
	// as small muted text.
	step1IsHeading := browser.Eval(t, `(() => {
		const h3s = [...document.querySelectorAll('[data-panel] h3')];
		return h3s.some((h) => h.textContent.includes("Install the CLI"));
	})()`)
	if step1IsHeading != true {
		t.Error(`"1. Install the CLI" does not render as an <h3> heading like the other steps`)
	}
}

// TestJoinPageFallbackHasNoRawBackticks covers the L3 screenshot finding that the install
// fallback line rendered literal backticks around its `go install` command. The command must
// still be present, but as an inline <code> element, never as raw backtick characters in the
// page's text — in either language.
func TestJoinPageFallbackHasNoRawBackticks(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)

	mux := http.NewServeMux()
	mux.Handle("/", webui.Handler())
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)

	const token = "test-invite-token-0123456789abcdef"
	browser.Navigate(t, srv.URL+"/join#member=alice&token="+token)
	browser.WaitSelector(t, `[data-view="join"]`)
	browser.AssertClean(t)

	const fallbackCmd = "go install github.com/teuet/teuet/cmd/teuet@latest"

	body := browser.EvalString(t, `document.querySelector('[data-view="join"]').textContent`)
	if !strings.Contains(body, fallbackCmd) {
		t.Fatalf("join page dropped the install fallback command:\n%s", body)
	}
	if strings.Contains(body, "`") {
		t.Errorf("join page still shows a raw backtick in its text:\n%s", body)
	}

	inCode := browser.Eval(t, `(() => {
		return [...document.querySelectorAll('[data-view="join"] code')]
			.some((c) => c.textContent.includes("go install github.com/teuet/teuet/cmd/teuet@latest"));
	})()`)
	if inCode != true {
		t.Error("the fallback command is not rendered as an inline <code> element")
	}

	// Switch to zh and check the same for the Chinese fallback line.
	browser.Eval(t, `(() => { localStorage.setItem("teuet.lang", "zh"); })()`)
	browser.Navigate(t, srv.URL+"/join#member=alice&token="+token)
	browser.WaitSelector(t, `[data-view="join"]`)
	zhBody := browser.EvalString(t, `document.querySelector('[data-view="join"]').textContent`)
	if !strings.Contains(zhBody, fallbackCmd) {
		t.Fatalf("zh join page dropped the install fallback command:\n%s", zhBody)
	}
	if strings.Contains(zhBody, "`") {
		t.Errorf("zh join page still shows a raw backtick in its text:\n%s", zhBody)
	}
}

// TestJoinPageCopyButtonInsideCodeBlock covers the L3 screenshot finding that each "Copy" button
// sat alone on its own row above its code block, costing a line per step (very visible on a
// 390px phone). The button must now be overlaid inside the code block's own top-right corner —
// a focusable element inside the block's wrapper, geometrically within the block's bounds — with
// the block itself starting right under its step heading (no label row in between).
func TestJoinPageCopyButtonInsideCodeBlock(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)

	mux := http.NewServeMux()
	mux.Handle("/", webui.Handler())
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)

	const token = "test-invite-token-0123456789abcdef"
	browser.Navigate(t, srv.URL+"/join#member=alice&token="+token)
	browser.WaitSelector(t, `[data-view="join"]`)
	browser.AssertClean(t)

	result := browser.Eval(t, `(() => {
		const pre = document.querySelector('[data-panel] pre[data-join-cmd]');
		const btn = pre?.parentElement?.querySelector('button');
		if (!pre || !btn) return "missing pre or button";
		if (btn.tabIndex < 0) return "button is not keyboard-focusable";
		const preRect = pre.getBoundingClientRect();
		const btnRect = btn.getBoundingClientRect();
		const overlaid = btnRect.top >= preRect.top - 1 && btnRect.bottom <= preRect.bottom + 1 && btnRect.right <= preRect.right + 1;
		if (!overlaid) return "button is not positioned inside the code block's bounds";
		const prevSibling = pre.parentElement.previousElementSibling;
		if (!prevSibling || prevSibling.tagName !== "H3") return "a row sits between the step heading and the code block";
		return "ok";
	})()`)
	if result != "ok" {
		t.Errorf("copy button not inside its code block: %v", result)
	}
	browser.Eval(t, `navigator.clipboard.writeText = () => Promise.reject(new Error("Clipboard unavailable"))`)
	browser.Click(t, `[data-panel] .code-block-copy`)
	browser.Wait(t, `document.querySelector('[data-panel] .code-block-copy').textContent.includes("Copy failed")`)
	browser.AssertClean(t)
}

func TestJoinPlainTextInstructions(t *testing.T) {
	for _, accept := range []string{"", "*/*", "text/plain", "text/html;q=0, text/plain"} {
		req := httptest.NewRequest(http.MethodGet, "/join", nil)
		req.Header.Set("Accept", accept)
		res := httptest.NewRecorder()
		webui.Handler().ServeHTTP(res, req)
		if res.Code != http.StatusOK || !strings.HasPrefix(res.Header().Get("Content-Type"), "text/plain") ||
			!strings.HasPrefix(res.Body.String(), "Everyone on the team shares one server. You get your own supervisor, and your own work runs on your own machine. Running items of teammates is optional and off.\n") ||
			!strings.Contains(res.Body.String(), "teuet join '<whole invitation link>'") ||
			!strings.Contains(res.Body.String(), "On a shared machine, run teuet join alone and paste the link") ||
			!strings.Contains(res.Body.String(), "SETUP.md#join-a-team") {
			t.Fatalf("Accept %q returned %d, %s", accept, res.Code, res.Header().Get("Content-Type"))
		}
	}
	req := httptest.NewRequest(http.MethodGet, "/join", nil)
	req.Header.Set("Accept", "text/html,application/xhtml+xml;q=0.9")
	res := httptest.NewRecorder()
	webui.Handler().ServeHTTP(res, req)
	if res.Code != http.StatusOK || !strings.HasPrefix(res.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("browser returned %d, %s", res.Code, res.Header().Get("Content-Type"))
	}
}
