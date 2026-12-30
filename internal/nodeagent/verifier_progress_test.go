package nodeagent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/testutil/testcmd"
)

type verifierProgressClock struct{ minutes atomic.Int64 }

func (c *verifierProgressClock) Now() time.Time {
	return baseTime.Add(time.Duration(c.minutes.Load()) * time.Minute)
}

func TestLeaseTrackingStartsWithoutProgress(t *testing.T) {
	for _, delay := range []time.Duration{0, time.Second} {
		t.Run(delay.String(), func(t *testing.T) {
			clock := fixedClock{at: baseTime.Add(delay)}
			client := &fakeKernelClient{}
			a := New(Config{NodeID: "node-1"}, client, nil, nil, nil, nil, clock).(*agent)
			run := domain.Run{ID: "run-1", LeaseEpoch: 1, LastEventAt: ptr(baseTime)}
			defer a.trackLease(run)()
			check := func(epoch int64) {
				t.Helper()
				leases := a.snapshotLeases()
				if len(leases) != 1 || leases[0].LeaseEpoch != epoch || !leases[0].LastEventAt.IsZero() {
					t.Fatalf("tracked leases = %+v, want epoch %d with zero progress", leases, epoch)
				}
			}
			check(run.LeaseEpoch)
			a.lastEvent[run.ID] = baseTime.Add(time.Minute)
			run.LeaseEpoch++
			defer a.trackLease(run)()
			check(run.LeaseEpoch)
		})
	}
}

func TestVerifierOutputKeepsLeaseActive(t *testing.T) {
	t.Parallel()
	// Send enough output to require multiple reads at each checkpoint while
	// keeping the evidence scan small under the race detector.
	const output = `head -c 131072 /dev/zero | tr '\000' .; printf '\nphase %s complete\n' "$phase"`
	for _, tc := range []struct {
		name, command string
		silent        bool
	}{
		{"stdout", output, false},
		{"stderr", "{ " + output + "; } >&2", false},
		{"no output", ":", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			// The ready line follows any Git shell startup warning on the same
			// stream. After that, even the silent child signals each phase on disk.
			spec := fmt.Sprintf(`cd %q || exit 1
				printf 'ready\n' >&2
				for phase in 10 21; do
					while ! test -f "go-$phase"; do sleep .01; done
					%s
					: >"done-$phase"
				done
				while ! test -f finish; do sleep .01; done`, dir, tc.command)
			pull := verifierRunPull(t, "run-1")
			brief, err := json.Marshal(verifyBriefPayload{Checks: []domain.Check{
				{ID: "probe", Kind: domain.CheckProbe, Spec: spec, Required: true},
			}})
			if err != nil {
				t.Fatal(err)
			}
			pull.Brief = string(brief)
			clock := &verifierProgressClock{}
			pull.Run.QueuedAt, pull.Run.NodeID = baseTime, "node-1"
			pull.Run.LastEventAt = ptr(baseTime)
			pull.Run.Runtime, pull.Run.PoolID = "fake", "pool-1"
			pull.Run.LeaseExpiresAt = ptr(baseTime.Add(2 * time.Minute))
			db, l0, eng := verifierProgressLedger(t, *pull.Run, clock)
			client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{pull}}
			a := New(Config{NodeID: pull.Run.NodeID, HeartbeatInterval: time.Hour},
				client, nil, nil, nil, plugin.NewCommandVerifier(t.TempDir()), clock).(*agent)

			ctx, cancel := context.WithTimeout(t.Context(), testcmd.WaitTimeout)
			done := make(chan struct{})
			var runErr error
			go func() {
				defer close(done)
				_, runErr = a.RunOnce(ctx)
			}()
			defer func() {
				cancel()
				<-done
			}()
			signal := func(name string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}

			// Renew the effective lease at each simulated minute while the same child runs.
			for minute := int64(0); minute <= 21; minute++ {
				clock.minutes.Store(minute)
				if minute == 0 {
					waitVerifierProgress(t, ctx, a, "ready")
				} else if minute == 10 || minute == 21 {
					signal(fmt.Sprintf("go-%d", minute))
					marker := filepath.Join(dir, fmt.Sprintf("done-%d", minute))
					if err := testcmd.WaitFor(ctx, func() bool {
						_, err := os.Stat(marker)
						return err == nil
					}); err != nil {
						t.Fatalf("wait for phase %d marker: %v, leases %+v", minute, err, a.snapshotLeases())
					}
					if !tc.silent {
						waitVerifierProgress(t, ctx, a, fmt.Sprintf("phase %d complete", minute))
					}
				}
				if err := a.sendHeartbeat(ctx); err != nil {
					t.Fatal(err)
				}
				request := client.lastHeartbeat()
				actor := domain.Principal{ID: pull.Run.NodeID, Kind: domain.PrincipalNode}
				if _, err := l0.Heartbeat(ctx, actor, request); err != nil {
					t.Fatal(err)
				}
			}

			if err := db.Update(ctx, func(tx store.Tx) error {
				stored, err := tx.Run(ctx, pull.Run.ID)
				if err != nil {
					return err
				}
				wantCheck := domain.CheckProgress{ID: "probe", Since: baseTime, LastLine: "ready"}
				if !tc.silent {
					wantCheck.LastLine = "phase 21 complete"
				}
				if len(stored.Checks) != 1 || stored.Checks[0].ID != wantCheck.ID ||
					!stored.Checks[0].Since.Equal(wantCheck.Since) || stored.Checks[0].LastLine != wantCheck.LastLine {
					t.Errorf("persisted check progress = %+v, want %+v", stored.Checks, wantCheck)
				}
				wantEvent := clock.Now()
				if tc.silent {
					wantEvent = baseTime
				}
				if stored.LastEventAt == nil || !stored.LastEventAt.Equal(wantEvent) {
					t.Errorf("persisted last_event_at = %v, want %v, checks %+v", stored.LastEventAt, wantEvent, stored.Checks)
				}
				result, err := eng.RunDetectors(ctx, tx, nil, nil, nil, clock.Now())
				if err != nil {
					return err
				}
				for _, kind := range []domain.AlertKind{domain.AlertRunSilent, domain.AlertLoop} {
					got := slices.ContainsFunc(result.Opened, func(alert domain.Alert) bool {
						return alert.Kind == kind
					})
					if got != tc.silent {
						t.Errorf("%s after 21 minutes of %s = %t, want %t", kind, tc.name, got, tc.silent)
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			signal("finish")
			<-done
			if runErr != nil {
				t.Fatalf("finish verifier run: %v", runErr)
			}
		})
	}
}

func waitVerifierProgress(t *testing.T, ctx context.Context, a *agent, line string) {
	t.Helper()
	if err := testcmd.WaitFor(ctx, func() bool {
		leases := a.snapshotLeases()
		return len(leases) == 1 && len(leases[0].Checks) == 1 && leases[0].Checks[0].LastLine == line
	}); err != nil {
		t.Fatalf("wait for %q: %v, leases %+v", line, err, a.snapshotLeases())
	}
}

func verifierProgressLedger(t *testing.T, run domain.Run, clock domain.Clock) (store.Database, kernel.Service, audit.Engine) {
	t.Helper()
	ctx := t.Context()
	db := openTestLedger(t)
	ids := &testIDs{}
	l0 := kernel.New(db, clock, ids, kernel.Config{}, nil, nil)
	owner := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	if _, err := l0.RegisterNode(ctx, owner, kernel.RegisterNodeRequest{
		ID: run.NodeID, Owner: owner.ID, TokenHash: domain.Hash(strings.Repeat("a", 64)),
		Runtimes: []string{"fake"}, QuotaSharing: domain.QuotaOwnOnly,
	}); err != nil {
		t.Fatal(err)
	}
	obj, err := l0.CreateObjective(ctx, owner, "Verify builds", 1)
	if err != nil {
		t.Fatal(err)
	}
	kr, err := l0.CreateKeyResult(ctx, owner, obj.ID, "Detect stalled builds")
	if err != nil {
		t.Fatal(err)
	}
	failure := domain.FailureVerificationDefect
	d := domain.Dossier{
		ID: *run.DossierID, KRID: kr.ID, Rev: 1, State: domain.DossierRunning, WaitingOn: domain.WaitNone,
		Owner: owner.ID, CreatedBy: owner, CreatedAt: baseTime, LastEventAt: baseTime,
		Intent: domain.Intent{Rev: 1, SHA256: domain.Hash(strings.Repeat("b", 64)), IntentDraft: domain.IntentDraft{Goal: "Verify output"}},
		Attempts: []domain.Attempt{
			{AttemptNo: 1, IntentRev: 1, FailureClass: &failure},
			{AttemptNo: 2, IntentRev: 1, FailureClass: &failure},
		},
	}
	if err := db.Update(ctx, func(tx store.Tx) error {
		if err := tx.InsertDossier(ctx, d, domain.AuditRow{
			EventID: ids.NewID(), Kind: domain.EventDossierCreated, EntityKind: domain.EntityDossier,
			EntityID: d.ID, DossierID: &d.ID, DossierRev: &d.Rev, Actor: owner, At: baseTime,
		}); err != nil {
			return err
		}
		return tx.InsertRun(ctx, run, domain.AuditRow{
			EventID: ids.NewID(), Kind: domain.EventRunStarted, EntityKind: domain.EntityRun,
			EntityID: run.ID, DossierID: &d.ID, Actor: owner, At: baseTime,
		})
	}); err != nil {
		t.Fatal(err)
	}
	return db, l0, audit.New(ids)
}
