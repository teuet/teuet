package integration

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"reflect"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/testutil/testcmd"
)

const crashReady = "park transaction reached the crash point\n"

// parkBarrier pauses a real SQLite update after the command's writes or after COMMIT.
type parkBarrier struct {
	store.Store
	beforeCommit bool
}

func (b parkBarrier) Update(ctx context.Context, write func(store.Tx) error) error {
	err := b.Store.Update(ctx, func(tx store.Tx) error {
		if err := write(tx); err != nil {
			return err
		}
		if b.beforeCommit {
			return stopAtBarrier(ctx)
		}
		return nil
	})
	if err == nil {
		return stopAtBarrier(ctx)
	}
	return err
}

func stopAtBarrier(ctx context.Context) error {
	if _, err := io.WriteString(os.Stdout, crashReady); err != nil {
		return err
	}
	<-ctx.Done()
	return ctx.Err()
}

// P0-28–30: kill an L0 worker on either side of COMMIT while its park call is in flight.
func TestCrashRecovery(t *testing.T) {
	if phase := os.Getenv("TEUET_TEST_CRASH_PHASE"); phase != "" {
		check(t, os.RemoveAll(binaryDir)) // The kill leaves TestMain no time for it.
		ctx := t.Context()
		db, err := store.OpenSQLite(ctx, os.Getenv("TEUET_TEST_CRASH_DB"))
		check(t, err)
		defer db.Close()
		svc := service(parkBarrier{Store: db, beforeCommit: phase == "before"}, &clock{at: epoch.Add(time.Second)}, newIDs(t))
		d, err := svc.Dossier(ctx, domain.ID(os.Getenv("TEUET_TEST_CRASH_DOSSIER")))
		check(t, err)
		_, err = park(ctx, svc, d)
		t.Fatalf("park returned before the test killed the process: %v", err)
	}

	for _, tc := range []struct {
		phase string
		state domain.DossierState
	}{{"before", domain.DossierOpen}, {"after", domain.DossierParked}} {
		t.Run(tc.phase, func(t *testing.T) {
			f := newLedger(t)
			d := f.create(f.draft("Recover a parked dossier after a crash"))
			initial := pairedEvents(t, f.db)
			worker, err := os.Executable()
			check(t, err)
			ctx, cancel := context.WithTimeout(t.Context(), testcmd.WaitTimeout)
			defer cancel()
			cmd := exec.CommandContext(ctx, worker, "-test.run=^TestCrashRecovery$")
			cmd.Env = append(os.Environ(), "TEUET_TEST_CRASH_PHASE="+tc.phase, "TEUET_TEST_CRASH_DB="+f.path,
				"TEUET_TEST_CRASH_DOSSIER="+string(d.ID))
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			out, err := cmd.StdoutPipe()
			check(t, err)
			check(t, cmd.Start())

			line, readErr := bufio.NewReader(out).ReadString('\n')
			killErr := cmd.Process.Kill()
			waitErr := cmd.Wait()
			if readErr != nil || line != crashReady || killErr != nil || waitErr == nil {
				t.Fatalf("failed to kill park at %s boundary: stdout %q, read %v, kill %v, wait %v, stderr %s",
					tc.phase, line, readErr, killErr, waitErr, &stderr)
			}

			recovered, err := store.OpenSQLite(t.Context(), f.path)
			check(t, err)
			t.Cleanup(func() { check(t, recovered.Close()) })
			svc := service(recovered, f.time, newIDs(t))
			current, err := svc.Dossier(t.Context(), d.ID)
			check(t, err)
			equal(t, "recovered state", current.State, tc.state)
			audit := pairedEvents(t, recovered)
			checkSQLPairs(t, sqlLedger(t, f.path, true))
			if tc.phase == "before" {
				if !reflect.DeepEqual(d, current) || !reflect.DeepEqual(initial, audit) {
					t.Fatal("uncommitted park left a state change or ledger events after the crash")
				}
				return
			}
			equal(t, "recovered revision", current.Rev, d.Rev+1)
			committed := revisionEvent(t, audit, current)
			if current.ParkReason == nil || current.ParkReason.Kind != domain.ParkSteer || len(audit) <= len(initial) ||
				!reflect.DeepEqual(initial, audit[:len(initial)]) {
				t.Fatalf("committed park lost its reason or changed earlier events: %+v", current)
			}

			seen := make(map[domain.ID]bool)
			for attempt := range 2 {
				page, err := svc.Outbox(t.Context(), 0, len(audit)+1)
				check(t, err)
				equal(t, "recovered outbox count", len(page), len(audit))
				redelivery := 0
				for i, row := range page {
					if !reflect.DeepEqual(row.Event, audit[i]) {
						t.Fatalf("replayed event %s differs from its audit row", row.Event.EventID)
					}
					if seen[row.Event.EventID] {
						redelivery++
					}
					seen[row.Event.EventID] = true
				}
				equal(t, "deduplicated redelivery count", redelivery, attempt*len(page))
			}
			if !seen[committed.EventID] {
				t.Fatalf("committed revision %v is missing from outbox delivery", committed.EventID)
			}
			unchanged, err := svc.Dossier(t.Context(), d.ID)
			check(t, err)
			equal(t, "redelivery leaves revision", unchanged.Rev, current.Rev)
		})
	}
}

// P0-01: the same L0 command and injected values on equivalent ledgers have equal results.
func TestDeterministicParkDecision(t *testing.T) {
	t.Parallel()
	type snapshot struct {
		dossier domain.Dossier
		result  steer.Result
		audit   []domain.AuditRow
	}
	execute := func() snapshot {
		f := newLedgerWithIDs(t, &ids{prefix: "yyy"}) // both executions replay one ID sequence
		d := f.create(f.draft("Check deterministic lifecycle behavior"))
		f.time.at = epoch.Add(time.Minute)
		result, err := park(t.Context(), f.l0, d)
		check(t, err)
		equal(t, "park applied", result.Outcome, steer.Applied)
		return snapshot{f.dossier(d.ID), result, pairedEvents(t, f.db)}
	}
	a, b := execute(), execute()
	if !reflect.DeepEqual(a, b) {
		t.Fatalf("repeated decisions differ: %+v vs %+v", a, b)
	}
}
