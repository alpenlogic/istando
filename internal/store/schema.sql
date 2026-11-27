-- Istando schema. Applied verbatim from the design; the per-connection pragmas
-- (foreign_keys, secure_delete) are set by Open on every connection.

-- ── Identity ───────────────────────────────────────────────────────────
CREATE TABLE principal (
  pk           INTEGER PRIMARY KEY,
  name         TEXT NOT NULL UNIQUE CHECK (name GLOB '[a-z]*' AND name NOT GLOB '*[^a-z0-9-]*'),
  type         TEXT NOT NULL CHECK (type IN ('user','agent','system')),
  is_admin     INTEGER NOT NULL DEFAULT 0 CHECK (is_admin IN (0,1)),
  acts_for_pk  INTEGER REFERENCES principal(pk),   -- agents: the user they act for
  disabled_at  TEXT,
  created_at   TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  CHECK ((type = 'agent') = (acts_for_pk IS NOT NULL)),
  CHECK (type = 'user' OR is_admin = 0)
);
CREATE TRIGGER principal_acts_for_user
BEFORE INSERT ON principal
WHEN NEW.acts_for_pk IS NOT NULL
 AND (SELECT type FROM principal WHERE pk = NEW.acts_for_pk) <> 'user'
BEGIN
  SELECT RAISE(ABORT, 'agents act for users only');
END;
-- A principal's type is fixed; acts_for is re-checked on change (proposal 002).
CREATE TRIGGER principal_type_fixed
BEFORE UPDATE OF type ON principal
WHEN NEW.type IS NOT OLD.type
BEGIN
  SELECT RAISE(ABORT, 'principal type is fixed');
END;
-- An agent is an extension of one user, fixed at creation: it is never
-- moved to another user.
CREATE TRIGGER principal_acts_for_fixed
BEFORE UPDATE OF acts_for_pk ON principal
WHEN NEW.acts_for_pk IS NOT OLD.acts_for_pk
BEGIN
  SELECT RAISE(ABORT, 'an agent belongs to one user for life');
END;

-- Explicit permissions for system principals, e.g. 'generate:toml'.
-- An agent is an extension of its user: by default it has exactly its
-- user's permissions. Rows for an agent only NARROW it (an allow-list
-- within the user's permissions); no row means "same as the user" (Go).
CREATE TABLE grant (
  principal_pk INTEGER NOT NULL REFERENCES principal(pk),
  permission   TEXT NOT NULL,
  granted_by_pk INTEGER NOT NULL REFERENCES principal(pk),
  granted_at   TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  PRIMARY KEY (principal_pk, permission)
);

CREATE TABLE token (
  pk            INTEGER PRIMARY KEY,
  principal_pk  INTEGER NOT NULL REFERENCES principal(pk),
  token_sha256  TEXT NOT NULL UNIQUE,              -- never the token itself
  expires_at    TEXT,
  revoked_at    TEXT,
  created_at    TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  -- 0: the token carries none of its principal's admin rights (an
  -- admin's everyday token; the admin token is kept behind nod).
  admin         INTEGER NOT NULL DEFAULT 1 CHECK (admin IN (0, 1))
);

CREATE TABLE team (
  pk          INTEGER PRIMARY KEY,
  name        TEXT NOT NULL UNIQUE,
  created_at  TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
);
CREATE TABLE team_member (
  team_pk       INTEGER NOT NULL REFERENCES team(pk),
  principal_pk  INTEGER NOT NULL REFERENCES principal(pk),
  role          TEXT NOT NULL CHECK (role IN ('maintainer','member')),
  PRIMARY KEY (team_pk, principal_pk)
);
CREATE TRIGGER team_member_users_only
BEFORE INSERT ON team_member
WHEN (SELECT type FROM principal WHERE pk = NEW.principal_pk) <> 'user'
BEGIN
  SELECT RAISE(ABORT, 'team members must be users');
END;
CREATE TRIGGER team_member_users_only_update
BEFORE UPDATE OF principal_pk ON team_member
WHEN (SELECT type FROM principal WHERE pk = NEW.principal_pk) IS NOT 'user'
BEGIN
  SELECT RAISE(ABORT, 'team members must be users');
END;

CREATE TABLE group_owner (
  group_id        TEXT PRIMARY KEY,
  owner_user_pk   INTEGER REFERENCES principal(pk),
  owner_team_pk   INTEGER REFERENCES team(pk),
  CHECK ((owner_user_pk IS NULL) <> (owner_team_pk IS NULL))
);

-- ── Entries ────────────────────────────────────────────────────────────
CREATE TABLE artifact (
  pk            INTEGER PRIMARY KEY,
  group_id      TEXT NOT NULL CHECK (group_id GLOB '[a-z]*' AND group_id NOT GLOB '*[^a-z0-9.-]*'),
  artifact_id   TEXT NOT NULL CHECK (artifact_id GLOB '[a-z]*' AND artifact_id NOT GLOB '*[^a-z0-9-]*'),
  kind_pk       INTEGER REFERENCES artifact(pk),   -- NULL only for registry.kind:kind
  relocated_to  INTEGER REFERENCES artifact(pk),
  created_by_pk INTEGER NOT NULL REFERENCES principal(pk),
  created_at    TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  name          TEXT,                              -- display name, for search; NULL = none
  UNIQUE (group_id, artifact_id)
);
-- Other names an artifact is searched by. Search only: never an address.
CREATE TABLE artifact_alias (
  artifact_pk INTEGER NOT NULL REFERENCES artifact(pk),
  alias       TEXT NOT NULL COLLATE NOCASE,
  PRIMARY KEY (artifact_pk, alias)
);
CREATE TRIGGER artifact_kind_fixed
BEFORE UPDATE OF kind_pk, group_id, artifact_id ON artifact
BEGIN
  SELECT RAISE(ABORT, 'kind and coordinate are fixed; use relocation to rename');
END;
-- kind_pk is NULL only for registry.kind:kind, and otherwise names a kind
-- entry (proposal 003). kind_pk never changes after insert.
CREATE TRIGGER artifact_kind_required
BEFORE INSERT ON artifact
WHEN (NEW.kind_pk IS NULL
      AND NOT (NEW.group_id = 'registry.kind' AND NEW.artifact_id = 'kind'))
  OR (NEW.kind_pk IS NOT NULL
      AND (SELECT group_id FROM artifact WHERE pk = NEW.kind_pk)
          NOT IN ('registry.kind', 'registry.kind.added'))
BEGIN
  SELECT RAISE(ABORT, 'an artifact''s kind must be a kind entry');
END;

CREATE TABLE version (
  pk              INTEGER PRIMARY KEY,
  artifact_pk     INTEGER NOT NULL REFERENCES artifact(pk),
  major           INTEGER NOT NULL CHECK (major >= 0),
  minor           INTEGER NOT NULL CHECK (minor >= 0),
  patch           INTEGER NOT NULL CHECK (patch >= 0),
  snapshot        INTEGER NOT NULL CHECK (snapshot IN (0,1)),
  state           TEXT NOT NULL CHECK (state IN ('snapshot','promoted','release')),
  status          TEXT NOT NULL DEFAULT 'active'
                  CHECK (status IN ('active','deprecated','yanked','purged')),
  status_reason   TEXT,
  replaced_by     TEXT,
  pre_yank_status TEXT CHECK (pre_yank_status IN ('active','deprecated')),  -- what un-yank restores (proposal 006)
  pre_yank_reason TEXT,                              -- the deprecation reason a yank replaced
  shared          INTEGER NOT NULL DEFAULT 0 CHECK (shared IN (0,1)),
  kind_version_pk INTEGER REFERENCES version(pk),
  summary         TEXT,
  content_type    TEXT,
  metadata        TEXT,                              -- canonical JSON (proposal 001)
  content         BLOB,
  content_mac     TEXT NOT NULL,                     -- HMAC-SHA256; kept after purge
  mac_key_id      TEXT NOT NULL,                     -- which server key made content_mac
  rev             INTEGER NOT NULL DEFAULT 1,        -- SNAPSHOT optimistic concurrency
  created_by_pk   INTEGER NOT NULL REFERENCES principal(pk),
  promoted_by_pk  INTEGER REFERENCES principal(pk),
  created_at      TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  released_at     TEXT,                              -- NULL on a release row = still being created
  shared_at       TEXT,
  purged_by_pk    INTEGER REFERENCES principal(pk),
  purged_at       TEXT,
  UNIQUE (artifact_pk, major, minor, patch, snapshot),
  CHECK ((snapshot = 1) = (state IN ('snapshot','promoted'))),
  CHECK (shared = 0 OR state = 'release'),
  CHECK ((status = 'purged') = (content IS NULL)),
  CHECK (status <> 'purged' OR (summary IS NULL AND metadata IS NULL AND replaced_by IS NULL
         AND purged_by_pk IS NOT NULL AND purged_at IS NOT NULL AND status_reason IS NOT NULL
         AND pre_yank_status IS NULL AND pre_yank_reason IS NULL)),
  CHECK (status = 'purged' OR content_type IS NOT NULL),
  CHECK (status = 'purged' OR (status = 'yanked') = (pre_yank_status IS NOT NULL))
);
CREATE INDEX version_semver ON version (artifact_pk, major DESC, minor DESC, patch DESC, snapshot);

-- Released and promoted content is immutable. The single exception turns
-- the row into a tombstone: content and summary cleared, and nothing that
-- identifies the version may change.
CREATE TRIGGER version_immutable
BEFORE UPDATE OF content, content_type, metadata, content_mac, mac_key_id, major, minor, patch,
                 snapshot, artifact_pk, kind_version_pk, summary, state,
                 created_by_pk, promoted_by_pk, created_at
ON version
WHEN OLD.state IN ('release','promoted')
 AND NOT (NEW.status = 'purged' AND NEW.content IS NULL AND NEW.summary IS NULL
          AND NEW.metadata IS NULL
          AND NEW.content_type IS OLD.content_type
          AND NEW.created_by_pk = OLD.created_by_pk
          AND NEW.promoted_by_pk IS OLD.promoted_by_pk
          AND NEW.created_at = OLD.created_at
          AND NEW.content_mac = OLD.content_mac AND NEW.mac_key_id = OLD.mac_key_id
          AND NEW.major = OLD.major AND NEW.minor = OLD.minor AND NEW.patch = OLD.patch
          AND NEW.snapshot = OLD.snapshot AND NEW.artifact_pk = OLD.artifact_pk
          AND NEW.state = OLD.state
          AND NEW.kind_version_pk IS OLD.kind_version_pk)
BEGIN
  SELECT RAISE(ABORT, 'released content is immutable');
END;
-- (A SNAPSHOT's state may still change from 'snapshot' to 'promoted' during
--  promotion: OLD.state = 'snapshot' is not covered by the trigger above.
--  That is the only state change a SNAPSHOT may make; proposal 002.)
CREATE TRIGGER version_state_change
BEFORE UPDATE OF state, snapshot ON version
WHEN OLD.state = 'snapshot'
 AND NOT (NEW.state IN ('snapshot','promoted') AND NEW.snapshot = 1)
BEGIN
  SELECT RAISE(ABORT, 'a SNAPSHOT becomes a release only by promotion');
END;

-- A release pins a released kind. registry.kind:kind's release pins
-- itself: promotion supplies its pk in the INSERT (NEW.pk is only known
-- when supplied), and Go refuses a self-pin for any other artifact.
CREATE TRIGGER version_release_kind_pin
BEFORE INSERT ON version
WHEN NEW.state = 'release'
 AND NOT (NEW.kind_version_pk IS NEW.pk
          OR coalesce((SELECT state FROM version WHERE pk = NEW.kind_version_pk) = 'release', 0))
-- (coalesce: a NULL kind_version_pk must fail the check, not make it unknown)
BEGIN
  SELECT RAISE(ABORT, 'a release pins a released kind');
END;
-- A version never moves to another artifact, at any state: a SNAPSHOT can
-- be edited, renumbered and promoted, but reusing it elsewhere is a copy
-- into a new entry (proposal 003).
CREATE TRIGGER version_artifact_fixed
BEFORE UPDATE OF artifact_pk ON version
WHEN NEW.artifact_pk IS NOT OLD.artifact_pk
BEGIN
  SELECT RAISE(ABORT, 'a version belongs to one artifact');
END;
-- Every version pins a version of its own artifact's kind; only
-- registry.kind:kind (the one artifact with kind_pk NULL) pins itself or
-- an earlier version of itself (proposal 003). The writer supplies the pk
-- for a self-pin, since NEW.pk is only known when supplied.
CREATE TRIGGER version_kind_pin_own_kind
BEFORE INSERT ON version
WHEN NOT coalesce(
  CASE WHEN (SELECT kind_pk FROM artifact WHERE pk = NEW.artifact_pk) IS NULL
       THEN NEW.kind_version_pk IS NEW.pk
         OR (SELECT artifact_pk FROM version WHERE pk = NEW.kind_version_pk) = NEW.artifact_pk
       ELSE (SELECT artifact_pk FROM version WHERE pk = NEW.kind_version_pk)
            = (SELECT kind_pk FROM artifact WHERE pk = NEW.artifact_pk)
  END, 0)
BEGIN
  SELECT RAISE(ABORT, 'kind pin must be a version of the entry''s own kind');
END;
CREATE TRIGGER version_kind_pin_own_kind_update
BEFORE UPDATE OF kind_version_pk ON version
WHEN NOT coalesce(
  CASE WHEN (SELECT kind_pk FROM artifact WHERE pk = NEW.artifact_pk) IS NULL
       THEN NEW.kind_version_pk IS NEW.pk
         OR (SELECT artifact_pk FROM version WHERE pk = NEW.kind_version_pk) = NEW.artifact_pk
       ELSE (SELECT artifact_pk FROM version WHERE pk = NEW.kind_version_pk)
            = (SELECT kind_pk FROM artifact WHERE pk = NEW.artifact_pk)
  END, 0)
BEGIN
  SELECT RAISE(ABORT, 'kind pin must be a version of the entry''s own kind');
END;

-- released_at is set once, at the end of promotion, and never changes:
-- it is what freezes a release's edges.
CREATE TRIGGER version_released_at_fixed
BEFORE UPDATE OF released_at ON version
WHEN OLD.released_at IS NOT NULL AND NEW.released_at IS NOT OLD.released_at
BEGIN
  SELECT RAISE(ABORT, 'released_at cannot change once set');
END;

CREATE TRIGGER version_purge_final
BEFORE UPDATE ON version
WHEN OLD.status = 'purged'
BEGIN
  SELECT RAISE(ABORT, 'purged versions cannot change');
END;

CREATE TRIGGER version_no_delete_release
BEFORE DELETE ON version
WHEN OLD.state IN ('release','promoted')
BEGIN
  SELECT RAISE(ABORT, 'releases cannot be deleted; purge instead');
END;

CREATE TABLE revision (
  pk              INTEGER PRIMARY KEY,
  version_pk      INTEGER NOT NULL REFERENCES version(pk) ON DELETE CASCADE,
  rev             INTEGER NOT NULL,
  metadata        TEXT,
  content         BLOB NOT NULL,
  content_mac     TEXT NOT NULL,
  mac_key_id      TEXT NOT NULL,
  actor_pk        INTEGER NOT NULL REFERENCES principal(pk),
  on_behalf_of_pk INTEGER REFERENCES principal(pk),
  at              TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  UNIQUE (version_pk, rev)
);
-- Revisions are history (proposal 002). A SNAPSHOT delete cascades here
-- with state 'snapshot'; purge marks the version purged before deleting.
CREATE TRIGGER revision_immutable
BEFORE UPDATE ON revision
BEGIN
  SELECT RAISE(ABORT, 'revisions are immutable');
END;
CREATE TRIGGER revision_delete
BEFORE DELETE ON revision
WHEN (SELECT state FROM version WHERE pk = OLD.version_pk) <> 'snapshot'
 AND (SELECT status FROM version WHERE pk = OLD.version_pk) <> 'purged'
BEGIN
  SELECT RAISE(ABORT, 'revisions of a promoted SNAPSHOT are kept until purge');
END;

CREATE TABLE tag (
  version_pk INTEGER NOT NULL REFERENCES version(pk) ON DELETE CASCADE,
  tag        TEXT NOT NULL CHECK (tag = lower(tag) AND length(tag) <= 64),
  namespace  TEXT GENERATED ALWAYS AS (
               CASE WHEN instr(tag, ':') > 0 THEN substr(tag, 1, instr(tag, ':') - 1) END
             ) STORED,
  PRIMARY KEY (version_pk, tag)
);
CREATE INDEX tag_by_tag ON tag (tag);
CREATE INDEX tag_by_namespace ON tag (namespace);

-- ── Relationships ──────────────────────────────────────────────────────
-- The target is stored as coordinate text; object_pk / object_version_pk
-- are the resolved rows, NULL while dangling, recomputed when targets are
-- created, deleted or relocated. A floating reference has a pinned subject
-- version and a NULL object_version_pk.
CREATE TABLE edge (
  pk                 INTEGER PRIMARY KEY,
  relation_pk        INTEGER NOT NULL REFERENCES artifact(pk),
  origin             TEXT NOT NULL CHECK (origin IN ('derived','manual')),
  source_field       TEXT,                 -- derived: the concrete path, e.g. steps[2].ref
  subject_pk         INTEGER NOT NULL REFERENCES artifact(pk),
  subject_version_pk INTEGER REFERENCES version(pk) ON DELETE CASCADE,
  object_coord       TEXT NOT NULL,        -- as written: g:a:1.2.3, g:a:1.x, or g:a
  object_pk          INTEGER REFERENCES artifact(pk) ON DELETE SET NULL,
  object_version_pk  INTEGER REFERENCES version(pk) ON DELETE SET NULL,
  added_by_pk        INTEGER NOT NULL REFERENCES principal(pk),
  added_at           TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  removed_at         TEXT,
  CHECK ((origin = 'derived') = (source_field IS NOT NULL)),
  CHECK (origin = 'derived' OR subject_version_pk IS NULL),
  CHECK (subject_version_pk IS NOT NULL OR object_version_pk IS NULL),
  CHECK (removed_at IS NULL OR origin = 'manual')
);
CREATE UNIQUE INDEX edge_unique ON edge (
  relation_pk, subject_pk, ifnull(subject_version_pk, 0), object_coord, ifnull(source_field, '')
) WHERE removed_at IS NULL;
CREATE INDEX edge_out ON edge (subject_pk, subject_version_pk);
CREATE INDEX edge_in  ON edge (object_pk, object_version_pk);
CREATE INDEX edge_rel ON edge (relation_pk);
CREATE INDEX edge_dangling ON edge (object_coord) WHERE object_pk IS NULL;

-- Manual edges only for the associative relations.
CREATE TRIGGER edge_manual_relations
BEFORE INSERT ON edge
WHEN NEW.origin = 'manual'
 AND (SELECT group_id || ':' || artifact_id FROM artifact WHERE pk = NEW.relation_pk)
     NOT IN ('registry.relation:related-to','registry.relation:supersedes','registry.relation:governed-by')
BEGIN
  SELECT RAISE(ABORT, 'manual edges are limited to related-to, supersedes, governed-by');
END;

-- Edges of a release are written only while the release is being created
-- (released_at NULL), then frozen. A promoted SNAPSHOT never takes new
-- edges. Purge may delete them afterwards.
CREATE TRIGGER edge_release_insert
BEFORE INSERT ON edge
WHEN NEW.subject_version_pk IS NOT NULL
 AND ((SELECT state FROM version WHERE pk = NEW.subject_version_pk) = 'promoted'
      OR ((SELECT state FROM version WHERE pk = NEW.subject_version_pk) = 'release'
          AND (SELECT released_at FROM version WHERE pk = NEW.subject_version_pk) IS NOT NULL))
BEGIN
  SELECT RAISE(ABORT, 'edges of a release are immutable');
END;
CREATE TRIGGER edge_release_update
BEFORE UPDATE OF relation_pk, origin, source_field, subject_pk, subject_version_pk, object_coord ON edge
WHEN OLD.subject_version_pk IS NOT NULL
 AND (SELECT state FROM version WHERE pk = OLD.subject_version_pk) IN ('release','promoted')
BEGIN
  SELECT RAISE(ABORT, 'edges of a release are immutable');
END;
-- (object_pk / object_version_pk may still be re-resolved: they are an index.)
CREATE TRIGGER edge_release_delete
BEFORE DELETE ON edge
WHEN OLD.subject_version_pk IS NOT NULL
 AND (SELECT state FROM version WHERE pk = OLD.subject_version_pk) IN ('release','promoted')
 AND (SELECT status FROM version WHERE pk = OLD.subject_version_pk) <> 'purged'
BEGIN
  SELECT RAISE(ABORT, 'edges of a release are immutable');
END;

-- ── Search text ────────────────────────────────────────────────────────
CREATE TABLE search_text (
  version_pk  INTEGER PRIMARY KEY REFERENCES version(pk) ON DELETE CASCADE,
  group_id    TEXT NOT NULL,
  artifact_id TEXT NOT NULL,
  summary     TEXT,
  fields      TEXT,
  names       TEXT                               -- the artifact's name and aliases
);
CREATE VIRTUAL TABLE search_fts USING fts5 (
  group_id, artifact_id, summary, fields, names,
  content = 'search_text', content_rowid = 'version_pk',
  tokenize = 'porter unicode61'
);
-- 'delete' removes tokens inside the purge transaction, not only at the
-- next merge (proposal 002). The post-commit optimize stays as cleanup.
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

-- ── Approval keys (nod) ─────────────────────────────────────────────────
-- A person's enrolled approval key: the public half of a Secure Enclave
-- key that signs only with their Touch ID or login password. One per user.
CREATE TABLE approver_key (
  user_pk     INTEGER PRIMARY KEY REFERENCES principal(pk),
  public_key  TEXT NOT NULL,                       -- nod's one-line form
  fingerprint TEXT NOT NULL,
  enrolled_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
);

-- ── Scanner allow markers and audit ────────────────────────────────────
CREATE TABLE scan_allow (
  pk             INTEGER PRIMARY KEY,
  version_pk     INTEGER NOT NULL REFERENCES version(pk) ON DELETE CASCADE,
  field_path     TEXT NOT NULL,
  span_mac       TEXT NOT NULL,         -- HMAC of the flagged span, never the span
  mac_key_id     TEXT NOT NULL,         -- which server key made span_mac
  rule           TEXT NOT NULL,
  approved_by_pk INTEGER NOT NULL REFERENCES principal(pk),
  approved_at    TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  UNIQUE (version_pk, field_path, span_mac, rule)
);

CREATE TABLE audit (
  pk              INTEGER PRIMARY KEY,
  at              TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  actor_pk        INTEGER NOT NULL REFERENCES principal(pk),   -- from authentication only
  on_behalf_of_pk INTEGER REFERENCES principal(pk),
  action          TEXT NOT NULL,
  target          TEXT NOT NULL,
  detail          TEXT                                         -- JSON; never content or secrets
);
