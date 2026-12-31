package kernel

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

const testDeviceURL = "https://login.example.invalid/device?code=SECRET-CODE"

func TestDeviceLoginAndFailedProbeShowOneAlert(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	notice := unwrap(ff.svc.ReportLoginChallenge(ctx, ff.nodeAct, ReportLoginChallengeRequest{
		PoolID: "pool-a", NodeID: ff.node.ID, DeviceURL: testDeviceURL, ExpiresAt: ff.clock.at.Add(15 * time.Minute),
	}))(t)
	unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
		PoolID: "pool-a", NodeID: ff.node.ID, Runtime: "fake", ErrorClass: "auth",
	}))(t)

	view := unwrap(ff.svc.AttentionView(ctx, owner, ""))(t)
	equal(t, "nothing to decide", len(view.Owner)+len(view.L3), 0)
	equal(t, "the sign-in notice is shown", noticeShown(t, ff.fixture, notice.ID), true)

	ff.clock.at = ff.clock.at.Add(15 * time.Minute)
	check(t, ff.svc.Sweep(ctx))
	if !slices.ContainsFunc(unwrap(ff.svc.Now(ctx, owner.ID))(t).Status, func(line domain.StatusLine) bool {
		return strings.Contains(line.Title, "Credential pool pool-a failed health probe")
	}) {
		t.Fatal("the credential failure should remain visible after the link expires")
	}
}

// noticeShown reports whether the status of the owner shows the alert, which is never a decision.
func noticeShown(t *testing.T, f *fixture, id domain.ID) bool {
	t.Helper()
	return slices.ContainsFunc(unwrap(f.svc.Now(t.Context(), owner.ID))(t).Status, func(l domain.StatusLine) bool {
		return l.Ref == id && l.Group == domain.StatusWaiting
	})
}

// openNotices lists the open notices about topic.
func openNotices(t *testing.T, f *fixture, topic string) []domain.Alert {
	t.Helper()
	return slices.DeleteFunc(unwrap(f.db.tx.Alerts(t.Context(), ptr(domain.AlertOpen)))(t), func(a domain.Alert) bool {
		return a.Kind != domain.AlertNotice || !strings.HasPrefix(a.RootCauseKey, topic+":")
	})
}

// A device login is told once while its link is open (SPEC §8.1), to the person and not to the
// supervisor, and the ledger never holds the link. The notice ends with the link or with a passing
// probe.
func TestDeviceLoginIsToldUntilItIsOver(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	probe := func(ok bool) {
		req := ReportProbeRequest{PoolID: "pool-a", NodeID: ff.node.ID, Runtime: "fake", OK: ok, RemainingUnits: ptr(10), CapacityUnits: ptr(10)}
		if !ok {
			req.ErrorClass = "auth"
		}
		unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, req))(t)
	}
	probe(false)
	var pushed []string
	ff.svc.(*service).cfg.Notifier = func(_ context.Context, _ domain.InboxTier, text string) (bool, string, error) {
		if strings.Contains(text, testDeviceURL) {
			pushed = append(pushed, text)
		}
		return true, "", nil
	}
	report := func(url string) domain.Alert {
		return unwrap(ff.svc.ReportLoginChallenge(ctx, ff.nodeAct, ReportLoginChallengeRequest{
			PoolID: "pool-a", NodeID: ff.node.ID, DeviceURL: url, ExpiresAt: ff.clock.at.Add(15 * time.Minute),
		}))(t)
	}
	first := report(testDeviceURL)
	equal(t, "addressee", first.Addressee, owner.ID)
	equal(t, "tier", first.Tier, domain.InboxP0)
	if strings.Contains(first.Message, testDeviceURL) {
		t.Fatalf("the notice holds the link: %q", first.Message)
	}
	equal(t, "a second link joins the first", report(testDeviceURL+"2").ID, first.ID)
	equal(t, "pushes", strings.Join(pushed, "|"), first.Message+" Sign in: "+testDeviceURL)
	equal(t, "questions", len(unwrap(ff.db.tx.Asks(ctx, nil))(t)), 0)
	equal(t, "shown to the person", noticeShown(t, ff.fixture, first.ID), true)

	ff.clock.at = ff.clock.at.Add(15 * time.Minute)
	check(t, ff.svc.Sweep(ctx))
	equal(t, "open once the link expired", len(openNotices(t, ff.fixture, domain.SignInNoticeTopic)), 0)
	if again := report(testDeviceURL); again.ID == first.ID {
		t.Fatal("a new link is not told")
	}
	equal(t, "pushes of two links", len(pushed), 2)
	ff.clock.at = ff.clock.at.Add(10 * time.Minute)
	probe(true)
	equal(t, "open after a passing probe", len(openNotices(t, ff.fixture, domain.SignInNoticeTopic)), 0)
}

// TestReportLoginChallengeRejectsExpired covers the guard against reporting an already-expired
// challenge (a stale retry racing the window's own deadline).
func TestReportLoginChallengeRejectsExpired(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
		PoolID: "pool-a", NodeID: ff.node.ID, Runtime: "fake", OK: false, ErrorClass: "auth",
	}))(t)
	_, err := ff.svc.ReportLoginChallenge(ctx, ff.nodeAct, ReportLoginChallengeRequest{
		PoolID: "pool-a", NodeID: ff.node.ID, DeviceURL: testDeviceURL, ExpiresAt: ff.clock.at.Add(-time.Minute),
	})
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("expired challenge error = %v, want ErrInvalid", err)
	}
}
