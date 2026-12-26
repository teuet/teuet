package kernel

import (
	"bufio"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

func TestSQLiteFleetWriteBudget(t *testing.T) {
	ctx := t.Context()
	db := unwrap(store.OpenSQLite(ctx, filepath.Join(t.TempDir(), "ledger.sqlite")))(t)
	t.Cleanup(func() { check(t, db.Close()) })
	clock := &manualClock{at: time.Date(2030, 1, 15, 12, 0, 0, 0, time.UTC)}
	ids := &sequentialIDs{}
	svc := New(db, clock, ids, Config{}, nil, nil)
	item := createKnownFixtureItem(t, svc)
	node := unwrap(svc.RegisterNode(ctx, owner, RegisterNodeRequest{
		ID: "worker", TokenHash: domain.SHA256Hex([]byte("example")), Runtimes: []string{"fake"},
	}))(t)
	actor := domain.Principal{ID: node.ID, Kind: domain.PrincipalNode}
	run := domain.Run{
		ID: "active-run", DossierID: &item, Role: domain.RunWorker, Runtime: "fake",
		NodeID: node.ID, LeaseEpoch: 1, LeaseExpiresAt: ptr(clock.at.Add(dispatch.LeaseTTL)),
		QueuedAt: clock.at, IntentRev: 1, PolicyPackVer: "example", RouterStateVer: "example",
	}
	check(t, db.Update(ctx, func(tx store.Tx) error {
		check(t, tx.InsertRun(ctx, run, processorEvent(ids, domain.EventRunLeased, domain.EntityRun, run.ID, &item, clock.at)))
		// Give the loop detector enough attempt history to spill a sort of full rows.
		detail := domain.EventDetail{Changes: []domain.FieldChange{{
			Field: "attempts", After: []byte(`{"summary":"` + strings.Repeat("x", 8<<10) + `"}`),
		}}}
		for range 768 {
			event := processorEvent(ids, domain.EventAttemptRecorded, domain.EntityDossier, item, &item, clock.at)
			event.Detail = detail
			check(t, tx.AppendEvent(ctx, event))
		}
		return nil
	}))

	before := processWriteChars(t)
	for range 4 {
		clock.at = clock.at.Add(30 * time.Second)
		unwrap(svc.Heartbeat(ctx, actor, HeartbeatRequest{
			NodeID: node.ID, Instance: "worker-instance",
			Leases: []domain.LeaseHeartbeat{{RunID: run.ID, LeaseEpoch: run.LeaseEpoch}},
		}))(t)
		unwrap(svc.PullLease(ctx, actor, PullLeaseRequest{NodeID: node.ID, Instance: "worker-instance"}))(t)
		check(t, svc.Sweep(ctx))
	}
	written := processWriteChars(t) - before
	t.Logf("fleet calls wrote %d bytes", written)
	if written > 1<<20 {
		t.Fatalf("fleet calls wrote %d bytes, budget is 1 MiB", written)
	}
	got := unwrap(read(ctx, db, func(r store.Reader) (domain.Run, error) { return r.Run(ctx, run.ID) }))(t)
	equal(t, "lease expiry", got.LeaseExpiresAt.UnixMicro(), clock.at.Add(dispatch.LeaseTTL).UnixMicro())
}

// wchar counts bytes passed to writes, including SQLite's unlinked sort files on tmpfs.
func processWriteChars(t *testing.T) int64 {
	t.Helper()
	file := unwrap(os.Open("/proc/self/io"))(t)
	defer file.Close()
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		if value, ok := strings.CutPrefix(scanner.Text(), "wchar: "); ok {
			return unwrap(strconv.ParseInt(value, 10, 64))(t)
		}
	}
	check(t, scanner.Err())
	t.Fatal("missing wchar in /proc/self/io")
	return 0
}
