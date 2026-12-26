package store

import (
	"database/sql"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode"
)

// TestBothStoresHaveTheSameMigrations needs no Postgres: a migration written for one store only fails here.
func TestBothStoresHaveTheSameMigrations(t *testing.T) {
	names := func(scripts fs.FS, dir string) []string {
		files, err := fs.ReadDir(scripts, dir)
		must(t, err)
		_, _, err = parseMigrationFiles(dir, files)
		must(t, err)
		var names []string
		for _, file := range files {
			names = append(names, file.Name())
		}
		return names
	}
	postgres := names(pgMigrations, "pgmigrations")
	baseline, _, _ := strings.Cut(postgres[0], "_")
	later := slices.DeleteFunc(names(migrations, "migrations"), func(name string) bool {
		version, _, _ := strings.Cut(name, "_")
		return len(version) == 4 || version <= baseline
	})
	if !slices.Equal(postgres[1:], later) {
		t.Fatalf("after the Postgres baseline, pgmigrations has %q and migrations has %q", postgres[1:], later)
	}
}

// TestBothStoresHaveTheSameColumns compares every table and column: type, NULL, primary key and text order.
func TestBothStoresHaveTheSameColumns(t *testing.T) {
	postgres := openTestPostgres(t, newPostgres(t))
	sqlite := openTestLedger(t, filepath.Join(t.TempDir(), "ledger.sqlite"))
	want := columns(t, sqlite.db, `SELECT m.name || '.' || c.name || ' ' || CASE
			WHEN instr(replace(m.sql, ' ', ''), 'CHECK(' || c.name || 'IN(0,1))') > 0 THEN 'BOOLEAN' ELSE c.type END ||
			CASE WHEN c."notnull" OR c.pk > 0 THEN ' NOT NULL' ELSE '' END || CASE WHEN c.pk > 0 THEN ' KEY ' || c.pk ELSE '' END
		FROM sqlite_master m, pragma_table_info(m.name) c WHERE m.type = 'table' AND m.name <> 'sqlite_sequence'`)
	want = append(want, "audit_events.rowid INTEGER NOT NULL") // implicit in SQLite
	slices.Sort(want)
	got := columns(t, postgres.db, `SELECT c.table_name || '.' || c.column_name || ' ' || CASE c.data_type
			WHEN 'bigint' THEN 'INTEGER' WHEN 'double precision' THEN 'REAL' WHEN 'boolean' THEN 'BOOLEAN'
			WHEN 'text' THEN CASE c.collation_name WHEN 'C' THEN 'TEXT' ELSE 'TEXT without COLLATE "C"' END ELSE c.data_type END ||
			CASE c.is_nullable WHEN 'NO' THEN ' NOT NULL' ELSE '' END || COALESCE(' KEY ' || k.ordinal_position, '')
		FROM information_schema.columns c
		LEFT JOIN information_schema.table_constraints p ON p.constraint_type = 'PRIMARY KEY'
			AND p.table_schema = c.table_schema AND p.table_name = c.table_name
		LEFT JOIN information_schema.key_column_usage k ON k.constraint_schema = p.constraint_schema
			AND k.constraint_name = p.constraint_name AND k.table_name = c.table_name AND k.column_name = c.column_name
		WHERE c.table_schema = current_schema()`)
	slices.Sort(got)
	for _, column := range want {
		if !slices.Contains(got, column) {
			t.Errorf("Postgres lacks %s", column)
		}
	}
	for _, column := range got {
		if !slices.Contains(want, column) {
			t.Errorf("SQLite lacks %s", column)
		}
	}
}

func columns(t *testing.T, db *sql.DB, query string) (found []string) {
	t.Helper()
	rows, err := db.QueryContext(t.Context(), query)
	must(t, err)
	defer rows.Close()
	for rows.Next() {
		var column string
		must(t, rows.Scan(&column))
		found = append(found, column)
	}
	must(t, rows.Err())
	return found
}

// TestPostgresTextColumnsUseCCollation needs no Postgres: adding or creating a TEXT column without COLLATE "C" fails here.
func TestPostgresTextColumnsUseCCollation(t *testing.T) {
	files, err := fs.ReadDir(pgMigrations, "pgmigrations")
	must(t, err)
	for _, file := range files {
		raw, err := fs.ReadFile(pgMigrations, filepath.Join("pgmigrations", file.Name()))
		must(t, err)
		for _, stmt := range splitSQLTopLevel(stripSQLComments(string(raw)), ';') {
			checkPostgresTextCollation(t.Errorf, file.Name(), stmt)
		}
	}
}

func TestPostgresTextColumnCollationIgnoresCheckExpressions(t *testing.T) {
	for _, tc := range []struct {
		name string
		def  string
		want string
	}{
		{
			name: "expression collation only",
			def:  `TEXT CHECK (checked_text COLLATE "C" <> '')`,
			want: `migration.sql: column runs.checked_text is TEXT without COLLATE "C"`,
		},
		{
			name: "column collation",
			def:  `TEXT COLLATE "C" CHECK (checked_text COLLATE "C" <> '')`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var diagnostics []string
			checkPostgresTextCollation(func(format string, args ...any) {
				diagnostics = append(diagnostics, fmt.Sprintf(format, args...))
			}, "migration.sql", "ALTER TABLE runs ADD COLUMN checked_text "+tc.def)
			var want []string
			if tc.want != "" {
				want = append(want, tc.want)
			}
			if !slices.Equal(diagnostics, want) {
				t.Fatalf("got diagnostics %q, want %q", diagnostics, want)
			}
		})
	}
}

func checkPostgresTextCollation(report func(string, ...any), fileName, stmt string) {
	toks := scanSQLTokens(stmt)
	if len(toks) < 4 {
		return
	}
	if strings.EqualFold(toks[0], "CREATE") {
		i := 1
		if i < len(toks) && (strings.EqualFold(toks[i], "TEMP") || strings.EqualFold(toks[i], "TEMPORARY")) {
			i++
		}
		if i >= len(toks) || !strings.EqualFold(toks[i], "TABLE") {
			return
		}
		i++
		if i+2 < len(toks) && strings.EqualFold(toks[i], "IF") && strings.EqualFold(toks[i+1], "NOT") && strings.EqualFold(toks[i+2], "EXISTS") {
			i += 3
		}
		if i+1 >= len(toks) {
			return
		}
		table := toks[i]
		openIdx := slices.Index(toks[i+1:], "(")
		if openIdx < 0 {
			return
		}
		bodyStart := i + 1 + openIdx + 1
		depth := 1
		bodyEnd := bodyStart
		for bodyEnd < len(toks) && depth > 0 {
			switch toks[bodyEnd] {
			case "(":
				depth++
			case ")":
				depth--
			}
			bodyEnd++
		}
		if depth != 0 {
			return
		}
		for _, item := range splitTokenComma(toks[bodyStart : bodyEnd-1]) {
			checkColumnDef(report, fileName, table, item)
		}
		return
	}
	if strings.EqualFold(toks[0], "ALTER") && strings.EqualFold(toks[1], "TABLE") {
		i := 2
		if i+1 < len(toks) && strings.EqualFold(toks[i], "IF") && strings.EqualFold(toks[i+1], "EXISTS") {
			i += 2
		}
		if i >= len(toks) {
			return
		}
		table := toks[i]
		for _, action := range splitTokenComma(toks[i+1:]) {
			if len(action) >= 3 && strings.EqualFold(action[0], "ADD") {
				j := 1
				if j < len(action) && strings.EqualFold(action[j], "COLUMN") {
					j++
				}
				if j+2 < len(action) && strings.EqualFold(action[j], "IF") && strings.EqualFold(action[j+1], "NOT") && strings.EqualFold(action[j+2], "EXISTS") {
					j += 3
				}
				checkColumnDef(report, fileName, table, action[j:])
			}
		}
	}
}

func checkColumnDef(report func(string, ...any), fileName, table string, toks []string) {
	if len(toks) < 2 {
		return
	}
	switch strings.ToUpper(toks[0]) {
	case "CONSTRAINT", "PRIMARY", "UNIQUE", "CHECK", "FOREIGN", "EXCLUDE", "LIKE":
		return
	}
	if !strings.EqualFold(toks[1], "TEXT") {
		return
	}
	// A COLLATE inside a parenthesized expression does not set the column's collation.
	depth := 0
	for i := 2; i+1 < len(toks); i++ {
		switch toks[i] {
		case "(":
			depth++
		case ")":
			depth--
		}
		if depth == 0 && strings.EqualFold(toks[i], "COLLATE") && (toks[i+1] == `"C"` || strings.EqualFold(toks[i+1], "C")) {
			return
		}
	}
	report("%s: column %s.%s is TEXT without COLLATE \"C\"", fileName, table, toks[0])
}

func stripSQLComments(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	inSingle, inDouble := false, false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if inSingle {
			b.WriteByte(ch)
			if ch == '\'' {
				if i+1 < len(s) && s[i+1] == '\'' {
					i++
					b.WriteByte(s[i])
				} else {
					inSingle = false
				}
			}
			continue
		}
		if inDouble {
			b.WriteByte(ch)
			if ch == '"' {
				if i+1 < len(s) && s[i+1] == '"' {
					i++
					b.WriteByte(s[i])
				} else {
					inDouble = false
				}
			}
			continue
		}
		if ch == '-' && i+1 < len(s) && s[i+1] == '-' {
			for i < len(s) && s[i] != '\n' {
				i++
			}
			b.WriteByte('\n')
			continue
		}
		if ch == '/' && i+1 < len(s) && s[i+1] == '*' {
			i += 2
			for i+1 < len(s) && !(s[i] == '*' && s[i+1] == '/') {
				i++
			}
			i++
			b.WriteByte(' ')
			continue
		}
		if ch == '\'' {
			inSingle = true
		} else if ch == '"' {
			inDouble = true
		}
		b.WriteByte(ch)
	}
	return b.String()
}

func splitSQLTopLevel(s string, sep byte) []string {
	var out []string
	start := 0
	depth := 0
	inSingle, inDouble := false, false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if inSingle {
			if ch == '\'' {
				if i+1 < len(s) && s[i+1] == '\'' {
					i++
				} else {
					inSingle = false
				}
			}
			continue
		}
		if inDouble {
			if ch == '"' {
				if i+1 < len(s) && s[i+1] == '"' {
					i++
				} else {
					inDouble = false
				}
			}
			continue
		}
		switch ch {
		case '\'':
			inSingle = true
		case '"':
			inDouble = true
		case '(':
			depth++
		case ')':
			if depth > 0 {
				depth--
			}
		default:
			if ch == sep && depth == 0 {
				if part := strings.TrimSpace(s[start:i]); part != "" {
					out = append(out, part)
				}
				start = i + 1
			}
		}
	}
	if part := strings.TrimSpace(s[start:]); part != "" {
		out = append(out, part)
	}
	return out
}

func scanSQLTokens(s string) []string {
	var toks []string
	for i := 0; i < len(s); {
		if unicode.IsSpace(rune(s[i])) {
			i++
			continue
		}
		if s[i] == '(' || s[i] == ')' || s[i] == ',' {
			toks = append(toks, s[i:i+1])
			i++
			continue
		}
		if s[i] == '\'' || s[i] == '"' {
			q := s[i]
			start := i
			i++
			for i < len(s) {
				if s[i] == q {
					if i+1 < len(s) && s[i+1] == q {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			toks = append(toks, s[start:i])
			continue
		}
		start := i
		for i < len(s) && !unicode.IsSpace(rune(s[i])) && s[i] != '(' && s[i] != ')' && s[i] != ',' {
			i++
		}
		toks = append(toks, s[start:i])
	}
	return toks
}

func splitTokenComma(toks []string) [][]string {
	var out [][]string
	start := 0
	depth := 0
	for i, tok := range toks {
		switch tok {
		case "(":
			depth++
		case ")":
			if depth > 0 {
				depth--
			}
		case ",":
			if depth == 0 {
				out = append(out, toks[start:i])
				start = i + 1
			}
		}
	}
	if start < len(toks) {
		out = append(out, toks[start:])
	}
	return out
}
