package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

// unfinishedMove is recorded like a migration while a move runs. Every server refuses a database that
// has it, also one that does not know moves: it is no version of a Postgres schema.
const unfinishedMove = 9999

var (
	errUnfinishedMove = errors.New("a move from SQLite into this database broke off: drop it and move the ledger into a new, empty database")
	errOlderSchema    = errors.New("the ledger has an older schema: start the server of this version on it once and stop it, then try again")
	// ErrLedgersDiffer comes with the comparison that shows the tables.
	ErrLedgersDiffer = errors.New("the two ledgers are not the same")
)

// TableDigest is the content of one table: SHA256 is the same in both stores for the same rows.
type TableDigest struct {
	Rows   int64  `json:"rows"`
	SHA256 string `json:"sha256"`
}

// TableComparison holds one table of a SQLite ledger beside its copy in Postgres.
type TableComparison struct {
	Table    string      `json:"table"`
	SQLite   TableDigest `json:"sqlite"`
	Postgres TableDigest `json:"postgres"`
}

// MoveToPostgres copies the SQLite ledger at path, which nobody may write meanwhile, into an empty
// Postgres database and compares both (SPEC §11.8). A copy that breaks off or differs is not kept.
func MoveToPostgres(ctx context.Context, path, dsn string) (compared []TableComparison, err error) {
	err = withBothLedgers(ctx, path, dsn, false, func(from ledgerSQL, target *ledgerDB, database string) error {
		if err := target.prepareMove(ctx); err != nil {
			return fmt.Errorf("Postgres database %q: %w", database, err)
		}
		if compared, err = target.fill(ctx, from); err != nil {
			return fmt.Errorf("the move broke off; drop the Postgres database %q and start again in a new, empty one: %w", database, err)
		}
		return nil
	})
	return compared, err
}

// CompareWithPostgres compares every table of the SQLite ledger at path with its copy.
func CompareWithPostgres(ctx context.Context, path, dsn string) (compared []TableComparison, err error) {
	err = withBothLedgers(ctx, path, dsn, true, func(from ledgerSQL, target *ledgerDB, database string) error {
		return target.transact(ctx, true, func(to ledgerSQL) error {
			if err := requirePresentSchema(ctx, to, pgMigrations, "pgmigrations"); err != nil {
				return fmt.Errorf("Postgres database %q: %w", database, err)
			}
			tables, err := movedTables(ctx, from, to)
			if err == nil {
				compared, err = compareTables(ctx, from, to, tables)
			}
			return err
		})
	})
	return compared, err
}

func withBothLedgers(ctx context.Context, path, dsn string, readOnly bool, use func(from ledgerSQL, target *ledgerDB, database string) error) error {
	// Immutable mode leaves no sidecars. Read a nonempty WAL from a private copy
	// so SQLite can recover uncheckpointed rows without writing beside the source.
	wal, err := os.Stat(path + "-wal")
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	immutable := wal == nil || wal.Size() == 0
	if !immutable {
		dir, err := os.MkdirTemp("", "teuet-ledger-move-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		copyPath := filepath.Join(dir, "ledger.sqlite")
		for _, suffix := range []string{"", "-wal"} {
			if err := copyMoveFile(path+suffix, copyPath+suffix); err != nil {
				return err
			}
		}
		path = copyPath
	}
	source, err := openSQLiteReadOnly(ctx, path, immutable)
	if err != nil {
		return err
	}
	defer source.Close()
	target, conn, err := connectPostgres(ctx, dsn, readOnly)
	if err != nil {
		return err
	}
	defer target.Close()
	return source.(*ledgerDB).transact(ctx, true, func(from ledgerSQL) error {
		if err := requirePresentSchema(ctx, from, migrations, "migrations"); err != nil {
			return fmt.Errorf("SQLite ledger: %w", err)
		}
		return use(from, target, conn.Database)
	})
}

func copyMoveFile(source, target string) error {
	from, err := os.Open(source)
	if err != nil {
		return err
	}
	defer from.Close()
	to, err := os.Create(target)
	if err != nil {
		return err
	}
	_, err = to.ReadFrom(from)
	return errors.Join(err, to.Close())
}

func requirePresentSchema(ctx context.Context, tx ledgerSQL, scripts fs.FS, dir string) error {
	files, recorded, err := readMigrations(ctx, tx, scripts, dir)
	if err == nil && len(recorded) < len(files) {
		err = errOlderSchema
	}
	return err
}

// prepareMove commits the schema with the mark of an unfinished move before any row is copied.
func (s *ledgerDB) prepareMove(ctx context.Context) error {
	return s.transact(ctx, false, func(tx ledgerSQL) error {
		if _, err := tx.ExecContext(ctx, lockPostgresMigration); err != nil {
			return err
		}
		var tables int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM pg_tables WHERE schemaname = current_schema()").Scan(&tables); err != nil {
			return err
		}
		if tables > 0 {
			if _, _, err := readMigrations(ctx, tx, pgMigrations, "pgmigrations"); errors.Is(err, errUnfinishedMove) {
				return err
			}
			return errors.New("it is not empty: create a new, empty database for the move")
		}
		if err := migratePostgres(ctx, tx, pgMigrations, "pgmigrations"); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "INSERT INTO schema_migrations (version) VALUES (?)", unfinishedMove)
		return err
	})
}

// fill copies and compares every table and takes the mark away, all in one transaction.
func (s *ledgerDB) fill(ctx context.Context, from ledgerSQL) ([]TableComparison, error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	to := ledgerSQL{Tx: tx, postgres: true}
	tables, err := movedTables(ctx, from, to)
	if err != nil {
		return nil, err
	}
	// Tables refer to each other in circles, so the foreign keys are checked after all rows are there.
	restore, err := dropForeignKeys(ctx, to)
	if err != nil {
		return nil, err
	}
	for _, table := range tables {
		if err := table.copy(ctx, from, to, conn); err != nil {
			return nil, fmt.Errorf("copy table %s: %w", table.name, err)
		}
	}
	for _, statement := range restore {
		if _, err := to.ExecContext(ctx, statement); err != nil {
			return nil, fmt.Errorf("check foreign keys: %w", err)
		}
	}
	compared, err := compareTables(ctx, from, to, tables)
	if err != nil {
		return compared, err
	}
	if _, err := to.ExecContext(ctx, "DELETE FROM schema_migrations WHERE version = ?", unfinishedMove); err != nil {
		return nil, err
	}
	return compared, tx.Commit()
}

func dropForeignKeys(ctx context.Context, to ledgerSQL) (restore []string, err error) {
	rows, err := to.QueryContext(ctx, `SELECT format('ALTER TABLE %s DROP CONSTRAINT %I', conrelid::regclass, conname),
			format('ALTER TABLE %s ADD CONSTRAINT %I %s', conrelid::regclass, conname, pg_get_constraintdef(oid))
		FROM pg_constraint WHERE contype = 'f' AND connamespace = current_schema()::regnamespace`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var drop []string
	for rows.Next() {
		var without, with string
		if err := rows.Scan(&without, &with); err != nil {
			return nil, err
		}
		drop, restore = append(drop, without), append(restore, with)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	_, err = to.ExecContext(ctx, strings.Join(drop, "; "))
	return restore, err
}

type movedTable struct {
	name     string
	columns  []string
	boolean  []bool // by column: SQLite keeps 0 and 1
	key      []string
	identity string // the column Postgres numbers, if any
}

// movedTables reads the tables from the schema of the copy, and refuses if the source has a column more.
// schema_migrations is not among them: each store counts its own files.
func movedTables(ctx context.Context, from, to ledgerSQL) ([]movedTable, error) {
	rows, err := to.QueryContext(ctx, `SELECT c.relname, a.attname, a.atttypid = 'boolean'::regtype, a.attidentity <> '',
			COALESCE(a.attnum = ANY (k.indkey), FALSE)
		FROM pg_class c JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
		LEFT JOIN pg_index k ON k.indrelid = c.oid AND k.indisprimary
		WHERE c.relnamespace = current_schema()::regnamespace AND c.relkind = 'r' AND c.relname <> 'schema_migrations'
		ORDER BY c.relname COLLATE "C", a.attnum`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var tables []movedTable
	known := map[string]bool{}
	for rows.Next() {
		var table, column string
		var boolean, identity, key bool
		if err := rows.Scan(&table, &column, &boolean, &identity, &key); err != nil {
			return nil, err
		}
		if len(tables) == 0 || tables[len(tables)-1].name != table {
			tables = append(tables, movedTable{name: table})
		}
		t := &tables[len(tables)-1]
		t.columns, t.boolean = append(t.columns, column), append(t.boolean, boolean)
		if key {
			t.key = append(t.key, column)
		}
		if identity {
			t.identity = column
		}
		known[table+"."+column] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return tables, requireColumns(ctx, from, known)
}

func requireColumns(ctx context.Context, from ledgerSQL, known map[string]bool) error {
	rows, err := from.QueryContext(ctx, `SELECT m.name || '.' || c.name FROM sqlite_master m, pragma_table_info(m.name) c
		WHERE m.type = 'table' AND m.name NOT IN ('schema_migrations', 'sqlite_sequence')`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var column string
		if err := rows.Scan(&column); err != nil {
			return err
		}
		if !known[column] {
			return fmt.Errorf("the SQLite ledger has %s, which Postgres has no place for", column)
		}
	}
	return rows.Err()
}

func (t movedTable) copy(ctx context.Context, from, to ledgerSQL, conn *sql.Conn) error {
	rows, err := from.QueryContext(ctx, "SELECT "+strings.Join(t.columns, ", ")+" FROM "+t.name)
	if err != nil {
		return err
	}
	defer rows.Close()
	next := pgx.CopyFromFunc(func() ([]any, error) {
		if !rows.Next() {
			return nil, rows.Err()
		}
		row, err := scanRow(rows, len(t.columns))
		for i, value := range row {
			if number, ok := value.(int64); ok && t.boolean[i] {
				row[i] = number != 0
			}
		}
		return row, err
	})
	if err := conn.Raw(func(c any) error {
		_, err := c.(*stdlib.Conn).Conn().CopyFrom(ctx, pgx.Identifier{t.name}, t.columns, next)
		return err
	}); err != nil || t.identity == "" {
		return err
	}
	// SQLite remembers the highest cursor after its row was pruned, and only for a table with AUTOINCREMENT.
	var last int64
	if err := from.QueryRowContext(ctx, `SELECT max(COALESCE((SELECT max(`+t.identity+`) FROM `+t.name+`), 0),
		COALESCE((SELECT seq FROM sqlite_sequence WHERE name = ?), 0))`, t.name).Scan(&last); err != nil {
		return err
	}
	_, err = to.ExecContext(ctx, "SELECT setval(pg_get_serial_sequence(?, ?), ?, FALSE)", t.name, t.identity, last+1)
	return err
}

func scanRow(rows *sql.Rows, columns int) ([]any, error) {
	row, into := make([]any, columns), make([]any, columns)
	for i := range row {
		into[i] = &row[i]
	}
	return row, rows.Scan(into...)
}

func compareTables(ctx context.Context, from, to ledgerSQL, tables []movedTable) ([]TableComparison, error) {
	compared := make([]TableComparison, len(tables))
	var differ error
	for i, table := range tables {
		sqlite, err := table.digest(ctx, from)
		if err != nil {
			return nil, fmt.Errorf("read table %s in SQLite: %w", table.name, err)
		}
		postgres, err := table.digest(ctx, to)
		if err != nil {
			return nil, fmt.Errorf("read table %s in Postgres: %w", table.name, err)
		}
		compared[i] = TableComparison{Table: table.name, SQLite: sqlite, Postgres: postgres}
		if sqlite != postgres {
			differ = ErrLedgersDiffer
		}
	}
	return compared, differ
}

// digest reads the rows by primary key, which both stores sort by bytes.
func (t movedTable) digest(ctx context.Context, tx ledgerSQL) (TableDigest, error) {
	var digest TableDigest
	rows, err := tx.QueryContext(ctx, "SELECT "+strings.Join(t.columns, ", ")+" FROM "+t.name+" ORDER BY "+strings.Join(t.key, ", "))
	if err != nil {
		return digest, err
	}
	defer rows.Close()
	sum := sha256.New()
	for ; rows.Next(); digest.Rows++ {
		row, err := scanRow(rows, len(t.columns))
		if err != nil {
			return digest, err
		}
		for _, value := range row {
			if err := hashValue(sum, value); err != nil {
				return digest, err
			}
		}
	}
	digest.SHA256 = hex.EncodeToString(sum.Sum(nil))
	return digest, rows.Err()
}

// hashValue writes a value so that no two rows look alike and both stores write the same.
func hashValue(sum hash.Hash, value any) error {
	switch v := value.(type) {
	case nil:
		fmt.Fprint(sum, "null;")
	case bool:
		number := 0
		if v {
			number = 1
		}
		fmt.Fprintf(sum, "%d;", number)
	case int64:
		fmt.Fprintf(sum, "%d;", v)
	case float64:
		fmt.Fprintf(sum, "%x;", v)
	case string:
		fmt.Fprintf(sum, "%d:%s;", len(v), v)
	default:
		return fmt.Errorf("no digest for a value of type %T", v)
	}
	return nil
}
