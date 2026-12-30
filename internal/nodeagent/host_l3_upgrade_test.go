package nodeagent

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/testutil"
)

func TestHostedAutoUpgradeWaitsAndRollsBack(t *testing.T) {
	skipOnWindows(t, "the hosted supervisor runs on Linux or macOS")
	server, _ := fakeReleaseServer(t, upgradeVersion, upgradeAsset, []byte("candidate"))
	u, bin := newTestUpgrader(t, server.URL)
	client := &hostedRunClient{}
	ctx := t.Context()
	clock := &movingClock{at: baseTime}
	cfg := Config{NodeID: "node", StateDir: t.TempDir(), Version: "v0.1.0", Upgrader: u,
		NodeConfig: NodeConfig{UpgradePolicy: UpgradePolicy{Mode: UpgradeModeAuto},
			HostL3: &HostL3Spec{Member: "alice", Runtime: "codex"}}}
	a := New(cfg, client, nil, nil, nil, nil, clock).(*agent)
	a.targetVersion = upgradeVersion
	h := a.hostL3
	h.leaseEpoch, h.startedAt, h.useTmux = 1, baseTime, true
	h.aliveOverride = func() bool { return true }
	h.waitNews = nil
	status := "busy"
	h.sessionStatus = func(context.Context) string { return status }
	doctors, starts, releases := 0, 0, 0
	becomesBusy := false
	u.Doctor = func(context.Context, string, []string) error {
		doctors++
		if becomesBusy {
			status = "busy"
		}
		return nil
	}
	u.CheckHostProcess = func(context.Context, string) error {
		starts++
		return errors.New("candidate failed to heartbeat")
	}
	u.ExecHost = func(string, string) error { t.Fatal("exec ran after failed startup"); return nil }
	client.onRelease = func(context.Context) error { releases++; return nil }

	if a.checkUpgrade(ctx) || doctors != 0 {
		t.Fatalf("busy host tried to upgrade, doctor checks = %d", doctors)
	}
	status = sessionIdle
	h.quietUntil = baseTime.Add(time.Minute)
	if a.checkUpgrade(ctx) || doctors != 0 {
		t.Fatalf("host tried to upgrade during compaction, doctor checks = %d", doctors)
	}
	clock.at = h.quietUntil.Add(l3UnknownIdleDelay)
	h.useTmux = false
	if a.checkUpgrade(ctx) || doctors != 0 {
		t.Fatalf("plain child tried to upgrade, doctor checks = %d", doctors)
	}
	h.useTmux = true
	becomesBusy = true
	if a.checkUpgrade(ctx) || doctors != 1 || starts != 0 || a.upgradeFailure != nil {
		t.Fatal("host became busy during doctor and did not defer cleanly")
	}
	becomesBusy = false
	status = sessionIdle
	if a.checkUpgrade(ctx) || doctors != 2 || starts != 1 || releases != 0 || h.handingOff {
		t.Fatalf("failed startup changed host state: doctor=%d, starts=%d, releases=%d, transferring=%t",
			doctors, starts, releases, h.handingOff)
	}
	if data, err := os.ReadFile(bin); err != nil || string(data) != "old binary" {
		t.Fatalf("installed binary after rollback = %q, %v", data, err)
	}
	if a.upgradeFailure == nil || *a.upgradeFailure != errUpgradeStart.Error() {
		t.Fatalf("failed startup was not reported: %v", a.upgradeFailure)
	}
}

func TestHostedAutoUpgradeUnknownStatusUsesIdleDelay(t *testing.T) {
	skipOnWindows(t, "the hosted supervisor runs on Linux or macOS")
	server, _ := fakeReleaseServer(t, upgradeVersion, upgradeAsset, []byte("candidate"))
	u, _ := newTestUpgrader(t, server.URL)
	client := &hostedRunClient{}
	ctx := t.Context()
	clock := &movingClock{at: baseTime}
	cfg := Config{NodeID: "node", StateDir: t.TempDir(), Version: "v0.1.0", Upgrader: u,
		NodeConfig: NodeConfig{UpgradePolicy: UpgradePolicy{Mode: UpgradeModeAuto},
			HostL3: &HostL3Spec{Member: "alice", Runtime: "codex"}}}
	a := New(cfg, client, nil, nil, nil, nil, clock).(*agent)
	a.targetVersion = upgradeVersion
	h := a.hostL3
	h.leaseEpoch, h.startedAt, h.useTmux = 1, baseTime, true
	h.aliveOverride = func() bool { return true }
	h.waitNews = nil
	h.sessionStatus = func(context.Context) string { return "" }
	doctors := 0
	u.Doctor = func(context.Context, string, []string) error { doctors++; return nil }
	u.CheckHostProcess = func(context.Context, string) error { return nil }
	u.ExecHost = func(string, string) error { return nil }

	if a.checkUpgrade(ctx) || doctors != 0 {
		t.Fatalf("unknown-status host upgraded right after launch, doctor checks = %d", doctors)
	}
	clock.at = baseTime.Add(l3UnknownIdleDelay)
	if !a.checkUpgrade(ctx) || doctors != 1 || !h.handingOff {
		t.Fatalf("unknown-status host did not upgrade after idle delay: doctor=%d, handingOff=%t", doctors, h.handingOff)
	}
}

func TestHostedAutoUpgradeAdoptsWindowAndPendingNews(t *testing.T) {
	skipOnWindows(t, "the hosted supervisor runs on Linux or macOS")
	if !hasTmux() {
		t.Skip("tmux not on PATH")
	}
	for _, external := range []bool{false, true} {
		name := "release"
		if external {
			name = "already installed"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			t.Setenv("TMUX_TMPDIR", testutil.SocketDir(t))
			t.Setenv("TMUX", "")
			t.Setenv("LC_ALL", "C")
			t.Cleanup(func() { _ = tmuxCommand(context.Background(), "kill-server").Run() })
			clock := fixedClock{at: baseTime}
			client, owner := hostedUpgradeClient(t, clock)
			svc, node := client.service, client.node
			state := t.TempDir()
			spec := HostL3Spec{Member: owner.ID, Runtime: hostedRuntimeForTest(t),
				ExtraArgs: hostedRuntimeArgs(filepath.Join(state, "started"), "fresh")}
			var releaseURL string
			if !external {
				candidate, _ := fakeReleaseServer(t, upgradeVersion, upgradeAsset, []byte("candidate"))
				releaseURL = candidate.URL
			}
			u, bin := newTestUpgrader(t, releaseURL)
			doctored := false
			u.Doctor = func(context.Context, string, []string) error { doctored = true; return nil }
			checked := false
			var handover string
			if external {
				if err := os.WriteFile(bin, []byte("#!/bin/sh\nprintf '%s\\n' '"+upgradeVersion+"'\n"), 0o755); err != nil {
					t.Fatal(err)
				}
				seedPreviousUpgrade(t, bin)
			}
			cfg := Config{NodeID: node.ID, StateDir: state, Version: "v0.1.0", Upgrader: u,
				NodeConfig: NodeConfig{HostL3: &spec, UpgradePolicy: UpgradePolicy{Mode: UpgradeModeAuto}}}
			cfg.FormatL3News = func(res domain.WaitInboxResult) string { return strings.Join(res.Summary, "\n") }
			newHost := func(cfg Config, cursor string) *agent {
				a := New(cfg, client, nil, nil, nil, nil, clock).(*agent)
				h := a.hostL3
				h.brief = func(context.Context) (string, error) { return `{"cursor":` + cursor + `}`, nil }
				h.journal, h.probe, h.waitNews = nil, nil, nil
				h.sessionStatus = func(context.Context) string { return sessionIdle }
				return a
			}
			old := newHost(cfg, "7")
			if err := old.sendHeartbeat(ctx); err != nil {
				t.Fatal(err)
			}
			original, err := old.hostL3.findSession(ctx)
			if err != nil || original.tmuxID == "" {
				t.Fatalf("initial tmux session = %+v, %v", original, err)
			}
			defer old.hostL3.stopSession()
			leaseEpoch := old.hostL3.leaseEpoch
			u.ExecHost = func(_, passed string) error {
				handover = passed
				if strings.Contains(passed, old.hostL3.proof) {
					t.Error("the handover carries the proof")
				}
				writeAsHosted(t, svc, owner, original.path)
				foreign := old.hostL3.leaseRequest(leaseEpoch)
				foreign.Instance, foreign.ProofHash = "foreign", domain.SHA256Hex([]byte("foreign"))
				for _, foreign.Acquire = range []bool{false, true} {
					if _, err := svc.RequestHostL3(ctx, node, foreign); !errors.Is(err, kernel.ErrStaleEpoch) {
						t.Errorf("foreign host during the handover, acquire=%t: %v", foreign.Acquire, err)
					}
				}
				return nil
			}
			news := domain.WaitInboxResult{Cursor: 8, Summary: []string{"Check the release"}}
			// An answer arrives while startup is checked. The old host leaves its
			// cursor at 7 so the adopter can read the event again.
			old.hostL3.waitNews = func(ctx context.Context, _ int64) (domain.WaitInboxResult, error) {
				<-ctx.Done()
				return domain.WaitInboxResult{}, ctx.Err()
			}
			u.CheckHostProcess = func(context.Context, string) error {
				checked = true
				old.hostL3.waitAnswer = make(chan l3WaitAnswer, 1)
				old.hostL3.waitAnswer <- l3WaitAnswer{result: news}
				return nil
			}
			if err := old.Run(ctx, ctx); !errors.Is(err, ErrUpgraded) || !checked || handover == "" || doctored == external {
				t.Fatalf("upgrade: %v, checked=%t, handover=%q, doctored=%t", err, checked, handover, doctored)
			}
			previous := "old binary"
			if external {
				previous = "previous"
			}
			if data, err := os.ReadFile(previousUpgradeBinary(bin)); err != nil || string(data) != previous {
				t.Fatalf("previous binary = %q, %v", data, err)
			}

			writeAsHosted(t, svc, owner, original.path)

			cfg.Version, cfg.HostHandover = upgradeVersion, handover
			replacement := newHost(cfg, "8")
			if err := replacement.sendHeartbeat(ctx); err != nil {
				t.Fatal(err)
			}
			h := replacement.hostL3
			defer h.shutdown()
			if h.child.tmuxID != original.tmuxID || h.child.pid != original.pid || h.sessionPath != original.path ||
				h.leaseEpoch != leaseEpoch || h.sessionAuthority() != old.hostL3.sessionAuthority() {
				t.Fatalf("replacement changed the session or its lease: %+v, epoch %d", h.child, h.leaseEpoch)
			}
			writeAsHosted(t, svc, owner, original.path)
			if err := h.loadNews(); err != nil || h.news.Cursor != 7 {
				t.Fatalf("replacement cursor = %+v, %v", h.news, err)
			}
			h.waitAnswer = make(chan l3WaitAnswer, 1)
			h.waitAnswer <- l3WaitAnswer{result: news}
			h.waitNews = old.hostL3.waitNews
			var wakes []string
			h.wakeOverride = func(_ context.Context, text string) error { wakes = append(wakes, text); return nil }
			if err := h.tendNews(ctx); err != nil {
				t.Fatal(err)
			}
			if err := h.tendNews(ctx); err != nil {
				t.Fatal(err)
			}
			h.cancelWait()
			if len(wakes) != 1 || !strings.Contains(wakes[0], "Check the release") || h.news.Cursor != 8 || h.news.untold() {
				t.Fatalf("news after adoption: %q, %+v", wakes, h.news)
			}

			// The next epoch ends the lease of both. A process that continued it
			// but has yet to adopt the session still ends that session.
			late := newHost(cfg, "8")
			if _, err := svc.SwitchL3(ctx, owner, kernel.L3SwitchRequest{Mode: domain.L3Hosted, Runtime: spec.Runtime, ExpectedEpoch: &leaseEpoch}); err != nil {
				t.Fatal(err)
			}
			if _, err := svc.RequestHostL3(ctx, node, old.hostL3.leaseRequest(leaseEpoch)); !errors.Is(err, kernel.ErrStaleEpoch) {
				t.Fatalf("old process renewed after the epoch moved on: %v", err)
			}
			_ = late.sendHeartbeat(ctx)
			if live, err := h.alive(ctx); live || err != nil || late.hostL3.leaseEpoch != 0 {
				t.Fatalf("session after its lease ended: live=%t, %v, epoch=%d", live, err, late.hostL3.leaseEpoch)
			}
		})
	}
}

func hostedUpgradeClient(t *testing.T, clock domain.Clock) (*hostedRunClient, domain.Principal) {
	t.Helper()
	svc := kernel.New(openTestLedger(t), clock, &atomicIDs{}, kernel.Config{TargetVersion: upgradeVersion}, nil, nil)
	owner := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	node := domain.Principal{ID: "node", Kind: domain.PrincipalNode}
	if _, err := svc.RegisterNode(t.Context(), owner, kernel.RegisterNodeRequest{
		ID: node.ID, TokenHash: domain.SHA256Hex([]byte("node")),
	}); err != nil {
		t.Fatal(err)
	}
	return &hostedRunClient{service: svc, node: node}, owner
}

// writeAsHosted writes a journal with the authority in the session file, as a
// planner command of the hosted session does.
func writeAsHosted(t *testing.T, svc kernel.Service, owner domain.Principal, path string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	number, proof, _ := strings.Cut(string(data), ".")
	epoch, err := strconv.ParseInt(number, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	version := 0
	if journal, err := svc.L3JournalShow(t.Context(), owner, owner.ID); err == nil {
		version = journal.Version
	}
	ctx := kernel.WithL3Session(t.Context(), epoch, domain.SHA256Hex([]byte(proof)))
	if _, err := svc.L3JournalSet(ctx, owner, kernel.L3JournalRequest{Content: "Release", ExpectedVersion: &version}); err != nil {
		t.Errorf("supervisor write during the upgrade: %v", err)
	}
}

// lostReplies commits renewals but loses that many of their replies.
type lostReplies struct {
	*hostedRunClient
	lost int
}

func (c *lostReplies) RequestHostL3(ctx context.Context, req kernel.HostL3Request) (domain.HostedL3Lease, error) {
	lease, err := c.hostedRunClient.RequestHostL3(ctx, req)
	if err == nil && c.lost > 0 {
		c.lost--
		return domain.HostedL3Lease{}, errors.New("reply lost")
	}
	return lease, err
}

func TestHostedUpgradeKeepsTheLeaseWhenTheHandoverFails(t *testing.T) {
	skipOnWindows(t, "the hosted supervisor runs on Linux or macOS")
	for _, tc := range []struct {
		name     string
		lost     int
		execErr  error
		upgraded bool
	}{
		{name: "one lost reply", lost: 1, upgraded: true},
		{name: "unconfirmed lease", lost: 2},
		{name: "new binary does not start", execErr: errors.New("exec format error")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, clock := t.Context(), fixedClock{at: baseTime}
			base, owner := hostedUpgradeClient(t, clock)
			client := &lostReplies{hostedRunClient: base}
			client.onRelease = func(context.Context) error { t.Error("upgrade released the lease"); return nil }
			server, _ := fakeReleaseServer(t, upgradeVersion, upgradeAsset, []byte("candidate"))
			u, bin := newTestUpgrader(t, server.URL)
			u.Doctor = func(context.Context, string, []string) error { return nil }
			u.CheckHostProcess = func(context.Context, string) error { return nil }
			execErr, executed := tc.execErr, 0
			u.ExecHost = func(string, string) error { executed++; return execErr }
			a := New(Config{NodeID: "node", StateDir: t.TempDir(), Version: "v0.1.0", Upgrader: u, Stderr: io.Discard,
				NodeConfig: NodeConfig{UpgradePolicy: UpgradePolicy{Mode: UpgradeModeAuto},
					HostL3: &HostL3Spec{Member: owner.ID, Runtime: "codex"}}}, client, nil, nil, nil, nil, clock).(*agent)
			h := a.hostL3
			h.brief, h.journal, h.probe, h.waitNews = nil, nil, nil, nil
			h.launchOverride = func(context.Context, string) error { return nil }
			h.aliveOverride = func() bool { return true }
			h.attentionProbe = func(context.Context) domain.L3AttentionKind { return "" }
			h.sessionStatus = func(context.Context) string { return sessionIdle }
			if err := a.sendHeartbeat(ctx); err != nil {
				t.Fatal(err)
			}
			h.useTmux = true
			authority := h.sessionAuthority()

			client.lost = tc.lost
			if upgraded := a.checkUpgrade(ctx); upgraded != tc.upgraded || (executed == 1) != (tc.upgraded || tc.execErr != nil) {
				t.Fatalf("upgraded=%t, executed=%d", upgraded, executed)
			}
			writeAsHosted(t, base.service, owner, h.sessionPath)
			if tc.upgraded {
				return
			}
			if data, err := os.ReadFile(bin); err != nil || string(data) != "old binary" {
				t.Fatalf("installed binary = %q, %v", data, err)
			}
			if err := a.sendHeartbeat(ctx); err != nil || h.stopErr != nil || h.sessionAuthority() != authority {
				t.Fatalf("old host did not keep its lease: %v, %v", err, h.stopErr)
			}
			execErr = nil
			if !a.checkUpgrade(ctx) {
				t.Fatal("the upgrade was not tried again")
			}
		})
	}
}

// A host that upgrades nothing itself, as before v0.11.0, or that crashed, leaves
// only its session file behind.
func TestHostContinuesTheLeaseOfAHostThatIsGone(t *testing.T) {
	skipOnWindows(t, "the hosted supervisor runs on Linux or macOS")
	if !hasTmux() {
		t.Skip("tmux not on PATH")
	}
	ctx := t.Context()
	t.Setenv("TMUX_TMPDIR", testutil.SocketDir(t))
	t.Setenv("TMUX", "")
	t.Cleanup(func() { _ = tmuxCommand(context.Background(), "kill-server").Run() })
	clock := fixedClock{at: baseTime}
	base, owner := hostedUpgradeClient(t, clock)
	client := &lostReplies{hostedRunClient: base}
	state := t.TempDir()
	cfg := Config{NodeID: "node", StateDir: state, Stderr: io.Discard, NodeConfig: NodeConfig{HostL3: &HostL3Spec{
		Member: owner.ID, Runtime: hostedRuntimeForTest(t), ExtraArgs: hostedRuntimeArgs(filepath.Join(state, "started"), "fresh")}}}
	newHost := func() *agent {
		a := New(cfg, client, nil, nil, nil, nil, clock).(*agent)
		h := a.hostL3
		h.brief, h.journal, h.probe, h.waitNews = nil, nil, nil, nil
		return a
	}
	if err := CheckHostSuccession(ctx, cfg, client); err == nil {
		t.Fatal("a new host could continue without a session")
	}
	old := newHost()
	if err := old.sendHeartbeat(ctx); err != nil {
		t.Fatal(err)
	}
	defer old.hostL3.stopSession()
	client.lost = 1
	if err := CheckHostSuccession(ctx, cfg, client); err == nil {
		t.Fatal("a lost reply counted as confirmed")
	}
	if err := CheckHostSuccession(ctx, cfg, client); err != nil {
		t.Fatal(err)
	}
	if err := old.sendHeartbeat(ctx); err != nil || old.hostL3.stopErr != nil {
		t.Fatalf("the check disturbed the running host: %v, %v", err, old.hostL3.stopErr)
	}

	next := newHost()
	client.lost = 1
	if err := next.sendHeartbeat(ctx); err == nil || next.hostL3.leaseEpoch != 0 {
		t.Fatalf("after a lost reply: %v, epoch %d", err, next.hostL3.leaseEpoch)
	}
	if err := next.sendHeartbeat(ctx); err != nil {
		t.Fatal(err)
	}
	h := next.hostL3
	if h.sessionAuthority() != old.hostL3.sessionAuthority() || h.instance != old.instance || next.instance != old.instance ||
		h.sessionPath != old.hostL3.sessionPath || h.child.pid != old.hostL3.child.pid {
		t.Fatalf("the new host did not continue lease and session: epoch %d, instance %q, %+v", h.leaseEpoch, h.instance, h.child)
	}
	writeAsHosted(t, base.service, owner, h.sessionPath)

	// Without the file nothing proves the lease, so the next host registers as usual.
	if err := os.Remove(h.sessionPath); err != nil {
		t.Fatal(err)
	}
	if err := newHost().hostL3.resumeLease(ctx); err != nil {
		t.Fatalf("a missing session file keeps the next host from registering: %v", err)
	}
}
