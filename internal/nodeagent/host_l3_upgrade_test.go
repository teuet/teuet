package nodeagent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/store"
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
	u.ExecHost = func(string) error { t.Fatal("exec ran after failed startup"); return nil }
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
	u.ExecHost = func(string) error { return nil }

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
			db, err := store.OpenSQLite(ctx, filepath.Join(t.TempDir(), "ledger.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			svc := kernel.New(db, clock, &atomicIDs{}, kernel.Config{TargetVersion: upgradeVersion}, nil, nil)
			owner := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
			node := domain.Principal{ID: "node", Kind: domain.PrincipalNode}
			if _, err := svc.RegisterNode(ctx, owner, kernel.RegisterNodeRequest{
				ID: node.ID, TokenHash: domain.SHA256Hex([]byte("node")),
			}); err != nil {
				t.Fatal(err)
			}
			client := &hostedRunClient{service: svc, node: node}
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
			executed := false
			u.ExecHost = func(string) error { executed = true; return nil }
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
			if err := old.Run(ctx, ctx); !errors.Is(err, ErrUpgraded) || !checked || !executed || doctored == external {
				t.Fatalf("upgrade: %v, checked=%t, executed=%t, doctored=%t", err, checked, executed, doctored)
			}
			previous := "old binary"
			if external {
				previous = "previous"
			}
			if data, err := os.ReadFile(previousUpgradeBinary(bin)); err != nil || string(data) != previous {
				t.Fatalf("previous binary = %q, %v", data, err)
			}

			cfg.Version = upgradeVersion
			replacement := newHost(cfg, "8")
			if err := replacement.sendHeartbeat(ctx); err != nil {
				t.Fatal(err)
			}
			h := replacement.hostL3
			defer h.shutdown()
			if h.child.tmuxID != original.tmuxID || h.child.pid != original.pid || h.sessionPath != original.path ||
				h.leaseEpoch != leaseEpoch+2 {
				t.Fatalf("replacement changed the session or failed to acquire its own lease: %+v, epoch %d", h.child, h.leaseEpoch)
			}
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
		})
	}
}
