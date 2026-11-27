package store

// A migration upgrades a database made by an earlier schema.sql. from is
// that schema's user_version (the hash of its text); to is the version the
// step produces, 0 for the current schema. Each step runs in the opening
// transaction, so a failed step changes nothing. A step must leave the
// database exactly as schema.sql builds it; TestMigrations checks that
// against the old schema kept in testdata.
//
// When schema.sql changes again: copy the current schema.sql to
// testdata/schema-N.sql first, set the newest step's to to the version it
// produces today (no longer 0), and add a step from there with to 0.
type migration struct {
	from, to int32
	sql      string
}

var migrations = []migration{
	// Artifact names and aliases (get_index): artifact.name, the
	// artifact_alias table, and a names column in the search index.
	{from: 1669039202, to: 872712450, sql: `
ALTER TABLE artifact ADD COLUMN name TEXT;
CREATE TABLE artifact_alias (
  artifact_pk INTEGER NOT NULL REFERENCES artifact(pk),
  alias       TEXT NOT NULL COLLATE NOCASE,
  PRIMARY KEY (artifact_pk, alias)
);
DROP TRIGGER search_ai;
DROP TRIGGER search_ad;
DROP TRIGGER search_au;
DROP TABLE search_fts;
ALTER TABLE search_text ADD COLUMN names TEXT;
CREATE VIRTUAL TABLE search_fts USING fts5 (
  group_id, artifact_id, summary, fields, names,
  content = 'search_text', content_rowid = 'version_pk',
  tokenize = 'porter unicode61'
);
INSERT INTO search_fts (search_fts, rank) VALUES ('secure-delete', 1);
CREATE TRIGGER search_ai AFTER INSERT ON search_text BEGIN
  INSERT INTO search_fts (rowid, group_id, artifact_id, summary, fields, names)
  VALUES (new.version_pk, new.group_id, new.artifact_id, new.summary, new.fields, new.names);
END;
CREATE TRIGGER search_ad AFTER DELETE ON search_text BEGIN
  INSERT INTO search_fts (search_fts, rowid, group_id, artifact_id, summary, fields, names)
  VALUES ('delete', old.version_pk, old.group_id, old.artifact_id, old.summary, old.fields, old.names);
END;
CREATE TRIGGER search_au AFTER UPDATE ON search_text BEGIN
  INSERT INTO search_fts (search_fts, rowid, group_id, artifact_id, summary, fields, names)
  VALUES ('delete', old.version_pk, old.group_id, old.artifact_id, old.summary, old.fields, old.names);
  INSERT INTO search_fts (rowid, group_id, artifact_id, summary, fields, names)
  VALUES (new.version_pk, new.group_id, new.artifact_id, new.summary, new.fields, new.names);
END;
INSERT INTO search_fts (search_fts) VALUES ('rebuild');
`},
	// Touch ID approvals (nod): each person's enrolled public key.
	{from: 872712450, to: 1378702495, sql: `
CREATE TABLE approver_key (
  user_pk     INTEGER PRIMARY KEY REFERENCES principal(pk),
  public_key  TEXT NOT NULL,
  fingerprint TEXT NOT NULL,
  enrolled_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
);
`},
	// Tokens without admin rights: an admin's everyday token.
	{from: 1378702495, to: 0, sql: `
ALTER TABLE token ADD COLUMN admin INTEGER NOT NULL DEFAULT 1 CHECK (admin IN (0, 1));
`},
}

func findMigration(from int32) (migration, bool) {
	for _, m := range migrations {
		if m.from == from {
			return m, true
		}
	}
	return migration{}, false
}
