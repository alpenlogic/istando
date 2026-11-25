# Istando: Design

The design for beta.1: search, schema and validation details for the
[specification](specification.md) ("SPEC" in citations; this document is
"DESIGN").
All timestamps are UTC (ISO-8601, `Z`).

## 1. Versions

Strict format: `MAJOR.MINOR.PATCH` or `MAJOR.MINOR.PATCH-SNAPSHOT`.

- Each part is a non-negative integer with no leading zeros (`1.02.0` is
  invalid).
- The only allowed qualifier is `-SNAPSHOT`. No other pre-release labels and
  no build metadata.
- **Ordering is numeric, part by part:** `1.10.0` > `1.9.0` > `1.2.10` > `1.2.9`.
- **A SNAPSHOT sorts just below its release:**
  `1.2.3-SNAPSHOT` < `1.2.3` < `1.2.4-SNAPSHOT`.
- Stored as integer columns (`major`, `minor`, `patch`, `snapshot`), never
  compared as strings.

## 2. Search, level 1: coordinates, kind, version

All filters are optional and combine with AND.

| Field | Matching |
|---|---|
| `groupId` | Exact (`finance`), or subtree (`finance.*` matches `finance` and every `finance.…` group). |
| `artifactId` | Exact, or a glob with `*` (`stock*`). |
| `kind` | Exact; may be a list (any of). Short names (`skill`) resolve to the full coordinate in `registry.kind` or `registry.kind.added`; names are unique across both. |
| `version` | Pattern (below). |
| `audience` | `personal`, `team`, `shared`, or a list. Always also limited to what the caller can see (SPEC section 7). |

### Version patterns

The wildcard is `x`, `X` or `*`, all equivalent. **Once a part is a
wildcard, every part after it must be a wildcard too,** so `1.x.3` is
rejected with an error rather than guessed at.

| Pattern | Matches | Does not match |
|---|---|---|
| `1.2.3` | exactly `1.2.3` | `1.2.3-SNAPSHOT`, `1.2.30`, `11.2.3` |
| `1.2.3-SNAPSHOT` | exactly `1.2.3-SNAPSHOT` | `1.2.3` |
| `1.2.x` (= `1.2.*`) | `1.2.0`, `1.2.3`, `1.2.10` | `1.20.0`, `1.3.0`, `11.2.0` |
| `1.x.x` (= `1.x`, `1.*`) | `1.0.0`, `1.2.3`, `1.10.0` | `10.0.0`, `2.0.0`, `0.9.0` |
| `x` (= `x.x.x`, `*`, or omitted) | every version | — |
| `1.x.3`, `x.2.x`, `1.2`, `v1.2.3`, `1.2.3.4` | **error: invalid pattern** | |

These are the cases implementations commonly get wrong: matching
`1.2.x` with string prefixes catches `1.20.0`, and `1.x` catches `10.0.0`.
We match on integer parts.

**SNAPSHOTs and wildcards:**
- Wildcard patterns match SNAPSHOTs and RELEASEs alike (`1.2.x` matches
  `1.2.4-SNAPSHOT`); result shaping then picks the current ones.
- An exact pattern means exactly what it says: `1.2.3` is the release and
  `1.2.3-SNAPSHOT` is the snapshot.

**Bare `1.2`** is rejected rather than read as `1.2.0` or `1.2.x`.
Ambiguity is an error. **This asymmetry is intended:** `1.x` has two parts
but is accepted, because a trailing wildcard means "everything below".
`1.2` is rejected because it could mean `1.2.0` or `1.2.x`.

### Result shaping

- **Sort:** semver descending within each artifact; artifacts by
  `groupId:artifactId`.
- **Default: the current versions.** Each artifact gives its **newest
  matching release**, plus its **newest matching SNAPSHOT only when that
  is newer** than the release. If the release is newer, only the release
  is returned. This is the same pick as `get_index`.
- `all: true` returns **every matching version**, releases and
  SNAPSHOTs, that is not yanked and not a tombstone (active and
  deprecated). A `status` given with it still decides.
- `latest: true` keeps only the **highest** of the versions picked per
  artifact: `finance.*`, kind `skill`, version `1.x`, `latest: true`
  gives the newest 1.x version of every finance skill.
- `status` filter: `active` (default), `deprecated`, `yanked`, or `any`.
  Deprecated and yanked versions are excluded by default. An exact
  version lookup returns them anyway, with their status shown. Purged
  versions return as tombstones on exact lookup only.
- **Visibility is applied to every query** before anything else: the
  caller's audience view (SPEC section 7). Invisible entries behave as
  nonexistent, including in counts and warnings.
- Each result carries **provenance**: author, approver, released at
  (UTC).
- **Relocations:** a search hit on a relocated coordinate returns the
  target with a `relocatedFrom` note.
- Paging: `limit` (default 50, max 500) and an opaque `cursor`.

**Ranges (later, if needed):** Maven ranges such as `[1.2.0,2.0.0)`.
Wildcards cover the stated need, so ranges are deferred. The integer
columns already support them.

## 3. Search, level 2: tags

Tags are per version, so tag filters match **versions**, and combine with
the level 1 filters on the same version rows.

| Field | Meaning |
|---|---|
| `tagsAll` | version has every listed tag |
| `tagsAny` | version has at least one |
| `tagsNone` | version has none of these |

- Exact tag (`source:yahoo`) or namespace wildcard (`source:*`).
- Tags are normalized to lowercase on write and on query.
- **Default: tags apply to each artifact's current versions** (the
  newest release among the level 1 matches, status filter included, and
  a newer SNAPSHOT), each on its own tags. An artifact whose current
  versions lack the tag is not returned, even if an older version has it.
  That way an old, superseded version is never surfaced as the answer.
  With `all`, every version is matched on its own tags.
- `latestMatching: true` instead matches every version on its own tags
  (with `latest`, the newest version that has them). Use it to find, for
  example, the last release that was tagged `stable`.

## 4. Level 3: text

- `text` searches, with SQLite FTS5:
  - `groupId`;
  - `artifactId`;
  - `summary`;
  - each kind's **searchable fields**, declared on the kind:
    - agent and skill `description`;
    - service tool `name` and `description`;
    - model `capabilities`;
    - task directions (the whole body);
    - prompt and policy summaries.
- These are the fields written to help agents choose, so text search
  doubles as search by purpose.
- Text applies **after** the current versions are picked, so text that
  only a superseded version has finds nothing unless `all` is set.
- The index is an external-content FTS5 table over `search_text` (section
  6). Its rows are kept in sync by triggers, so SNAPSHOT edits and purges
  update it.
- **Phase 2:** embeddings of the same text by a local embedding model,
  stored in a separate table (`version_embedding`), for semantic search.
  No core-table changes are needed.
- Full-content search: not planned.

## 5. Search API (MCP `search`)

```json
{
  "groupId": "finance.*",
  "artifactId": "stock*",
  "kind": ["skill", "workflow"],
  "version": "1.x",
  "all": false,
  "status": "active",
  "tagsAll": ["source:yahoo"],
  "tagsAny": [],
  "tagsNone": ["experimental"],
  "text": null,
  "audience": null,
  "latest": true,
  "latestMatching": false,
  "limit": 50,
  "cursor": null
}
```

Each result:
- coordinate, kind, version, status, audience;
- summary, tags;
- provenance;
- a `related` count.

Fetching content and the neighborhood is `get`.

## 6. SQLite schema

All timestamps are UTC text, `strftime('%Y-%m-%dT%H:%M:%fZ','now')`.
Content hashes are **HMAC-SHA256 with a server key** (`content_mac`,
with the key's id in `mac_key_id`), so a tombstone's hash can't be used to
guess leaked text offline. The key lives in the secrets manager, never in
this file.

**Entry storage.** An entry has three
parts, stored separately:
- the envelope (coordinate, kind, summary, tags) in columns;
- the kind-specific metadata as canonical JSON in `metadata`;
- the body, exactly as given, in `content`.

For Markdown kinds, writes may send frontmatter: the server splits it
into envelope and metadata, stores the rest as the body, and rebuilds
the frontmatter on read so one file round-trips. Kind and relation
entries are metadata only, with an empty body.
`content_mac` = HMAC(canonical JSON of {metadata, summary} ‖ 0x00 ‖
body), so a promoted release matches its SNAPSHOT's MAC exactly.

Only `istando-server` opens this file (SPEC section 11). It sets
`PRAGMA foreign_keys = ON` and `PRAGMA secure_delete = ON` on **every
connection**: neither setting is stored in the file. Check-then-write
operations run in `BEGIN IMMEDIATE` transactions.

```sql
-- Per connection, set by istando-server on every connection it opens:
PRAGMA foreign_keys = ON;
PRAGMA secure_delete = ON;     -- deleted bytes are overwritten, not left in free pages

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
-- A principal's type is fixed; acts_for is re-checked on change.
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
  created_at    TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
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
  UNIQUE (group_id, artifact_id)
);
CREATE TRIGGER artifact_kind_fixed
BEFORE UPDATE OF kind_pk, group_id, artifact_id ON artifact
BEGIN
  SELECT RAISE(ABORT, 'kind and coordinate are fixed; use relocation to rename');
END;
-- kind_pk is NULL only for registry.kind:kind, and otherwise names a kind
-- entry. kind_pk never changes after insert.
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
  pre_yank_status TEXT CHECK (pre_yank_status IN ('active','deprecated')),  -- what un-yank restores
  pre_yank_reason TEXT,                              -- the deprecation reason a yank replaced
  shared          INTEGER NOT NULL DEFAULT 0 CHECK (shared IN (0,1)),
  kind_version_pk INTEGER REFERENCES version(pk),
  summary         TEXT,
  content_type    TEXT,
  metadata        TEXT,                              -- canonical JSON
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
--  That is the only state change a SNAPSHOT may make.)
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
-- into a new entry.
CREATE TRIGGER version_artifact_fixed
BEFORE UPDATE OF artifact_pk ON version
WHEN NEW.artifact_pk IS NOT OLD.artifact_pk
BEGIN
  SELECT RAISE(ABORT, 'a version belongs to one artifact');
END;
-- Every version pins a version of its own artifact's kind; only
-- registry.kind:kind (the one artifact with kind_pk NULL) pins itself or
-- an earlier version of itself. The writer supplies the pk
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
-- Revisions are history. A SNAPSHOT delete cascades here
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
  fields      TEXT
);
CREATE VIRTUAL TABLE search_fts USING fts5 (
  group_id, artifact_id, summary, fields,
  content = 'search_text', content_rowid = 'version_pk',
  tokenize = 'porter unicode61'
);
-- 'delete' removes tokens inside the purge transaction, not only at the
-- next merge. The post-commit optimize stays as cleanup.
INSERT INTO search_fts (search_fts, rank) VALUES ('secure-delete', 1);
CREATE TRIGGER search_ai AFTER INSERT ON search_text BEGIN
  INSERT INTO search_fts (rowid, group_id, artifact_id, summary, fields)
  VALUES (new.version_pk, new.group_id, new.artifact_id, new.summary, new.fields);
END;
CREATE TRIGGER search_ad AFTER DELETE ON search_text BEGIN
  INSERT INTO search_fts (search_fts, rowid, group_id, artifact_id, summary, fields)
  VALUES ('delete', old.version_pk, old.group_id, old.artifact_id, old.summary, old.fields);
END;
CREATE TRIGGER search_au AFTER UPDATE ON search_text BEGIN
  INSERT INTO search_fts (search_fts, rowid, group_id, artifact_id, summary, fields)
  VALUES ('delete', old.version_pk, old.group_id, old.artifact_id, old.summary, old.fields);
  INSERT INTO search_fts (rowid, group_id, artifact_id, summary, fields)
  VALUES (new.version_pk, new.group_id, new.artifact_id, new.summary, new.fields);
END;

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
```

Notes:
- **Promotion** is one transaction:
  1. check the SNAPSHOT as a release: layers 1-3 in promote mode
     (references R2, audience R5, no warnings left) and the gate;
  2. insert the release row with `released_at` NULL, copying content;
  3. insert its derived edges;
  4. set the SNAPSHOT's state to `promoted`;
  5. set `released_at` (from then on the edges are frozen);
  6. write the audit row.

  With `closure`, dependencies are promoted bottom-up in the same
  transaction.
- **SNAPSHOT update:**
  `UPDATE version SET …, rev = rev + 1 WHERE pk = ? AND rev = ?`. If no
  row changed, the base revision was stale: reject.
- **Purge** is one `BEGIN IMMEDIATE` transaction. It covers the release,
  **its promoted SNAPSHOT, and every other version and revision of the
  artifact that contains the leaked text**, and optionally of **every other
  artifact** containing it, since text gets copied between entries. The
  admin supplies the text, which is matched in memory and never stored or
  logged. Purge requests come only from the admin CLI, never through a
  shim, and the request body is excluded from request logging, error
  reports and panic traces. Releases among
  them are purged; SNAPSHOTs are deleted. For each release:
  1. set `status = 'purged'`, `content = NULL`, `summary = NULL`, `metadata = NULL`,
     `replaced_by = NULL` and the purge columns on both rows (the trigger
     allows exactly this);
  2. delete both rows' revisions, tags, derived edges, `search_text`
     rows and scan-allow rows;
  3. scrub content from audit details for that target;
  4. write the audit row.

  After commit:
  - `INSERT INTO search_fts(search_fts) VALUES('optimize')`;
  - `PRAGMA wal_checkpoint(TRUNCATE)`, **checking the result**. A busy
    result (readers still active) is retried with backoff until it
    completes, so purged frames don't linger in the `-wal` file;
  - an invalidation hint is sent on the server-sent-events stream that
    connected istando-mcp shims hold open (`GET /v1/events`). This is best
    effort; the 60-second cache TTL is the guarantee.
- **Purge matching** runs in SQL over content, summary, metadata, status
  reason, pre-yank reason and replacement, every revision, and tags, with
  the leaked text as written, as canonical JSON escapes it, and lowercased.
  The same needles clear audit details. A dry run returns a digest of the
  plan (purged, deleted, dependents); the confirm must carry it, so
  nothing written in between is applied unseen. Dependents include
  floating references whose resolution moves ("will resolve to X").
- **Group reassignment** works on a group that inherits its owner too
  (carving a subgroup out); assigning a new group under which entries
  already exist is refused in favor of it. Its report carries a digest the
  same way, and counts the R5 breaks already present.
- **Sharing:** a shared entry's floating references resolve among shared
  releases only, for every viewer including its owner, so it means one
  thing to everyone. Share closure follows derived edges (what resolve
  walks); an unshared manual target refuses the share.
- **Purge is refused** for a kind or relation version that any entry's
  `kind_version_pk` or edge still uses, and always for reserved kinds and
  relations (Go).
- **Re-resolving edges:** when an artifact or version is created,
  relocated or deleted, Go updates `object_pk` / `object_version_pk` for
  edges whose `object_coord` matches. `edge_dangling` finds the waiting
  ones.
- **Audience** is computed: `shared = 1` means shared. Otherwise the most
  specific `group_owner` row decides: a user owner means personal, a team
  owner means team.
- **Tests:** a table-driven suite covering:
  - every version-pattern row, plus ordering;
  - purge (allowed exactly once, cannot renumber, clears the promoted
    SNAPSHOT too);
  - edge freezing on insert, update and delete;
  - manual-relation limits;
  - stale-revision rejection;
  - users-only teams.

## 7. Validation

Every write passes four layers, in order. A failure rejects the write with
the layer, the rule and the field path.

| Layer | When | What | How |
|---|---|---|---|
| 1. Envelope | every write | coordinates, version format, tags, related items | `envelope.yaml` (JSON Schema) |
| 1b. Content syntax | every write | the body parses as its kind's `contentType`, strictly | Go parsers, below |
| 2. Kind shape | every write | the kind's required fields, types, formats, conditional requirements | the kind's `metadataSchema` (and `contentSchema` for structured bodies) |
| 3. References and rules | every write | things one entry can't check alone | Go rule functions, listed below |
| 4. Release gate | promotion only | completeness and quality | Go, per kind |

**SNAPSHOTs are complete in shape, not necessarily in fact.** Layers 1–2
always apply. In layer 3, a reference to something that doesn't exist yet
is a *warning* on a SNAPSHOT (so related things can be drafted in any
order) and an *error* at promotion.

### Layer 1b: content syntax

The body must parse as the kind's `contentType`. Parsers are strict: when
a format allows something ambiguous, we reject it.

**All content types**
- Valid UTF-8, no byte-order mark, no NUL bytes.
- Size: the kind's `maxBodyBytes` (rule R7). Nesting depth limit: 64.

**`application/json`** (kinds `json`, `schema`, `openapi`)
- RFC 8259 exactly: no comments, no trailing commas, no `NaN` or
  `Infinity`, no single quotes.
- **Duplicate object keys are rejected.** Go's `encoding/json` silently
  keeps the last duplicate, so we use a decoder that detects them.
- Exactly one JSON value: trailing data after it is rejected.
- Stored as given (so the content hash is stable). Canonical JSON (RFC
  8785) is used only for comparisons.

**`application/toml`** (kind `toml`)
- TOML 1.0 via a spec-compliant parser (`pelletier/go-toml/v2`, which
  passes the toml-test suite).
- Duplicate keys and redefined tables are rejected, as the spec requires.

**`application/yaml`** (kinds `yaml`, `openapi`, plus kind definitions and relations)
- YAML 1.2 (`go.yaml.in/yaml/v3`). Duplicate keys rejected.
- **No anchors or aliases**, which rules out "billion laughs" expansion and
  keeps entries plain. No custom tags.
- Must be a single document.

**`openapi` kind**
1. Parses as its recorded content type (JSON or YAML rules above). Stored
   in the format given. JSON is used only for comparisons.
2. The `openapi` field is `3.1.x` or `3.2.x`. 3.0 and Swagger 2.0 are
   rejected; convert them first. 3.1 is required because its schemas are
   JSON Schema 2020-12, the same dialect as the `schema` kind.
3. `metadata.openapiVersion` equals the body's `openapi` field. (The
   OpenAPI meta-schema check is deferred past beta.1.)
4. Every schema in it compiles. `$ref`s are local or to registry entries
   (`schema` or `openapi` coordinates), never remote, the same rule as the
   `schema` kind.
5. Lint (warnings on SNAPSHOT, errors at release): every operation has
   an `operationId`; no unused components.
6. No OpenAPI library in beta.1: the strict parsers above plus the same
   JSON Schema compiler as the `schema` kind.

**`yaml` kind with `schemaRef`:** parse (strict YAML), then validate the
parsed document against the referenced schema, like the `json` kind.

**`text/markdown`**
- No syntax to fail. If the body starts with `---` frontmatter, the
  frontmatter must parse as YAML under the rules above.

**`text/plain`** (kind `text`)
- The all-content-types rules only. Optional `language` (BCP 47).

**`text/csv`** (kind `csv`), strict:
- RFC 4180 quoting; comma delimiter only; CRLF or LF line ends, not mixed.
- A required header row; names unique and non-empty.
- Every row has the header's number of fields; nothing after one final
  newline. **No blank lines anywhere**; an empty single-column cell is
  written `""`.
- Optional `rowSchemaRef`: each row becomes an object keyed by the header
  and is validated against that schema (derives `validated-by`). Cells are
  strings; a cell converts only when the property's type asks for it, and
  only from one spelling each, never guessed:
  - integer: `-?(0|[1-9][0-9]*)`, fitting int64;
  - number: the JSON number grammar;
  - boolean: lower-case `true` / `false` only;
  - null: the empty cell, only when the type includes `null`.
  Anything else is rejected.
- Warning (not an error): a cell starting with `=`, `+`, `@`, tab, CR, or
  `-` followed by a non-digit "may be read as a formula" by spreadsheets.

| CSV case | Result |
|---|---|
| unquoted field containing `"` | reject |
| bare CR | reject |
| ragged row | reject |
| duplicate header name | reject |
| empty header name | reject |
| semicolon-delimited file | parsed as one column; the header check decides |
| byte-order mark | reject (all content types) |
| a row failing `rowSchemaRef` | reject, naming row and field |

**`schema` kind: JSON Schema 2020-12 only**
1. Parses as JSON (rules above).
2. `$schema` is `https://json-schema.org/draft/2020-12/schema`, or absent
   (in which case 2020-12 is assumed, **not** written in: bodies are
   stored as given and the MAC covers them). Other drafts are
   rejected.
3. Validates against the 2020-12 meta-schema.
4. **Compiles** (`santhosh-tekuri/jsonschema/v6`). That catches bad
   regexes in `pattern`, unresolvable `$ref`s and similar problems that
   the meta-schema alone does not.
5. **`$ref` targets are local (`#/…`) or registry schemas only.**
   - Registry refs use the `reg:` scheme: `reg:finance:quote-record:1.0.0`.
     With the prefix, a coordinate can never be read as a URI with its
     own scheme. URI-scheme names are also reserved as groupIds (SPEC
     section 3).
   - No `http(s)`, `file` or other refs: the registry never fetches from
     the network during validation.
   - A RELEASE schema's refs must be RELEASEs (rule R2).
   - Metadata fields (such as `schemaRef`) keep plain coordinates; only
     JSON Schema `$ref` needs the prefix.
6. **Patterns must be RE2-compatible** (Go's regex engine): no lookahead,
   lookbehind or backreferences. A schema using them is rejected at
   compile time with the offending pattern's path. Anything needing them
   becomes a Go rule instead.
7. `format` is treated as an assertion for the formats we use
   (`uri`, `date`, `date-time`, `email`, `uuid`).

**`json` kind with `schemaRef`:** parse (above), then validate against
the referenced schema. Without `schemaRef`, only the parse check applies.

**Test cases** (must be in the Go table tests):

| Input | Expected |
|---|---|
| `{"a":1,"a":2}` | reject: duplicate key |
| `{"a":1,}` | reject: trailing comma |
| `{"a":NaN}` | reject |
| `{"a":1} {"b":2}` | reject: trailing data |
| `// c\n{"a":1}` | reject: comment |
| `"\ud800"` (lone surrogate) | reject |
| TOML `a = 1` / `a = 2` | reject: duplicate key |
| TOML `[t]` twice | reject: table redefined |
| YAML with `&x` / `*x` | reject: anchors and aliases |
| YAML `a: 1` / `a: 2` | reject: duplicate key |
| schema with `"$schema": ".../draft-07/schema#"` | reject: draft |
| schema with `"pattern": "("` | reject: invalid regex |
| schema with `"$ref": "https://example.com/s.json"` | reject: remote ref |
| schema with `"$ref": "reg:finance:quote-record:1.0.0"` (exists) | accept |
| schema with `"$ref": "finance:quote-record:1.0.0"` (no `reg:`) | reject: unprefixed coordinate |
| openapi with `openapi: 3.0.3` | reject: convert to 3.1 |
| openapi with `swagger: "2.0"` | reject |
| openapi 3.1 YAML with a duplicate path key | reject: duplicate key |

### Layer 3 rules

| Id | Kind | Rule |
|---|---|---|
| R1 | all | Every reference field the kind declares resolves to an existing entry, of the kind the field expects (`modelRef` → `model`, `schemaRef` → `schema`, …). |
| R2 | all | A RELEASE references only RELEASEs (version refs), and artifact refs must have at least one active RELEASE. |
| R3 | all | Every stored field passes the secret and PAN scanners (below). |
| R4 | all | Edges obey their relation: allowed subject/object kinds, scope, cycles. Derived edges are regenerated from the kind's reference fields on every write, so they always match the fields. |
| R5 | all | References are visible to the entry's audience: team entries reference team or shared entries; shared entries reference shared entries only. |
| R6 | all | The writer owns the groupId (user, or member of the owning team; an agent has its user's role, narrowed by any `write:<group>` grants). System groups (`registry.*`) are written by admins in person. Promotion needs the kind's `minRole` in the owning group, and **an agent never promotes on its own** (SPEC sections 6, 7): for kinds with `agentsMayPromote: true` its promote returns "needs user" (confirmers and `istando promote <coord> --rev N --mac M`), after checking the promotion would pass; for `agentsMayPromote: false` it is refused and a person starts it. A person's promote names the revision and MAC they reviewed. Deprecate, yank and unyank need the same role; agents may do them directly only on kinds with `agentsMayPromote: true`. Tags may change on any unpurged version except a promoted SNAPSHOT, with the write role; on a release they steer which version consumers get, so an agent changes a release's tags only on kinds with `agentsMayPromote: true`. On a SNAPSHOT a tag change is a new revision, so a person's bound promote covers the tags. Manual edges (relate/unrelate) hang off an artifact (`g:a`), never point at it, and need the write role on the subject's group; a `supersedes` edge also needs what deprecating its object needs (the object kind's `minRole` in the object's group, and for an agent `agentsMayPromote: true`), since it tells agents to prefer the subject. An agent's `write:` narrowing limits every change it makes, status and tag changes included. A yank keeps the replacement, and un-yank restores the status and reason the yank replaced. A deprecation's replacement must be a release visible to the entry's audience (R5). R5 also covers related items. SNAPSHOT delete needs the group's maintainer; an agent gets "needs user". |
| R7 | all | Body within the kind's `maxBodyBytes`; metadata ≤ 16 KiB; summary ≤ 500 characters; ≤ 32 tags. |
| A2 | agent, task | Every tool reference `groupId:artifactId:N.x#tool` resolves to a `service` release in that major that lists the tool. A task's tools are a subset of its agent's (when both are set). |
| A3 | agent | Exactly one system prompt: a non-empty body or `promptRef`, not both. |
| S1 | service | `transport.uri` uses `https` unless its host is in the deployment's `plainHttpHosts` setting (for example loopback and VM bridge addresses). |
| S2 | service | `egress` is within the allow-list of its `runsOn` environment (once `environment` exists). |
| D1 | dataset | `accessVia` is a `service`. |
| D2 | dataset | Two datasets cannot share the same `uri` prefix. |
| G1 | git | `uri` is `https://` or `ssh://` (or `git@host:path`) with **no credentials**: no userinfo password or token, **no query string, no fragment**. `path` is relative with no `..` segment. A RELEASE pins `commit` to a full 40-hex SHA (64-hex for SHA-256 repositories); a SNAPSHOT may name a branch. Private repositories use `credentialRef` (`secret://…`). Istando never clones; consumers check out by SHA and refuse if it's missing. |
| P1 | prompt | Every `{{var}}` in the body is declared; every required variable appears. |
| K1 | kind | A kind's name is unique across `registry.kind` and `registry.kind.added`. `registry.kind` accepts only kinds Istando has a built-in definition for; added kinds declare no Go rules. |
| T1 | toml | Written only by a `system` principal granted the generator role; people and agents are refused. |
| W1 | workflow | `steps[].after` forms a DAG over existing step ids. `when` and `input` are valid **CEL** expressions that reference only earlier steps' outputs (`steps.<id>.output…`) and workflow inputs (`input…`). CEL is non-Turing-complete, side-effect free, and has a Go implementation (`cel-go`). |

### Layer 4: release gate

| Kind | Must hold to promote |
|---|---|
| all | `summary` present; no layer 3 warnings left; promoter allowed per kind (R6) |
| agent, task, workflow | every referenced entry is a RELEASE |
| service | the live service answers, and its tool list matches `tools`. Checked only when a user promotes, and only to hosts in the deployment's allow-list (no server-side request forgery). |
| schema | backward compatible with the previous release of the same major (if `compatibility: backward`) |
| model | the engine reports the model as available (local) or the endpoint answers (cloud). Same allow-list rule. |

### Scanners (rule R3)

- **Scope:** every stored text field:
  - content;
  - summary, tags, metadata;
  - revision content;
  - relocation notes;
  - status reasons (including purge reasons);
  - audit details.

  On a rule change, a rescan job re-checks everything and reports hits to
  admins.
- **Credentials:**
  - known key prefixes (`sk-`, `AKIA`, `ghp_`, `xox`, …);
  - PEM private-key blocks (including PGP `PRIVATE KEY BLOCK`);
  - JWTs;
  - `password=`-style assignments;
  - `secret.url`: a password in URL userinfo (`scheme://user:pass@`),
    placeholders skipped;
  - `secret.hex`: pure-hex tokens of 32+ characters with entropy ≥ 3.5,
    unless a digest or commit label comes just before (`sha*`, `md5`,
    `digest`, `checksum`, `commit`, `hash`, `rev`);
  - high-entropy strings (≥ 32 characters, Shannon entropy ≥ 4.0, and
    mixing letters and digits, so long kebab-case names don't trip it).
- **Exempt from the entropy rule:**
  - values of declared hash fields (`content_mac`, `span_mac`, git `commit`)
    and of digest-named fields (`sha1`, `sha256`, `sha384`, `sha512`,
    `digest`, `checksum`, `integrity`, `hash`, `*_mac`);
  - canonical UUIDs;
  - JSON Schema `pattern` values;
  - `secret://` references.
- **PANs:** 13–19 digit runs, with optional single spaces, dashes or dots
  between groups (4-digit groups, or the 4-6-5 / 4-6-4 grouping), that pass the Luhn check **and** start with a known
  card prefix (2, 3, 4, 5, 6).
  - Not flagged: digit runs that are part of longer digit runs, and
    13-digit values inside a field named like a timestamp (`…At`,
    `…_ms`, `epoch…`).
  - An epoch-millisecond timestamp (13 digits, currently starting with
    `17` or `18`) is never flagged on its own.
- **A hit rejects the write** with the rule, the field path and the
  character offset, **never the value**. Nothing is logged with the value.
- **Allow markers:** an admin can approve a false positive. The marker
  stores an HMAC of the flagged span, not the span, and the id of the key
  that made it (`scan_allow`). A hit matches a marker when its span MAC,
  computed with the marker's `mac_key_id`, is equal. A marker whose key has
  been retired from the keyring no longer matches; an admin approves the
  span again.

## 8. Open questions

- Whether `eval` results gate promotion (once `eval` exists).
