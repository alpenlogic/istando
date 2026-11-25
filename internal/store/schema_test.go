package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

// fixture is a small registry: a user, a released registry.kind:kind that
// pins itself (pk 1) and a SNAPSHOT of it (pk 2), the manual relations, and
// one artifact with a release (pk 10), its promoted SNAPSHOT (pk 11) and a
// plain SNAPSHOT (pk 12). Entries pin the kind release.
const fixture = `
INSERT INTO principal (pk, name, type, is_admin) VALUES (1, 'heather', 'user', 1);
INSERT INTO principal (pk, name, type) VALUES (2, 'seed', 'system');
INSERT INTO principal (pk, name, type, acts_for_pk) VALUES (3, 'coder', 'agent', 1);

INSERT INTO artifact (pk, group_id, artifact_id, kind_pk, created_by_pk) VALUES
  (1, 'registry.kind', 'kind', NULL, 2),
  (2, 'registry.kind', 'relation', 1, 2),
  (3, 'registry.relation', 'related-to', 2, 2),
  (4, 'registry.relation', 'uses', 2, 2),
  (5, 'finance', 'quotes', 1, 1),
  (6, 'finance', 'other', 1, 1),
  (7, 'registry.kind', 'task', 1, 2),
  (8, 'registry.kind', 'policy', 1, 2);

INSERT INTO version (pk, artifact_pk, major, minor, patch, snapshot, state, kind_version_pk, content_type, content, content_mac, mac_key_id, created_by_pk, released_at, summary, metadata)
VALUES
  (1,  1, 1, 0, 0, 0, 'release',  1, 'application/yaml', '', 'mac-k', 'k1', 2, '2026-11-22T00:00:00.000Z', 'kinds', '{}'),
  (2,  1, 1, 1, 0, 1, 'snapshot', 1, 'application/yaml', '', 'mac-k2', 'k1', 2, NULL, 'kinds', '{}'),
  (3,  7, 1, 0, 0, 0, 'release',  1, 'application/yaml', '', 'mac-t', 'k1', 2, '2026-11-22T00:00:00.000Z', 'tasks', '{}'),
  (4,  8, 1, 0, 0, 0, 'release',  1, 'application/yaml', '', 'mac-p', 'k1', 2, '2026-11-22T00:00:00.000Z', 'policies', '{}'),
  (10, 5, 1, 0, 0, 0, 'release',  1, 'text/markdown', 'released body', 'mac-r', 'k1', 1, NULL, 'quotes', '{"a":1}'),
  (11, 5, 1, 0, 0, 1, 'promoted', 1, 'text/markdown', 'released body', 'mac-r', 'k1', 1, NULL, 'quotes', '{"a":1}'),
  (12, 5, 1, 1, 0, 1, 'snapshot', 1, 'text/markdown', 'draft',         'mac-s', 'k1', 1, NULL, NULL, '{"a":1}'),
  (13, 6, 2, 0, 0, 0, 'release',  1, 'text/markdown', 'being created', 'mac-c', 'k1', 1, NULL, NULL, NULL);

INSERT INTO artifact (pk, group_id, artifact_id, kind_pk, created_by_pk) VALUES (9, 'finance', 'job', 7, 1);

INSERT INTO edge (pk, relation_pk, origin, source_field, subject_pk, subject_version_pk, object_coord, added_by_pk)
VALUES (1, 4, 'derived', 'modelRef', 5, 10, 'finance:other:2.0.0', 1);
-- Promotion order: edges first, then released_at freezes them.
UPDATE version SET released_at = '2026-11-23T00:00:00.000Z' WHERE pk = 10;
`

const purgeRelease = `UPDATE version SET status = 'purged', content = NULL, summary = NULL, metadata = NULL,
  replaced_by = NULL, status_reason = 'leaked key', purged_by_pk = 1,
  purged_at = '2026-11-23T01:00:00.000Z' WHERE pk = 10`

func openFixture(t *testing.T) *Store {
	t.Helper()
	s, err := Open(context.Background(), filepath.Join(t.TempDir(), "istando.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if _, err := s.DB.Exec(fixture); err != nil {
		t.Fatalf("fixture: %v", err)
	}
	return s
}

// TestSchemaChecks runs each statement list against a fresh fixture. The
// last statement must fail with wantErr ("" = all must succeed).
func TestSchemaChecks(t *testing.T) {
	tests := []struct {
		name    string
		stmts   []string
		wantErr string
	}{
		// Identity
		{"agent must act for someone",
			[]string{`INSERT INTO principal (name, type) VALUES ('bot', 'agent')`}, "CHECK constraint failed"},
		{"user cannot act for someone",
			[]string{`INSERT INTO principal (name, type, acts_for_pk) VALUES ('bob', 'user', 1)`}, "CHECK constraint failed"},
		{"only users are admins",
			[]string{`INSERT INTO principal (name, type, is_admin, acts_for_pk) VALUES ('bot', 'agent', 1, 1)`}, "CHECK constraint failed"},
		{"usernames have no dots",
			[]string{`INSERT INTO principal (name, type) VALUES ('a.b', 'user')`}, "CHECK constraint failed"},
		{"agents act for users only",
			[]string{`INSERT INTO principal (name, type, acts_for_pk) VALUES ('bot', 'agent', 2)`}, "agents act for users only"},
		{"team members must be users",
			[]string{`INSERT INTO team (pk, name) VALUES (1, 'fin')`,
				`INSERT INTO team_member VALUES (1, 3, 'member')`}, "team members must be users"},
		{"user team member allowed",
			[]string{`INSERT INTO team (pk, name) VALUES (1, 'fin')`,
				`INSERT INTO team_member VALUES (1, 1, 'maintainer')`}, ""},
		{"group has exactly one owner",
			[]string{`INSERT INTO group_owner (group_id, owner_user_pk, owner_team_pk) VALUES ('x', NULL, NULL)`}, "CHECK constraint failed"},
		{"foreign keys enforced",
			[]string{`INSERT INTO token (principal_pk, token_sha256) VALUES (99, 'h')`}, "FOREIGN KEY constraint failed"},

		{"principal type is fixed",
			[]string{`UPDATE principal SET type = 'user' WHERE pk = 2`}, "principal type is fixed"},
		{"an agent's user is fixed",
			[]string{`INSERT INTO principal (pk, name, type) VALUES (4, 'other', 'user')`,
				`UPDATE principal SET acts_for_pk = 4 WHERE pk = 3`}, "one user for life"},
		{"agent cannot join a team by update",
			[]string{`INSERT INTO team (pk, name) VALUES (1, 'fin')`,
				`INSERT INTO team_member VALUES (1, 1, 'member')`,
				`UPDATE team_member SET principal_pk = 3 WHERE team_pk = 1`}, "team members must be users"},

		// Revisions (proposal 002)
		{"revisions are immutable",
			[]string{`INSERT INTO revision (version_pk, rev, content, content_mac, mac_key_id, actor_pk) VALUES (11, 1, 'x', 'm', 'k1', 1)`,
				`UPDATE revision SET content = 'rewritten' WHERE version_pk = 11`}, "revisions are immutable"},
		{"promoted SNAPSHOT revisions are kept",
			[]string{`INSERT INTO revision (version_pk, rev, content, content_mac, mac_key_id, actor_pk) VALUES (11, 1, 'x', 'm', 'k1', 1)`,
				`DELETE FROM revision WHERE version_pk = 11`}, "kept until purge"},
		{"SNAPSHOT delete cascades revisions",
			[]string{`INSERT INTO revision (version_pk, rev, content, content_mac, mac_key_id, actor_pk) VALUES (12, 1, 'x', 'm', 'k1', 1)`,
				`DELETE FROM version WHERE pk = 12`}, ""},
		{"purged version's revisions can be deleted",
			[]string{`INSERT INTO revision (version_pk, rev, content, content_mac, mac_key_id, actor_pk) VALUES (11, 1, 'x', 'm', 'k1', 1)`,
				`UPDATE version SET status = 'purged', content = NULL, summary = NULL, metadata = NULL, status_reason = 'leak',
				   purged_by_pk = 1, purged_at = 'now' WHERE pk = 11`,
				`DELETE FROM revision WHERE version_pk = 11`}, ""},

		// Artifacts
		{"groupId is lowercase",
			[]string{`INSERT INTO artifact (group_id, artifact_id, kind_pk, created_by_pk) VALUES ('Finance', 'x', 1, 1)`}, "CHECK constraint failed"},
		{"kind is fixed",
			[]string{`UPDATE artifact SET kind_pk = 2 WHERE pk = 5`}, "kind and coordinate are fixed"},
		{"coordinate is fixed",
			[]string{`UPDATE artifact SET artifact_id = 'renamed' WHERE pk = 5`}, "kind and coordinate are fixed"},

		// Versions
		{"snapshot flag matches state",
			[]string{`INSERT INTO version (artifact_pk, major, minor, patch, snapshot, state, kind_version_pk, content_type, content, content_mac, mac_key_id, created_by_pk)
			          VALUES (5, 3, 0, 0, 1, 'release', 1, 'text/markdown', 'x', 'm', 'k1', 1)`}, "CHECK constraint failed"},
		{"only releases are shared",
			[]string{`UPDATE version SET shared = 1 WHERE pk = 12`}, "CHECK constraint failed"},
		{"version numbers are unique",
			[]string{`INSERT INTO version (artifact_pk, major, minor, patch, snapshot, state, kind_version_pk, content_type, content, content_mac, mac_key_id, created_by_pk)
			          VALUES (5, 1, 0, 0, 0, 'release', 1, 'text/markdown', 'x', 'm', 'k1', 1)`}, "UNIQUE constraint failed"},
		{"release content is immutable",
			[]string{`UPDATE version SET content = 'changed' WHERE pk = 10`}, "released content is immutable"},
		{"release summary is immutable",
			[]string{`UPDATE version SET summary = 'changed' WHERE pk = 10`}, "released content is immutable"},
		{"promoted SNAPSHOT content is immutable",
			[]string{`UPDATE version SET content = 'changed' WHERE pk = 11`}, "released content is immutable"},
		{"release metadata is immutable",
			[]string{`UPDATE version SET metadata = '{"a":2}' WHERE pk = 10`}, "released content is immutable"},
		{"promoted SNAPSHOT metadata is immutable",
			[]string{`UPDATE version SET metadata = NULL WHERE pk = 11`}, "released content is immutable"},
		{"SNAPSHOT metadata may change",
			[]string{`UPDATE version SET metadata = '{"a":2}', rev = rev + 1 WHERE pk = 12`}, ""},
		{"release mac_key_id is immutable",
			[]string{`UPDATE version SET mac_key_id = 'k2' WHERE pk = 10`}, "released content is immutable"},
		{"SNAPSHOT cannot become a release in place",
			[]string{`UPDATE version SET snapshot = 0, state = 'release' WHERE pk = 12`}, "only by promotion"},
		{"release attribution is immutable",
			[]string{`UPDATE version SET created_by_pk = 2 WHERE pk = 10`}, "released content is immutable"},
		{"release created_at is immutable",
			[]string{`UPDATE version SET created_at = '2020-01-01T00:00:00.000Z' WHERE pk = 10`}, "released content is immutable"},
		{"purge cannot change content type",
			[]string{strings.Replace(purgeRelease, "purged_by_pk = 1", "purged_by_pk = 1, content_type = 'text/plain'", 1)}, "released content is immutable"},
		{"release without a kind pin",
			[]string{`INSERT INTO version (artifact_pk, major, minor, patch, snapshot, state, content_type, content, content_mac, mac_key_id, created_by_pk)
			          VALUES (5, 3, 0, 0, 0, 'release', 'text/markdown', 'x', 'm', 'k1', 1)`}, "kind pin must be"},
		{"release pinning a kind SNAPSHOT",
			[]string{`INSERT INTO version (artifact_pk, major, minor, patch, snapshot, state, kind_version_pk, content_type, content, content_mac, mac_key_id, created_by_pk)
			          VALUES (5, 3, 0, 0, 0, 'release', 2, 'text/markdown', 'x', 'm', 'k1', 1)`}, "a release pins a released kind"},
		{"kind of kinds release pins itself",
			[]string{`INSERT INTO version (pk, artifact_pk, major, minor, patch, snapshot, state, kind_version_pk, content_type, content, content_mac, mac_key_id, created_by_pk)
			          VALUES (50, 1, 2, 0, 0, 0, 'release', 50, 'application/yaml', '', 'm', 'k1', 2)`}, ""},
		// Kind pins (proposal 003)
		{"artifact without a kind",
			[]string{`INSERT INTO artifact (group_id, artifact_id, kind_pk, created_by_pk) VALUES ('finance', 'x', NULL, 1)`}, "must be a kind entry"},
		{"artifact whose kind is not a kind",
			[]string{`INSERT INTO artifact (group_id, artifact_id, kind_pk, created_by_pk) VALUES ('finance', 'x', 5, 1)`}, "must be a kind entry"},
		{"task pinning another kind",
			[]string{`INSERT INTO version (artifact_pk, major, minor, patch, snapshot, state, kind_version_pk, content_type, content, content_mac, mac_key_id, created_by_pk)
			          VALUES (9, 1, 0, 0, 1, 'snapshot', 4, 'text/markdown', 'x', 'm', 'k1', 1)`}, "own kind"},
		{"task pinning its kind",
			[]string{`INSERT INTO version (artifact_pk, major, minor, patch, snapshot, state, kind_version_pk, content_type, content, content_mac, mac_key_id, created_by_pk)
			          VALUES (9, 1, 0, 0, 1, 'snapshot', 3, 'text/markdown', 'x', 'm', 'k1', 1)`}, ""},
		{"self-pin outside the kind of kinds",
			[]string{`INSERT INTO version (pk, artifact_pk, major, minor, patch, snapshot, state, kind_version_pk, content_type, content, content_mac, mac_key_id, created_by_pk)
			          VALUES (60, 9, 1, 0, 0, 1, 'snapshot', 60, 'text/markdown', 'x', 'm', 'k1', 1)`}, "own kind"},
		{"kind of kinds SNAPSHOT pins itself",
			[]string{`INSERT INTO version (pk, artifact_pk, major, minor, patch, snapshot, state, kind_version_pk, content_type, content, content_mac, mac_key_id, created_by_pk)
			          VALUES (60, 1, 3, 0, 0, 1, 'snapshot', 60, 'application/yaml', '', 'm', 'k1', 2)`}, ""},
		{"SNAPSHOT re-pinned to another kind",
			[]string{`UPDATE version SET kind_version_pk = 4 WHERE pk = 12`}, "own kind"},
		{"SNAPSHOT re-pinned within its kind",
			[]string{`UPDATE version SET kind_version_pk = 2 WHERE pk = 12`}, ""},
		{"SNAPSHOT cannot move to another artifact",
			[]string{`UPDATE version SET artifact_pk = 6 WHERE pk = 12`}, "belongs to one artifact"},
		{"release status may change",
			[]string{`UPDATE version SET status = 'deprecated', status_reason = 'old', replaced_by = 'finance:quotes:2.0.0' WHERE pk = 10`}, ""},
		{"SNAPSHOT content may change",
			[]string{`UPDATE version SET content = 'edit', rev = rev + 1 WHERE pk = 12`}, ""},
		{"SNAPSHOT may become promoted",
			[]string{`UPDATE version SET state = 'promoted' WHERE pk = 12`}, ""},
		{"purge allowed once",
			[]string{purgeRelease}, ""},
		{"purged version cannot change",
			[]string{purgeRelease, `UPDATE version SET status = 'active' WHERE pk = 10`}, "purged versions cannot change"},
		{"purge cannot renumber",
			[]string{strings.Replace(purgeRelease, "purged_by_pk = 1", "purged_by_pk = 1, patch = 7", 1)}, "released content is immutable"},
		{"purge cannot change the MAC",
			[]string{strings.Replace(purgeRelease, "purged_by_pk = 1", "purged_by_pk = 1, content_mac = 'x'", 1)}, "released content is immutable"},
		{"purge cannot change the kind pin",
			[]string{strings.Replace(purgeRelease, "purged_by_pk = 1", "purged_by_pk = 1, kind_version_pk = 2", 1)}, "released content is immutable"},
		{"purge must clear metadata",
			[]string{strings.Replace(purgeRelease, "metadata = NULL,", "", 1)}, "released content is immutable"},
		{"purged row cannot hold metadata",
			[]string{`INSERT INTO version (artifact_pk, major, minor, patch, snapshot, state, status, status_reason, content_type,
			          metadata, content, content_mac, mac_key_id, created_by_pk, purged_by_pk, purged_at, kind_version_pk)
			          VALUES (5, 9, 0, 0, 0, 'release', 'purged', 'r', 'text/markdown', '{}', NULL, 'm', 'k1', 1, 1, 'now', 1)`},
			"CHECK constraint failed"},
		{"purge requires a reason",
			[]string{strings.Replace(purgeRelease, "'leaked key'", "NULL", 1)}, "CHECK constraint failed"},
		{"released_at is set once",
			[]string{`UPDATE version SET released_at = '2027-01-01T00:00:00.000Z' WHERE pk = 10`}, "released_at cannot change"},
		{"released_at may be set during creation",
			[]string{`UPDATE version SET released_at = '2026-11-23T02:00:00.000Z' WHERE pk = 13`}, ""},
		{"releases cannot be deleted",
			[]string{`DELETE FROM version WHERE pk = 10`}, "releases cannot be deleted"},
		{"promoted SNAPSHOTs cannot be deleted",
			[]string{`DELETE FROM version WHERE pk = 11`}, "releases cannot be deleted"},
		{"SNAPSHOTs can be deleted",
			[]string{`DELETE FROM version WHERE pk = 12`}, ""},

		// Tags
		{"tags are lowercase",
			[]string{`INSERT INTO tag (version_pk, tag) VALUES (12, 'Source:x')`}, "CHECK constraint failed"},
		{"tags are at most 64 characters",
			[]string{`INSERT INTO tag (version_pk, tag) VALUES (12, '` + strings.Repeat("a", 65) + `')`}, "CHECK constraint failed"},

		// Edges
		{"manual edges limited to associative relations",
			[]string{`INSERT INTO edge (relation_pk, origin, subject_pk, object_coord, added_by_pk) VALUES (4, 'manual', 5, 'finance:other', 1)`},
			"manual edges are limited"},
		{"manual related-to allowed",
			[]string{`INSERT INTO edge (relation_pk, origin, subject_pk, object_coord, added_by_pk) VALUES (3, 'manual', 5, 'finance:other', 1)`}, ""},
		{"derived edges need a field path",
			[]string{`INSERT INTO edge (relation_pk, origin, subject_pk, subject_version_pk, object_coord, added_by_pk) VALUES (4, 'derived', 5, 12, 'finance:other', 1)`},
			"CHECK constraint failed"},
		{"manual edges are artifact-scoped",
			[]string{`INSERT INTO edge (relation_pk, origin, subject_pk, subject_version_pk, object_coord, added_by_pk) VALUES (3, 'manual', 5, 12, 'finance:other', 1)`},
			"CHECK constraint failed"},
		{"no edges on a finished release",
			[]string{`INSERT INTO edge (relation_pk, origin, source_field, subject_pk, subject_version_pk, object_coord, added_by_pk) VALUES (4, 'derived', 'x', 5, 10, 'finance:other', 1)`},
			"edges of a release are immutable"},
		{"no edges on a promoted SNAPSHOT",
			[]string{`INSERT INTO edge (relation_pk, origin, source_field, subject_pk, subject_version_pk, object_coord, added_by_pk) VALUES (4, 'derived', 'x', 5, 11, 'finance:other', 1)`},
			"edges of a release are immutable"},
		{"edges while a release is being created",
			[]string{`INSERT INTO edge (relation_pk, origin, source_field, subject_pk, subject_version_pk, object_coord, added_by_pk) VALUES (4, 'derived', 'x', 6, 13, 'finance:quotes', 1)`}, ""},
		{"edges on a SNAPSHOT",
			[]string{`INSERT INTO edge (relation_pk, origin, source_field, subject_pk, subject_version_pk, object_coord, added_by_pk) VALUES (4, 'derived', 'x', 5, 12, 'finance:other', 1)`}, ""},
		{"release edge target is frozen",
			[]string{`UPDATE edge SET object_coord = 'finance:x:1.0.0' WHERE pk = 1`}, "edges of a release are immutable"},
		{"release edge resolution may change",
			[]string{`UPDATE edge SET object_pk = 6, object_version_pk = 13 WHERE pk = 1`}, ""},
		{"release edges cannot be deleted",
			[]string{`DELETE FROM edge WHERE pk = 1`}, "edges of a release are immutable"},
		{"purged release edges can be deleted",
			[]string{purgeRelease, `DELETE FROM edge WHERE pk = 1`}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := openFixture(t)
			var err error
			for i, q := range tt.stmts {
				_, err = s.DB.Exec(q)
				if err != nil && i < len(tt.stmts)-1 {
					t.Fatalf("setup statement %d: %v", i, err)
				}
			}
			switch {
			case tt.wantErr == "" && err != nil:
				t.Fatalf("unexpected error: %v", err)
			case tt.wantErr != "" && err == nil:
				t.Fatalf("succeeded, want error containing %q", tt.wantErr)
			case tt.wantErr != "" && !strings.Contains(err.Error(), tt.wantErr):
				t.Fatalf("error %q, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestStaleRevisionRejected(t *testing.T) {
	s := openFixture(t)
	update := func(base int) int64 {
		res, err := s.DB.Exec(`UPDATE version SET content = 'x', rev = rev + 1 WHERE pk = 12 AND rev = ?`, base)
		if err != nil {
			t.Fatal(err)
		}
		n, _ := res.RowsAffected()
		return n
	}
	if n := update(1); n != 1 {
		t.Fatalf("update on current rev changed %d rows", n)
	}
	if n := update(1); n != 0 {
		t.Fatalf("update on stale rev changed %d rows", n)
	}
}

func TestTagNamespaceGenerated(t *testing.T) {
	s := openFixture(t)
	if _, err := s.DB.Exec(`INSERT INTO tag (version_pk, tag) VALUES (12, 'source:yahoo'), (12, 'stable')`); err != nil {
		t.Fatal(err)
	}
	rows, err := s.DB.Query(`SELECT tag, namespace FROM tag WHERE version_pk = 12 ORDER BY tag`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	want := map[string]sql.NullString{
		"source:yahoo": {String: "source", Valid: true},
		"stable":       {},
	}
	for rows.Next() {
		var tag string
		var ns sql.NullString
		rows.Scan(&tag, &ns)
		if ns != want[tag] {
			t.Errorf("tag %q namespace = %+v, want %+v", tag, ns, want[tag])
		}
	}
}

func TestSearchIndexFollowsSearchText(t *testing.T) {
	s := openFixture(t)
	count := func(q string) int {
		var n int
		if err := s.DB.QueryRow(`SELECT count(*) FROM search_fts WHERE search_fts MATCH ?`, q).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	exec := func(q string) {
		if _, err := s.DB.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO search_text (version_pk, group_id, artifact_id, summary, fields) VALUES (12, 'finance', 'quotes', 'stock quotes', 'tickers')`)
	if count("tickers") != 1 {
		t.Fatal("insert not indexed")
	}
	exec(`UPDATE search_text SET fields = 'prices' WHERE version_pk = 12`)
	if count("tickers") != 0 || count("prices") != 1 {
		t.Fatal("update not reindexed")
	}
	exec(`DELETE FROM version WHERE pk = 12`) // cascades to search_text
	if count("prices") != 0 {
		t.Fatal("cascade delete left an index row")
	}
}

// Pragmas are per connection; every pooled connection must have them.
func TestPragmasOnEveryConnection(t *testing.T) {
	s := openFixture(t)
	ctx := context.Background()
	var conns []*sql.Conn
	for range 4 {
		c, err := s.DB.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		conns = append(conns, c)
	}
	for i, c := range conns {
		for _, p := range []string{"foreign_keys", "secure_delete"} {
			var v int
			if err := c.QueryRowContext(ctx, "PRAGMA "+p).Scan(&v); err != nil {
				t.Fatal(err)
			}
			if v != 1 {
				t.Errorf("connection %d: %s = %d", i, p, v)
			}
		}
		c.Close()
	}
}

func TestOpenTwice(t *testing.T) {
	path := filepath.Join(t.TempDir(), "istando.db")
	for range 2 {
		s, err := Open(context.Background(), path)
		if err != nil {
			t.Fatal(err)
		}
		s.Close()
	}
}

// Purged tokens must leave the index file inside the purge transaction,
// not only at the post-commit optimize (proposal 002, fts5 secure-delete).
// This mimics real use: many entries indexed over several transactions,
// then a purge mixed with other writes and a failed statement.
func TestPurgedTokensLeaveIndexFile(t *testing.T) {
	s := openFixture(t)
	ctx := context.Background()
	const leak = "zqxleakedtoken"

	// Index 300 entries over 30 transactions, so the index has many
	// segments and automerge has run. The leak is in an early one.
	pk := 100
	for batch := range 30 {
		err := s.Tx(ctx, func(tx *sql.Tx) error {
			for i := range 10 {
				pk++
				summary := "entry summary words"
				if batch == 2 && i == 3 {
					summary = "contains " + leak + " by mistake"
				}
				if _, err := tx.Exec(`INSERT INTO version (pk, artifact_pk, major, minor, patch, snapshot, state, kind_version_pk,
					content_type, content, content_mac, mac_key_id, created_by_pk)
					VALUES (?, 6, 9, ?, 0, 1, 'snapshot', 1, 'text/markdown', 'x', 'm', 'k1', 1)`, pk, pk); err != nil {
					return err
				}
				if _, err := tx.Exec(`INSERT INTO search_text (version_pk, group_id, artifact_id, summary, fields) VALUES (?, 'g', 'a', ?, 'fields')`, pk, summary); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if n := countRawToken(t, s, leak); n == 0 {
		t.Fatal("setup: token not in the index file")
	}

	// Purge in a separate transaction with other writes and a failure.
	err := s.Tx(ctx, func(tx *sql.Tx) error {
		tx.Exec(`INSERT INTO search_text (version_pk, group_id, artifact_id, summary, fields) VALUES (999, 'g', 'a', 'no such version', NULL)`) // fails: FK
		if _, err := tx.Exec(`UPDATE search_text SET fields = 'more words' WHERE version_pk = 150`); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM search_text WHERE summary LIKE ?`, "%"+leak+"%"); err != nil {
			return err
		}
		_, err := tx.Exec(`UPDATE search_text SET fields = 'later write' WHERE version_pk = 250`)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}

	var matches int
	s.DB.QueryRow(`SELECT count(*) FROM search_fts WHERE search_fts MATCH ?`, leak).Scan(&matches)
	if matches != 0 {
		t.Fatalf("MATCH still finds the token %d times", matches)
	}
	if n := countRawToken(t, s, leak); n != 0 {
		t.Fatalf("token bytes still in search_fts_data (%d blocks) before optimize", n)
	}
}

func countRawToken(t *testing.T, s *Store, token string) int {
	t.Helper()
	rows, err := s.DB.Query(`SELECT block FROM search_fts_data`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var b []byte
		rows.Scan(&b)
		if strings.Contains(string(b), token) {
			n++
		}
	}
	return n
}
