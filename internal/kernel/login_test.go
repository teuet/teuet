package kernel

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

const testDeviceURL = "https://login.example.invalid/device?code=SECRET-CODE"

// TestDeviceLoginOpensSingleAuthorizationAsk covers SPEC §8.1: two reports of the same
// still-open device-login challenge must join into exactly one authorization Ask, and the
// stored Ask (and its audit trail) must carry only the challenge hash and expiry, never the
// raw device-login URL.
func TestDeviceLoginOpensSingleAuthorizationAsk(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()

	// The pool must already exist (as a failing probe would have created it) before a
	// challenge can be reported against it.
	unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
		PoolID: "pool-a", NodeID: ff.node.ID, Runtime: "fake", OK: false, ErrorClass: "auth",
	}))(t)

	var pushed []string
	ff.svc.(*service).cfg.Notifier = func(_ context.Context, _ domain.InboxTier, text string) (bool, string, error) {
		pushed = append(pushed, text)
		return true, "", nil
	}
	expires := ff.clock.at.Add(15 * time.Minute)
	first := unwrap(ff.svc.ReportLoginChallenge(ctx, ff.nodeAct, ReportLoginChallengeRequest{
		PoolID: "pool-a", NodeID: ff.node.ID, DeviceURL: testDeviceURL, ExpiresAt: expires,
	}))(t)
	equal(t, "ask kind", first.Kind, domain.AskAuthorization)
	equal(t, "ask addressee", first.Addressee, owner.ID)
	equal(t, "ask root cause", first.RootCauseKey, "credential_invalid:pool-a")
	if strings.Contains(first.Question, testDeviceURL) {
		t.Fatalf("ask question leaked the device URL: %q", first.Question)
	}

	// A second failure within the same challenge window (identical URL, same expiry) must
	// join the existing open Ask rather than opening a second one.
	second := unwrap(ff.svc.ReportLoginChallenge(ctx, ff.nodeAct, ReportLoginChallengeRequest{
		PoolID: "pool-a", NodeID: ff.node.ID, DeviceURL: testDeviceURL, ExpiresAt: expires,
	}))(t)
	equal(t, "joined ask id", second.ID, first.ID)
	equal(t, "sign-in push count", len(pushed), 1)
	equal(t, "sign-in push text", pushed[0], first.Question+" Sign in: "+testDeviceURL)

	asks := unwrap(ff.db.tx.Asks(ctx, nil))(t)
	n := 0
	for _, a := range asks {
		if a.RootCauseKey == "credential_invalid:pool-a" {
			n++
		}
	}
	equal(t, "number of login asks", n, 1)

	// The ledger's audit trail for this Ask must never carry the raw URL.
	rows := unwrap(ff.svc.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventAskOpened}}))(t)
	for _, row := range rows {
		if row.EntityID != first.ID {
			continue
		}
		for _, change := range row.Detail.Changes {
			if strings.Contains(string(change.After), testDeviceURL) {
				t.Fatalf("audit detail leaked the device URL: %s", change.After)
			}
		}
	}
}

// TestProbePassClosesReloginAskAndCircuit covers SPEC §8.1: once a probe confirms the
// credential works again, the pool circuit closes and the device-login Ask it opened closes
// as answered, with no human action.
func TestProbePassClosesReloginAskAndCircuit(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()

	unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
		PoolID: "pool-a", NodeID: ff.node.ID, Runtime: "fake", OK: false, ErrorClass: "auth",
	}))(t)
	ask := unwrap(ff.svc.ReportLoginChallenge(ctx, ff.nodeAct, ReportLoginChallengeRequest{
		PoolID: "pool-a", NodeID: ff.node.ID, DeviceURL: testDeviceURL, ExpiresAt: ff.clock.at.Add(15 * time.Minute),
	}))(t)
	equal(t, "ask open before recovery", ask.State, domain.AskOpen)

	ff.clock.at = ff.clock.at.Add(10 * time.Minute)
	snap := unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
		PoolID: "pool-a", NodeID: ff.node.ID, Runtime: "fake", OK: true, RemainingUnits: ptr(10), CapacityUnits: ptr(10),
	}))(t)
	equal(t, "circuit closed", snap.Circuit, domain.CircuitClosed)

	closed := unwrap(ff.db.tx.Ask(ctx, ask.ID))(t)
	equal(t, "ask answered", closed.State, domain.AskAnswered)
	if closed.AnswerOption == nil || *closed.AnswerOption != loginAskAcknowledgeOption {
		t.Fatalf("ask answer option = %v, want %q", closed.AnswerOption, loginAskAcknowledgeOption)
	}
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
