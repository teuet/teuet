package store

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil/testcmd"
)

func TestSQLiteProcessCrash(t *testing.T) {
	for _, point := range []string{"before-commit", "after-commit"} {
		t.Run(point, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), testcmd.WaitTimeout)
			defer cancel()

			path := filepath.Join(t.TempDir(), "ledger.sqlite")
			d := makeDossier("d1")
			db := openTestLedger(t, path)
			insertDossiers(t, db, d)
			initial := readEvents(t, db)
			must(t, db.Close())

			child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSQLiteCrashProcess$")
			child.Env = append(os.Environ(), "TEUET_STORE_TEST_CRASH_POINT="+point, "TEUET_STORE_TEST_CRASH_DB="+path)
			stdout, err := child.StdoutPipe()
			must(t, err)
			stdin, err := child.StdinPipe()
			must(t, err)
			must(t, child.Start())
			t.Cleanup(func() {
				_ = child.Process.Kill()
				_ = stdin.Close()
				_ = child.Wait()
			})

			ready, err := bufio.NewReader(stdout).ReadString('\n')
			must(t, err)
			equal(t, ready, "ready\n")
			must(t, child.Process.Kill())
			if err := child.Wait(); err == nil {
				t.Fatal("crash worker exited successfully")
			}

			db = openTestLedger(t, path)
			want := d
			if point == "after-commit" {
				want = parked(d)
				e := dossierEvent("event-crash-park", domain.EventDossierStateChanged, want)
				initial = append(initial, domain.OutboxRow{Cursor: initial[len(initial)-1].Cursor + 1, Event: e})
			}
			equal(t, readDossier(t, db, d.ID), want)
			equal(t, readEvents(t, db), initial)
			equal(t, readEvents(t, db), initial)
			audit := readValue(t, db, func(r Reader) ([]domain.AuditRow, error) { return r.Audit(ctx, AuditFilter{}) })
			audit = withoutPosition(audit)
			equal(t, len(audit), len(initial))
			for i, entry := range initial {
				equal(t, audit[i], entry.Event)
			}
		})
	}
}

func TestSQLiteCrashProcess(t *testing.T) {
	point := os.Getenv("TEUET_STORE_TEST_CRASH_POINT")
	if point == "" {
		return
	}
	ctx := t.Context()
	db := openTestLedger(t, os.Getenv("TEUET_STORE_TEST_CRASH_DB"))
	pause := func() {
		_, err := fmt.Fprintln(os.Stdout, "ready")
		must(t, err)
		_, err = io.Copy(io.Discard, os.Stdin)
		must(t, err)
		t.Fatal("crash controller closed stdin before killing the process")
	}
	must(t, db.Update(ctx, func(tx Tx) error {
		d, err := tx.Dossier(ctx, "d1")
		must(t, err)
		next := parked(d)
		must(t, tx.UpdateDossier(ctx, d.Rev, next, dossierEvent("event-crash-park", domain.EventDossierStateChanged, next)))
		if point == "before-commit" {
			pause()
		}
		return nil
	}))
	pause()
}
