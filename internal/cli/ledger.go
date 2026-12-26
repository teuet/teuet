package cli

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// A missing or stale backup never raises an alert object (K7): it is a reading an operator (or,
// once wired, the Fleet view) reads and renders, not kernel state a detector mutates (SPEC §1.3
// K1, K4, §11.6).
const backupStaleAfter = 26 * time.Hour

const (
	backupTimestampLayout = "20060102T150405.000000000Z"
	backupSnapshotSuffix  = ".sqlite"
	backupManifestSuffix  = ".manifest.json"
)

// backupManifest is the sidecar a `teuet ledger backup` run writes next to its snapshot file
// (SPEC §11.6). CASObjects lists only the artifact digests newly referenced since the previous
// manifest, so repeated backups describe an incremental CAS set rather than repeating it whole.
type backupManifest struct {
	SchemaVersion      int       `json:"schema_version"`
	Digest             string    `json:"digest"`
	AuditHighWaterMark int64     `json:"audit_high_water_mark"`
	CreatedAt          time.Time `json:"created_at"`
	SnapshotFile       string    `json:"snapshot_file"`
	CASObjects         []string  `json:"cas_objects,omitempty"`
}

func ledgerCLI(ctx context.Context, args []string, selectDir func() (string, error), target targetOptions, mode outputMode, stdout, stderr io.Writer) int {
	if target != (targetOptions{}) {
		return printError(stderr, errors.New("ledger uses a local ledger"), 2)
	}
	if len(args) == 0 {
		return printError(stderr, errors.New("ledger requires a subcommand: backup, verify, move or compare"), 2)
	}
	switch args[0] {
	case "backup":
		return ledgerBackupCLI(ctx, args[1:], selectDir, mode, stdout, stderr)
	case "verify":
		return ledgerVerifyCLI(ctx, args[1:], mode, stdout, stderr)
	case "move":
		return ledgerPostgresCLI(ctx, args, store.MoveToPostgres, selectDir, mode, stdout, stderr)
	case "compare":
		return ledgerPostgresCLI(ctx, args, store.CompareWithPostgres, selectDir, mode, stdout, stderr)
	default:
		return printError(stderr, fmt.Errorf("unknown ledger subcommand %q (want backup, verify, move or compare)", args[0]), 2)
	}
}

// postgresBackupIsExternal reports (and, if so, prints) that a Postgres ledger is not teuet's
// backup job: Postgres has its own dump/replica tooling, and `VACUUM INTO` is SQLite-only (SPEC
// §11.1, §11.6).
func postgresBackupIsExternal(stdout io.Writer) bool {
	if os.Getenv("TEUET_PG") == "" {
		return false
	}
	fmt.Fprintln(stdout, "Postgres ledger: backup and verification are the database's own job; teuet does nothing.")
	return true
}

func ledgerBackupCLI(ctx context.Context, args []string, selectDir func() (string, error), mode outputMode, stdout, stderr io.Writer) int {
	p := newOperatorOptions("ledger backup")
	to := p.String("to", "", "destination directory for the snapshot (required)")
	keep := p.Int("keep", 0, "retain only the newest N backups in the destination directory (0 keeps every backup)")
	if err := p.parse(args); err != nil {
		return optionResult(err, stdout, stderr)
	}
	if strings.TrimSpace(*to) == "" {
		return printError(stderr, errors.New("--to is required"), 2)
	}
	if *keep < 0 {
		return printError(stderr, errors.New("--keep must not be negative"), 2)
	}
	jsonOut, err := wantJSON(mode, p.outputMode(), stdout)
	if err != nil {
		return printError(stderr, err, 2)
	}
	dir, err := selectDir()
	if err != nil {
		return printError(stderr, err, 1)
	}
	if postgresBackupIsExternal(stdout) {
		return 0
	}
	result, err := runLedgerBackup(ctx, dir, *to, *keep, wallClock{})
	if err != nil {
		return printError(stderr, err, 1)
	}
	text := fmt.Sprintf("Backed up ledger to %s (schema v%d, audit high-water mark %d, kept %d)\n",
		result.SnapshotFile, result.Manifest.SchemaVersion, result.Manifest.AuditHighWaterMark, result.Kept)
	if err := writeOperationOutput(stdout, opResult{data: result, text: text}, jsonOut); err != nil {
		return printError(stderr, err, 1)
	}
	return 0
}

type backupResult struct {
	SnapshotFile string         `json:"snapshot_file"`
	ManifestFile string         `json:"manifest_file"`
	Manifest     backupManifest `json:"manifest"`
	Kept         int            `json:"kept"`
	Removed      int            `json:"removed,omitempty"`
}

// runLedgerBackup takes one online, transactionally consistent snapshot of the local SQLite
// ledger with `VACUUM INTO` — the same primitive `calibrate` uses (viewCalibrationLedger) — so it
// never blocks or is blocked by the L0 writer, then enforces --keep retention (SPEC §11.6).
func runLedgerBackup(ctx context.Context, home, toDir string, keep int, clock domain.Clock) (backupResult, error) {
	var result backupResult
	if err := requireLedgerHome(home); err != nil {
		return result, err
	}
	source := filepath.Join(home, ledgerName)
	if err := checkPrivateFile(source, os.O_RDONLY); err != nil {
		return result, err
	}
	if err := ensurePrivateDir(toDir); err != nil {
		return result, fmt.Errorf("backup destination: %w", err)
	}

	ts := clock.Now().UTC().Format(backupTimestampLayout)
	stem := "ledger-" + ts
	snapshotPath := filepath.Join(toDir, stem+backupSnapshotSuffix)
	manifestPath := filepath.Join(toDir, stem+backupManifestSuffix)

	previous, err := latestManifest(toDir, manifestPath)
	if err != nil {
		return result, err
	}
	var previousCAS map[domain.Hash]struct{}
	if previous != nil {
		if !filepath.IsLocal(previous.SnapshotFile) || filepath.Base(previous.SnapshotFile) != previous.SnapshotFile {
			return result, fmt.Errorf("invalid previous snapshot filename %q", previous.SnapshotFile)
		}
		path := filepath.Join(toDir, previous.SnapshotFile)
		previousCAS, err = snapshotCAS(ctx, path)
		if err != nil {
			return result, fmt.Errorf("inspect previous ledger snapshot %s: %w", path, err)
		}
	}

	dsn := url.URL{Scheme: "file", Path: source, RawQuery: "mode=ro&_pragma=busy_timeout(5000)"}
	conn, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return result, err
	}
	_, err = conn.ExecContext(ctx, "VACUUM INTO ?", snapshotPath)
	if err := errors.Join(err, conn.Close()); err != nil {
		return result, fmt.Errorf("snapshot SQLite ledger: %w", err)
	}
	if err := os.Chmod(snapshotPath, 0o600); err != nil {
		return result, err
	}

	digest, err := domain.SHA256File(snapshotPath)
	if err != nil {
		return result, err
	}
	schemaVersion, err := store.SQLiteSchemaVersion(ctx, snapshotPath)
	if err != nil {
		return result, err
	}

	var chain store.AuditChainReport
	var newCAS []string
	db, err := store.OpenSQLiteReadOnly(ctx, snapshotPath)
	if err != nil {
		return result, err
	}
	err = db.View(ctx, func(r store.Reader) error {
		var viewErr error
		chain, viewErr = store.VerifyAuditChain(ctx, r)
		if viewErr != nil {
			return viewErr
		}
		artifacts, viewErr := r.Artifacts(ctx)
		if viewErr != nil {
			return viewErr
		}
		for _, a := range artifacts {
			if _, exists := previousCAS[a.SHA256]; !exists {
				newCAS = append(newCAS, string(a.SHA256))
			}
		}
		return nil
	})
	if err := errors.Join(err, db.Close()); err != nil {
		return result, fmt.Errorf("inspect ledger snapshot: %w", err)
	}
	sort.Strings(newCAS)

	manifest := backupManifest{
		SchemaVersion:      schemaVersion,
		Digest:             digest,
		AuditHighWaterMark: chain.HighWaterMark,
		CreatedAt:          clock.Now().UTC(),
		SnapshotFile:       filepath.Base(snapshotPath),
		CASObjects:         newCAS,
	}
	encoded, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return result, err
	}
	if err := writeAtomicFile(manifestPath, encoded, true); err != nil {
		return result, err
	}

	kept, removed, err := enforceBackupRetention(toDir, keep)
	if err != nil {
		return result, err
	}

	result = backupResult{
		SnapshotFile: snapshotPath,
		ManifestFile: manifestPath,
		Manifest:     manifest,
		Kept:         kept,
		Removed:      removed,
	}
	return result, nil
}

func snapshotCAS(ctx context.Context, path string) (map[domain.Hash]struct{}, error) {
	db, err := store.OpenSQLiteReadOnly(ctx, path)
	if err != nil {
		return nil, err
	}
	digests := make(map[domain.Hash]struct{})
	err = db.View(ctx, func(r store.Reader) error {
		artifacts, err := r.Artifacts(ctx)
		if err != nil {
			return err
		}
		for _, a := range artifacts {
			digests[a.SHA256] = struct{}{}
		}
		return nil
	})
	return digests, errors.Join(err, db.Close())
}

// manifestFiles lists a backup directory's manifests, oldest first: the timestamp-prefixed
// filenames teuet writes sort lexicographically in creation order.
func manifestFiles(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var files []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), backupManifestSuffix) {
			files = append(files, filepath.Join(dir, e.Name()))
		}
	}
	sort.Strings(files)
	return files, nil
}

func readManifest(path string) (backupManifest, error) {
	var m backupManifest
	data, err := os.ReadFile(path)
	if err != nil {
		return m, err
	}
	if err := json.Unmarshal(data, &m); err != nil {
		return m, fmt.Errorf("parse manifest %s: %w", path, err)
	}
	return m, nil
}

// latestManifest returns the newest existing manifest other than excludePath, or nil when none
// exists yet.
func latestManifest(dir, excludePath string) (*backupManifest, error) {
	files, err := manifestFiles(dir)
	if err != nil {
		return nil, err
	}
	for i := len(files) - 1; i >= 0; i-- {
		if files[i] == excludePath {
			continue
		}
		m, err := readManifest(files[i])
		if err != nil {
			return nil, err
		}
		return &m, nil
	}
	return nil, nil
}

// enforceBackupRetention keeps only the newest keep manifests (and their snapshot files) in dir;
// keep <= 0 means unlimited. It reports how many backups remain and how many it removed.
func enforceBackupRetention(dir string, keep int) (kept, removed int, err error) {
	files, err := manifestFiles(dir)
	if err != nil {
		return 0, 0, err
	}
	if keep <= 0 || len(files) <= keep {
		return len(files), 0, nil
	}
	stale := files[:len(files)-keep]
	for _, manifestPath := range stale {
		m, err := readManifest(manifestPath)
		if err != nil {
			return 0, 0, err
		}
		if m.SnapshotFile != "" {
			if err := os.Remove(filepath.Join(dir, m.SnapshotFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return 0, 0, err
			}
		}
		if err := os.Remove(manifestPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return 0, 0, err
		}
	}
	return keep, len(stale), nil
}

func ledgerVerifyCLI(ctx context.Context, args []string, mode outputMode, stdout, stderr io.Writer) int {
	p := newOperatorOptions("ledger verify")
	p.maxPositional = 1
	p.positionalUsage = "DIR"
	if err := p.parse(args); err != nil {
		return optionResult(err, stdout, stderr)
	}
	if len(p.positionals) != 1 {
		return printError(stderr, errors.New("ledger verify requires a backup directory"), 2)
	}
	jsonOut, err := wantJSON(mode, p.outputMode(), stdout)
	if err != nil {
		return printError(stderr, err, 2)
	}
	if postgresBackupIsExternal(stdout) {
		return 0
	}
	result, err := runLedgerVerify(ctx, p.positionals[0], wallClock{})
	if err != nil {
		return printError(stderr, err, 1)
	}
	text := fmt.Sprintf("Newest good snapshot %s: schema v%d, audit high-water mark %d, age %s",
		result.ManifestFile, result.Manifest.SchemaVersion, result.Manifest.AuditHighWaterMark, result.Age)
	if result.Stale {
		text += " (STALE: older than 26h)"
	}
	text += "\n"
	if err := writeOperationOutput(stdout, opResult{data: result, text: text}, jsonOut); err != nil {
		return printError(stderr, err, 1)
	}
	return 0
}

// verifyResult reports the newest good snapshot the way K7 reports any other measurement: a
// value with its freshness, where Stale marks a snapshot older than its backup interval's
// natural bound. It never mints an alert object; a caller (or, once wired, the Fleet view) reads
// and renders it like any other reading (SPEC §1.3 K7, §14.2).
type verifyResult struct {
	Dir          string         `json:"dir"`
	ManifestFile string         `json:"manifest_file"`
	Manifest     backupManifest `json:"manifest"`
	Age          time.Duration  `json:"age"`
	Stale        bool           `json:"stale"`
}

// runLedgerVerify opens the newest backup in dir exactly as `serve --demo` opens a ledger file —
// strictly read-only, never migrating — checks SQLite's own integrity, its manifest digest
// against the snapshot's actual bytes, and replays the audit-chain invariants (SPEC §11.6,
// §14.4).
func runLedgerVerify(ctx context.Context, dir string, clock domain.Clock) (verifyResult, error) {
	var result verifyResult
	files, err := manifestFiles(dir)
	if err != nil {
		return result, fmt.Errorf("read backup directory: %w", err)
	}
	if len(files) == 0 {
		return result, fmt.Errorf("no backups found in %s", dir)
	}
	manifestPath := files[len(files)-1]
	manifest, err := readManifest(manifestPath)
	if err != nil {
		return result, err
	}
	snapshotPath := filepath.Join(dir, manifest.SnapshotFile)

	if problem, err := store.SQLiteIntegrityCheck(ctx, snapshotPath); err != nil {
		return result, err
	} else if problem != "" {
		return result, fmt.Errorf("ledger snapshot %s failed integrity check: %s", snapshotPath, problem)
	}

	digest, err := domain.SHA256File(snapshotPath)
	if err != nil {
		return result, fmt.Errorf("read ledger snapshot: %w", err)
	}
	if digest != manifest.Digest {
		return result, fmt.Errorf("ledger snapshot %s: digest mismatch (manifest records %s, file is %s)", snapshotPath, manifest.Digest, digest)
	}

	db, err := store.OpenSQLiteReadOnly(ctx, snapshotPath)
	if err != nil {
		return result, err
	}
	var chain store.AuditChainReport
	err = db.View(ctx, func(r store.Reader) error {
		var viewErr error
		chain, viewErr = store.VerifyAuditChain(ctx, r)
		return viewErr
	})
	if err := errors.Join(err, db.Close()); err != nil {
		return result, fmt.Errorf("replay ledger snapshot: %w", err)
	}
	if chain.HighWaterMark != manifest.AuditHighWaterMark {
		return result, fmt.Errorf("ledger snapshot %s: audit high-water mark %d does not match manifest's %d",
			snapshotPath, chain.HighWaterMark, manifest.AuditHighWaterMark)
	}

	age := clock.Now().UTC().Sub(manifest.CreatedAt)
	result = verifyResult{
		Dir:          dir,
		ManifestFile: manifestPath,
		Manifest:     manifest,
		Age:          age,
		Stale:        age > backupStaleAfter,
	}
	return result, nil
}

type ledgerComparison struct {
	Same   bool                    `json:"same"`
	Tables []store.TableComparison `json:"tables"`
}

// ledgerPostgresCLI moves the ledger to Postgres or compares it with its copy (SPEC §11.8). Both end
// with the comparison, and with an error when a table differs.
func ledgerPostgresCLI(ctx context.Context, args []string, run func(ctx context.Context, path, dsn string) ([]store.TableComparison, error),
	selectDir func() (string, error), mode outputMode, stdout, stderr io.Writer) int {
	p := newOperatorOptions("ledger " + args[0])
	dsn := p.String("pg", "", "Postgres DSN of the copy (TEUET_PG)")
	if err := p.parse(args[1:]); err != nil {
		return optionResult(err, stdout, stderr)
	}
	*dsn = cmp.Or(*dsn, os.Getenv("TEUET_PG"))
	if *dsn == "" {
		return printError(stderr, errors.New("--pg is required"), 2)
	}
	jsonOut, err := wantJSON(mode, p.outputMode(), stdout)
	if err != nil {
		return printError(stderr, err, 2)
	}
	home, err := selectDir()
	if err != nil {
		return printError(stderr, err, 1)
	}
	lock, err := acquireWriter(home)
	if errors.Is(err, errWriterActive) {
		err = errors.New("a server uses this ledger: stop it, then try again")
	}
	if err != nil {
		return printError(stderr, err, 1)
	}
	defer lock.Close()
	path := filepath.Join(home, ledgerName)
	if err := checkPrivateFile(path, os.O_RDONLY); err != nil {
		return printError(stderr, err, 1)
	}
	tables, err := run(ctx, path, *dsn)
	if tables != nil {
		result := ledgerComparison{Same: err == nil, Tables: tables}
		if err := writeOperationOutput(stdout, opResult{data: result, text: result.summary()}, jsonOut); err != nil {
			return printError(stderr, err, 1)
		}
	}
	if err != nil {
		return printError(stderr, redactedError(err), 1)
	}
	return 0
}

func (c ledgerComparison) summary() string {
	var text strings.Builder
	var rows int64
	differ := 0
	for _, t := range c.Tables {
		rows += t.SQLite.Rows
		if t.SQLite != t.Postgres {
			differ++
			fmt.Fprintf(&text, "%s differs: %d rows in SQLite, %d in Postgres\n", t.Table, t.SQLite.Rows, t.Postgres.Rows)
		}
	}
	fmt.Fprintf(&text, "Compared %d tables with %d rows: ", len(c.Tables), rows)
	if differ > 0 {
		fmt.Fprintf(&text, "%d differ\n", differ)
	} else {
		text.WriteString("Postgres has the same rows and contents\n")
	}
	return text.String()
}
