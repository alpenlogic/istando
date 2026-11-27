package store

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestMigrations opens a database made by each older schema kept in
// testdata, with data in it, and checks the migrated database matches a
// fresh one and keeps its data.
func TestMigrations(t *testing.T) {
	for _, tc := range []struct {
		file    string
		version int32
	}{{"testdata/schema-1.sql", 1669039202}, {"testdata/schema-2.sql", 872712450}, {"testdata/schema-3.sql", 1378702495}} {
		t.Run(tc.file, func(t *testing.T) { testMigration(t, tc.file, tc.version) })
	}
}

func testMigration(t *testing.T, file string, version int32) {
	old, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "old.db")
	d, _ := dsn(path)
	db, err := sql.Open("sqlite", d)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{string(old), fixture,
		`INSERT INTO search_text (version_pk, group_id, artifact_id, summary, fields) VALUES (12, 'finance', 'quotes', 'stock quotes', 'tickers')`,
		fmt.Sprintf(`PRAGMA user_version = %d`, version)} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()

	s, err := Open(ctx, path)
	if err != nil {
		t.Fatalf("migrate: %v", err)
	}
	defer s.Close()
	fresh, err := Open(ctx, filepath.Join(t.TempDir(), "fresh.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	if got, want := shape(t, s.DB), shape(t, fresh.DB); got != want {
		t.Fatalf("migrated schema differs from a fresh one:\n--- migrated\n%s\n--- fresh\n%s", got, want)
	}

	// Old rows are searchable, and the new column is indexed.
	count := func(q string) int {
		var n int
		if err := s.DB.QueryRow(`SELECT count(*) FROM search_fts WHERE search_fts MATCH ?`, q).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if count("tickers") != 1 {
		t.Fatal("old search text lost")
	}
	if _, err := s.DB.Exec(`UPDATE search_text SET names = 'ticker tape' WHERE version_pk = 12`); err != nil {
		t.Fatal(err)
	}
	if count("tape") != 1 || count("tickers") != 1 {
		t.Fatal("names not indexed")
	}
	var n int
	if err := s.DB.QueryRow(`SELECT count(*) FROM version`).Scan(&n); err != nil || n != 8 {
		t.Fatalf("versions: %d %v", n, err)
	}
}

// shape describes a database's schema: each object's type and name, every
// table's columns, and the text of indexes and triggers (whitespace
// normalized). ALTER TABLE rewrites a table's CREATE text, so tables are
// compared by their columns instead.
func shape(t *testing.T, db *sql.DB) string {
	t.Helper()
	rows, err := db.Query(`SELECT type, name, ifnull(sql, '') FROM sqlite_master ORDER BY type, name`)
	if err != nil {
		t.Fatal(err)
	}
	type obj struct{ typ, name, sql string }
	var objs []obj
	for rows.Next() {
		var o obj
		if err := rows.Scan(&o.typ, &o.name, &o.sql); err != nil {
			t.Fatal(err)
		}
		objs = append(objs, o)
	}
	rows.Close()
	var out []string
	for _, o := range objs {
		line := o.typ + " " + o.name
		if o.typ == "table" && !strings.HasPrefix(o.sql, "CREATE VIRTUAL") {
			cols, err := db.Query(fmt.Sprintf(`SELECT name, type, "notnull", ifnull(dflt_value, ''), pk FROM pragma_table_xinfo(%q)`, o.name))
			if err != nil {
				t.Fatal(err)
			}
			for cols.Next() {
				var name, typ, dflt string
				var notnull, pk int
				if err := cols.Scan(&name, &typ, &notnull, &dflt, &pk); err != nil {
					t.Fatal(err)
				}
				line += fmt.Sprintf("\n  %s %s %d %s %d", name, typ, notnull, dflt, pk)
			}
			cols.Close()
		} else {
			line += "\n  " + strings.Join(strings.Fields(o.sql), " ")
		}
		out = append(out, line)
	}
	slices.Sort(out)
	return strings.Join(out, "\n")
}
