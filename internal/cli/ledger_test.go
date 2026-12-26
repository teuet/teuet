package cli

import (
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/testutil"
	"github.com/teuet/teuet/internal/work"
)

func newTestLedgerHome(t *testing.T) string {
	requireTestServer(t)
	t.Helper()
	home := testutil.SocketDir(t)
	if err := initialize(t.Context(), home, testActor.ID, store.OpenSQLite); err != nil {
		t.Fatal(err)
	}
	return home
}

// TestLedgerBackupIsConsistentWhileWriterActive pins requirement 1: a `teuet ledger backup` run
// uses `VACUUM INTO`, which takes an online, transactionally consistent snapshot, so it never
// blocks and is never blocked by a concurrent L0 writer. Its audit chain must verify and its
// recorded high-water mark must match the snapshot's actual last outbox row.
func TestLedgerBackupIsConsistentWhileWriterActive(t *testing.T) {
	home := newTestLedgerHome(t)
	path := filepath.Join(home, ledgerName)

	db, err := store.OpenSQLite(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ids := localIDs{testActor.ID}
	svc := kernel.New(db, fixedClock{}, ids, kernel.Config{}, steer.New(ids), work.New(ids))

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			if _, err := svc.CreateObjective(t.Context(), testActor, fmt.Sprintf("Objective %d", i), 1); err != nil {
				return
			}
		}
	}()

	toDir := t.TempDir()
	result, err := runLedgerBackup(t.Context(), home, toDir, 0, fixedClock{})
	close(stop)
	wg.Wait()
	if err != nil {
		t.Fatalf("backup during concurrent writes: %v", err)
	}

	actual := queryOutboxMaxCursor(t, result.SnapshotFile)
	if result.Manifest.AuditHighWaterMark != actual {
		t.Fatalf("manifest high-water mark %d does not match snapshot's last row %d", result.Manifest.AuditHighWaterMark, actual)
	}

	snapDB, err := store.OpenSQLiteReadOnly(t.Context(), result.SnapshotFile)
	if err != nil {
		t.Fatal(err)
	}
	defer snapDB.Close()
	if err := snapDB.View(t.Context(), func(r store.Reader) error {
		chain, err := store.VerifyAuditChain(t.Context(), r)
		if err != nil {
			return err
		}
		if chain.HighWaterMark != actual {
			t.Fatalf("replayed high-water mark %d does not match %d", chain.HighWaterMark, actual)
		}
		return nil
	}); err != nil {
		t.Fatalf("audit chain does not verify: %v", err)
	}
}

func queryOutboxMaxCursor(t *testing.T, path string) int64 {
	t.Helper()
	dsn := url.URL{Scheme: "file", Path: path, RawQuery: url.Values{"mode": {"ro"}}.Encode()}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var cursor int64
	if err := db.QueryRowContext(t.Context(), "SELECT coalesce(max(cursor), 0) FROM outbox").Scan(&cursor); err != nil {
		t.Fatal(err)
	}
	return cursor
}

// TestLedgerVerifyRejectsTamperedSnapshot pins requirement 2: `teuet ledger verify` opens a
// backup read-only, checks its manifest digest against the snapshot's actual bytes, and fails
// loudly, naming the digest mismatch, when they disagree.
func TestLedgerVerifyRejectsTamperedSnapshot(t *testing.T) {
	home := newTestLedgerHome(t)
	toDir := t.TempDir()
	if _, err := runLedgerBackup(t.Context(), home, toDir, 0, fixedClock{}); err != nil {
		t.Fatal(err)
	}

	files, err := manifestFiles(toDir)
	if err != nil || len(files) != 1 {
		t.Fatalf("manifestFiles = %v, %v", files, err)
	}
	manifest, err := readManifest(files[0])
	if err != nil {
		t.Fatal(err)
	}
	snapshotPath := filepath.Join(toDir, manifest.SnapshotFile)

	data, err := os.ReadFile(snapshotPath)
	if err != nil {
		t.Fatal(err)
	}
	// Flip a byte in the SQLite file header's reserved-for-expansion region (offsets 72-91,
	// always zero): structurally inert, so SQLite's own integrity check stays clean and the
	// digest check below is what catches the tamper, pinning requirement 2 specifically
	// rather than requirement 1's unrelated "failed integrity check" path.
	const reservedStart, reservedEnd = 72, 92
	flipped := false
	for i := reservedStart; i < reservedEnd && i < len(data); i++ {
		if data[i] != 0xFF {
			data[i] ^= 0xFF
			flipped = true
			break
		}
	}
	if !flipped {
		t.Fatal("snapshot file header reserved region is unexpectedly all 0xFF")
	}
	if err := os.WriteFile(snapshotPath, data, 0o600); err != nil {
		t.Fatal(err)
	}

	_, err = runLedgerVerify(t.Context(), toDir, fixedClock{})
	if err == nil {
		t.Fatal("expected verify to reject the tampered snapshot")
	}
	if !strings.Contains(err.Error(), "digest mismatch") {
		t.Fatalf("error %q does not name the digest mismatch", err)
	}
}

// TestLedgerBackupRetentionKeepsNewestN pins requirement 3: `--keep N` retains only the newest N
// backups (manifest and snapshot pairs) in the destination directory.
func TestLedgerBackupRetentionKeepsNewestN(t *testing.T) {
	home := newTestLedgerHome(t)
	toDir := t.TempDir()

	const runs, keep = 5, 3
	var want []string
	for i := 0; i < runs; i++ {
		clock := stubClock{at: testTime.Add(time.Duration(i) * time.Minute)}
		result, err := runLedgerBackup(t.Context(), home, toDir, keep, clock)
		if err != nil {
			t.Fatalf("backup run %d: %v", i, err)
		}
		want = append(want, filepath.Base(result.SnapshotFile))
		if len(want) > keep {
			want = want[1:]
		}
	}

	manifests, err := manifestFiles(toDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(manifests) != keep {
		t.Fatalf("got %d manifests, want %d", len(manifests), keep)
	}
	var got []string
	for _, m := range manifests {
		manifest, err := readManifest(m)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, manifest.SnapshotFile)
		if _, err := os.Stat(filepath.Join(toDir, manifest.SnapshotFile)); err != nil {
			t.Fatalf("retained manifest's snapshot file is missing: %v", err)
		}
	}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}

	entries, err := os.ReadDir(toDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2*keep {
		t.Fatalf("directory has %d entries, want %d (snapshot+manifest per kept backup)", len(entries), 2*keep)
	}
}

func TestLedgerBackupListsOnlyNewCASDigests(t *testing.T) {
	ctx := t.Context()
	home, dest := newTestLedgerHome(t), t.TempDir()
	db, err := store.OpenSQLite(ctx, filepath.Join(home, ledgerName))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	insert := func(payload string) string {
		t.Helper()
		hash := domain.SHA256Hex([]byte(payload))
		artifact := domain.Artifact{SHA256: hash, Type: domain.ArtifactOther, SchemaVer: 1,
			CASRef: string(hash), Size: int64(len(payload)), SecretScan: domain.ScanClean}
		event := domain.AuditRow{EventID: domain.ID(hash), Kind: domain.EventArtifactRecorded,
			EntityKind: domain.EntityArtifact, EntityID: domain.ID(hash), Actor: testActor, At: testTime}
		if err := db.Update(ctx, func(tx store.Tx) error { return tx.InsertArtifact(ctx, artifact, event) }); err != nil {
			t.Fatal(err)
		}
		return string(hash)
	}

	var previous backupResult
	for i, payload := range []string{"first artifact", "", "later artifact", ""} {
		var want []string
		if payload != "" {
			want = append(want, insert(payload))
		}
		backup, err := runLedgerBackup(ctx, home, dest, 1, stubClock{at: testTime.Add(time.Duration(i) * time.Hour)})
		if err != nil {
			t.Fatal(err)
		}
		manifest, err := readManifest(backup.ManifestFile)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(manifest.CASObjects, want) {
			t.Fatalf("backup %d digests = %v, want %v", i+1, manifest.CASObjects, want)
		}
		previous = backup
	}
	if err := os.Remove(previous.SnapshotFile); err != nil {
		t.Fatal(err)
	}
	if _, err := runLedgerBackup(ctx, home, dest, 1, stubClock{at: testTime.Add(4 * time.Hour)}); err == nil ||
		!strings.Contains(err.Error(), previous.SnapshotFile) {
		t.Fatalf("backup with missing previous snapshot: %v", err)
	}
}
