# Istando: Spec

**Istando** (Quenya-style, "one who knows": the master keeper of
knowledge; working name was HTG, "how-to guide") is a standalone,
purpose-built registry for AI agents. It serves any agent runtime; none
owns it.

This is the specification for beta.1 ("SPEC" in citations). Search,
schema and validation details are in [design-notes.md](design-notes.md)
("DESIGN").

## 1. Purpose and scope

A purpose-built database that lets AI agents **quickly find and assemble
existing building blocks** to solve complex problems, instead of
re-inventing them every time. Every design choice is judged by whether it
makes finding, trusting and combining blocks faster for an agent.

**Istando is a well-organized how-to guide, not a guard.** It enforces only
what it does itself:
- what it accepts: validation, size limits, and rejecting writes that
  match known secret and card-number patterns;
- what it stores: versioning and immutability;
- what it returns, and to whom: ownership and audience.

It does not claim to control what consumers do with an entry.

**Dependencies point toward Istando, never from the things it documents.**
Systems and their data exist without Istando. `dataset` and `schema` entries
are documentation of data owned elsewhere: the owning system enforces its
own schemas and never needs Istando to read or write its data. **Keeping that
documentation correct is Istando's responsibility.** Entries are published
from the owning system's source (`sourceRef` to a `git` entry) rather
than hand-written, and a publishing step regenerates them when the source
changes. Controls
are kept proportionate to that, and **no control may imply more than it
delivers** (section 12).

## 2. Storage and time

- **SQLite only.** Content and metadata live in one database file.
- Versioning (section 4) replaces git history. A revision table keeps
  every SNAPSHOT edit.
- **Backup:** SQLite online backup, or Litestream to object storage.
  Purged content (section 8) survives in older backups until they age
  out.
- **Editing by hand:** `istando edit <coord>` opens the content in `$EDITOR`
  and writes it back through validation. Import and export to files are
  for bulk work, not a source of truth.
- **Time:**
  - Every stored timestamp is **UTC**, ISO-8601 with `Z`. Clients convert
    to local time only for display.
  - **Schedules are not timestamps.** They are wall-clock rules, so a
    schedule carries a **required IANA timezone**. Run times are computed
    from it and stored in UTC.

## 3. Entries, kinds and coordinates

**Coordinates (Maven model)**
- An artifact is `groupId:artifactId`; a version is
  `groupId:artifactId:version`, for example `finance:stocks-watch:1.0.0`.
- `groupId` is a dotted namespace (`finance`, `finance.research`).
  **groupIds are owned** (section 7).
- `artifactId` is a human name, unique within its group across all
  kinds, so a coordinate is unambiguous without the kind.
- **Reserved groupIds:**
  - `registry` and `registry.*` (system: kinds, relations);
  - `user.*` (personal namespaces);
  - URI-scheme names: `http`, `https`, `file`, `data`, `urn`, `reg`,
    `secret`, `s3`, `mailto`, `ftp`, `ws`, `wss`, `git`, `ssh`.
- **Renames** use Maven-style relocation: the old coordinate forwards to
  the new one.

**Kinds**
- Every entry has a `kind`, fixed for the artifact's life, stored as a
  full coordinate (`registry.kind:task`).
- **A kind is itself an entry** (kind `kind`). It defines:
  - the body's content type(s), and the body **size limit**;
  - JSON Schemas for metadata and structured bodies;
  - **reference fields**: which metadata fields point at other entries,
    and the relation each derives (section 5);
  - **searchable fields**;
  - whether **agents may promote** it (section 7).
- A new SNAPSHOT pins the newest active RELEASE of its kind.
- **Built-in kinds** ship with Istando, in `registry.kind`, and may have Go
  rules:
  - `kind`, `relation`;
  - `agent`, `skill`, `task`, `workflow`, `prompt`, `policy`;
  - `schema`, `json`, `yaml`, `toml`, `openapi`, `text`, `csv`;
  - `model`, `service`, `dataset`, `git`.
- **Added kinds** are created by an admin, as ordinary entries in
  `registry.kind.added`. They are declarative only (content type, schemas,
  reference fields, searchable fields, size limit, promotion), never Go
  rules. Users and agents cannot create kinds. The server refuses any
  `registry.kind` entry it has no built-in definition for.
- **Kind names are unique across both groups**, and the short name (`skill`,
  `my-app-policy`) works everywhere a kind is named. The stored `kind` is
  always the full coordinate.
- `csv` is strict (RFC 4180, header row, equal field counts, optional
  `rowSchemaRef` per row) and meant for **small reference tables only**:
  Istando documents data, it doesn't hold it.

  Candidates: `eval`, `environment`, `event`.

**Code lives in git.** The `git` kind points to it:
- repository URI;
- commit;
- path;
- language;
- entrypoint;
- input and output schemas;
- optionally, a `credentialRef` (`secret://…`): which secret a consumer
  should use to fetch a private repository.

Rules:
- A RELEASE `git` entry must pin a **full commit SHA**: branches and tags
  move.
- Istando never clones, builds or runs code, so it **cannot check that the
  commit exists** or that the repository is still the same one. **The
  SHA delivers integrity only when consumers check out by SHA and refuse
  if it's missing.** Consumers must do that.
- **No credentials in URIs:** userinfo (`user:token@`), query strings
  and fragments are rejected. Private repositories use `credentialRef`.
  The consumer resolves it from its own secrets manager (for example OpenBao)
  when it fetches. Istando only ever holds the reference.
- `path` is relative and cannot contain `..`, so joining it to a checkout
  can't escape the checkout.

**Size limits** (per kind, `maxBodyBytes`):

| Kinds | Body limit |
|---|---|
| `agent`, `skill`, `task`, `workflow`, `prompt`, `policy` | 64 KiB (~16k tokens; larger instructions should be split) |
| `schema`, `json`, `yaml`, `toml`, `text`, `csv`, `kind`, `relation` | 128 KiB |
| `openapi` | 512 KiB |
| `model`, `service`, `dataset`, `git` | 16 KiB |

Further limits:
- metadata: 16 KiB for any kind;
- `summary`: 500 characters;
- tags: at most 32 per version, 64 characters each.

## 4. Lifecycle: SNAPSHOT and RELEASE

- Versions are strict semver, `MAJOR.MINOR.PATCH[-SNAPSHOT]`, compared
  numerically (design-notes.md section 1).
- **SNAPSHOT is mutable.** Each edit is a revision. Every update states
  the revision it was based on, and a stale base is rejected.
- **RELEASE is immutable.** The only exception is an admin purge (section
  8).
- **Promotion:** `X.Y.Z` exists only by promoting `X.Y.Z-SNAPSHOT`. A
  version number is never reused, not even after a purge.
- **Promotion order.** A RELEASE references only RELEASEs, so
  dependencies are released first.
  - **`promote` with `closure: true`** releases a SNAPSHOT together with
    its SNAPSHOT dependencies, bottom-up, rewriting `-SNAPSHOT`
    references.
  - **Closure stops at ownership:** it includes only groups the caller
    may promote in. If anything needed is outside them, the whole
    operation fails and lists those entries and their owners.
- **References, pinned or floating:**
  - **Pinned** (`versionRef`, exact version): model, agent, prompt,
    skills, schemas, workflow steps, git source. A released entry
    resolves to exactly these versions.
  - **Floating within a major** (`floatingRef`, written
    `groupId:artifactId:N.x`): policies, services and tools, dataset
    access. They resolve to the newest usable RELEASE **within that
    major version**, so an incompatible change requires a major bump and
    an explicit update by the referrer.
  - **"Usable"** means `active` or `deprecated` (with a warning), never
    `yanked` or `purged`. If the newest release in the major is yanked,
    resolution falls back to the next newest, and reports it.
  - **`resolve` returns the exact version each floating reference
    resolved to**, so consumers can log what actually ran.
  - **One artifact gets one version in a resolution.** A floating
    reference is satisfied by a usable release already chosen in its
    major, and a version pinned elsewhere in the closure is preferred over
    the newest release when it is in that major. A conflict is two pins
    that differ, or a pin outside a floating reference's major.
  - **Service checks:** when a task pins schemas but uses a floating
    service, `resolve` checks that the resolved service's tool schemas
    still match. **"Match"** means the same schema artifact and major
    version, with the service's version equal to the task's or newer and
    declared `compatibility: backward` (which the release gate checks).
    Anything else fails clearly. Compatible minor schema changes
    therefore don't force a major bump.
  - **Honest limit:** pinning a `model` entry pins the registry's
    description, not the model weights; engine tags can move. The same
    goes for services: the entry describes an endpoint, it doesn't pin
    the code running there (the `git` link says which code it should be).
- **Status** (metadata, separate from content). **Changing status follows
  the promotion rule:** only someone who may promote a kind may deprecate,
  yank or un-yank it (section 7). Otherwise an agent could change what
  released entries do, for example by yanking the newest policy so
  everyone falls back to an older one.
  - `active`;
  - `deprecated`: has a reason and a replacement; still usable, with a
    warning;
  - `yanked`:
    - hidden from wildcards, `latest` and floating resolution;
    - an exact lookup returns it, with a loud status;
    - resolving a release pinned to it fails unless `allowYanked`;
  - `purged`: a tombstone (section 8).

## 5. Relationships

- Typed edges `subject --relation--> object`. **Relations are entries**
  (kind `relation`). Each defines:
  - its inverse;
  - the subject and object kinds it allows;
  - cycles;
  - its scope.
- **Derived edges** come from reference fields, and they are the only
  edges that matter for dependencies. When an entry is written, Istando turns
  each reference field into an edge, using the relation the kind
  declares. For example:
  - `steps[2].ref` becomes `has-part`;
  - `output.schemaRef` becomes `produces`;
  - `tools[0]` becomes `uses` (to the service).

  Details:
  - **The field is the single source of truth.** Derived edges are
    read-only and change only with the content.
  - Each edge records the **concrete field path** (`steps[2].ref`), so
    the same task used in two steps gives two edges.
  - **The target is stored as its coordinate text.** The database row it
    resolves to is filled in when the target exists, and recomputed when
    a target is created, deleted or relocated. A SNAPSHOT can therefore
    reference something not yet written (a warning), and deleting a
    referenced SNAPSHOT leaves a visible dangling reference rather than
    failing or silently changing meaning.
  - A pinned reference gives an edge with a pinned object. A floating
    reference gives an edge whose **subject is the specific version** and
    whose **object is the artifact**, resolved within its major at read
    time.
- **Manual edges** are allowed only for `related-to`, `supersedes` and
  `governed-by`. They are artifact-scoped, editable at any time, and
  logged.
  - A `supersedes` edge tells agents to prefer its subject. So adding or
    removing one **whose object is an executable kind** follows that
    kind's promotion rule.
  - **They never affect `resolve`, promotion checks or the release
    gate,** which walk derived edges only. Released behavior can't be
    changed by adding a hand edge.
- **Starting relations:**
  - `uses` / `used-by`;
  - `requires` / `required-by`;
  - `has-part` / `part-of`;
  - `validated-by` / `validates`;
  - `produces` / `produced-by`;
  - `consumes` / `consumed-by`;
  - `prompted-by` / `prompts`;
  - `governed-by` / `governs`;
  - `describes` / `described-by`;
  - `generated-from` / `generates`;
  - `implemented-by` / `implements` (service → git);
  - `supersedes` / `superseded-by`;
  - `related-to`.
- **Retrieval brings context with it.** `get` returns the entry plus
  its one-hop neighborhood (coordinate, kind, version, summary, tags,
  status), limited to what the caller can see. A `depth` parameter
  widens it.
- **`resolve`** computes the transitive closure over derived
  dependency edges, with exact versions. A version conflict is an error
  that reports both paths. Floating references are reported with the
  version they resolved to.
- **Composition queries:** "what produces X?", "what consumes X?" and
  "what uses service S?" walk derived edges. Tools are references (`uses`
  edges to services), so a service's dependents are always visible.

## 6. Identity and authentication

**Principals**
- **user:** a person.
- **agent:** an **extension of one user**. Agent and
  user are tied together:
  - every agent belongs to exactly one user, fixed at creation; it can't
    be moved to another user, and there are no agents of agents;
  - by default it can do what its user can, on its user's behalf, and
    sees exactly what its user sees;
  - what it writes is its user's work: personal entries land in the
    user's space, and the audit records both the agent and the user;
  - disabling or removing the user disables all of their agents.
  Its own token exists only so Istando can tell *which* extension acted, and
  apply the few agent limits below.
- **system:** a service account, such as a generator, with an explicit
  list of grants.

Usernames match `^[a-z][a-z0-9-]*$` (no dots), so `user.<name>`
namespaces never nest inside each other.

**Authentication** establishes the principal. A request never declares
who it is.
- **Local stdio or socket sessions are agent sessions.** The MCP
  configuration names the agent principal (with its token). An agent
  launching the server can never be taken for the user.
- **HTTP:** a bearer token per principal.
  - Issued by an admin (`istando token issue`), stored only as hashes, can
    expire and be revoked.
  - Agent tokens are bound to the user they act for.
- **User sessions** are the `istando` CLI or UI, signed in with the user's own
  token.

**Delegation:** an agent's effective permissions are **its user's
permissions**. A user may optionally narrow one agent (for example, an
email agent that may only write in one group); narrowing can never add
anything the user doesn't have. Grants proper are for `system`
principals.

**What an agent may not do on its own.** An agent may do anything its
user can in Istando except destructive commands, commands that spend
money, and commands meant to circumvent normal behavior. These need an
**explicit request from the user**. The agent gets the "needs user" result (below), not a
flat denial:
1. **True deletes:** SNAPSHOT delete and purge. Yank, deprecate and
   unyank are reversible, so agents may do them.
2. **Spending funds:** anything that costs money. Nothing in beta.1 does;
   any future command that does falls here automatically.
3. **Circumventing normal behavior:** overriding validation, force flags,
   skipping review, bootstrap or other required steps.
4. **Promotion** (SNAPSHOT to RELEASE), for **every** kind. A kind's `agentsMayPromote` can only add a restriction
   (section 7); it never skips the user request.

**What this protects, honestly:**
- Role checks and audience filtering apply to every call.
- **Agents never promote on their own** (rule 4 above), and cannot change
  the status of kinds that agents execute or follow (section 7).
- **When an agent can't act, it gets something useful back:** a
  structured "needs user" result. The result names:
  - the maintainers;
  - the exact command, `istando promote <coord> --rev N --mac <content mac>`.

  The command fails if the SNAPSHOT changed since, so the user promotes
  exactly what the agent wrote and they reviewed.
- This is a **guardrail against mistakes and casual misuse, not a
  security boundary.** It ends at:
  - **the database file:** anyone who can open the file is effectively an
    admin, beyond roles, audience and audit. Only `istando-server` opens it
    (section 11). Agents must never have file access to it. When agents run in a
    sandbox runtime and the database lives on the host outside every
    sandbox, that *is* a real boundary;
  - **user credentials:** an agent that can read its user's token can act
    as the user. Keep agent and user tokens apart.
- Every action is **audited** with the authenticated principal and, for
  agents, the user they acted for.

## 7. Ownership, teams, audience and roles

**Ownership**
- Every groupId is owned by a **user** or a **team**.
- Each user automatically owns `user.<username>` and the groups beneath
  it.
- Admins create other groupIds and assign them.
- Only owners (or the owning team's members) can create entries in a
  group.
- **Reassigning a group** is an admin action. It first runs the audience
  rule (R5) over every affected entry and shows what would change or
  break, then requires confirmation. Assigning a group that already has
  entries under it is a reassignment and gets the same report.
- **Confirmations are bound to what was shown.** Reassignment and purge
  confirm against a digest of the dry-run plan; if anything changed in
  between, the confirmation is refused and the plan shown again. The CLI
  has no `--yes` for either: a person confirms at the terminal.

**Roles**
- **admin** (system-wide):
  - users, teams, tokens and groupIds;
  - sharing with all users;
  - reassigning groups;
  - purge.
- **maintainer** (per team): promote the team's entries; manage members.
- **member** (per team): create and edit SNAPSHOTs.
- A user is the maintainer of their own personal groups.

**Audience: who can see an entry**

| Audience | Who sees it | Lifecycle | How it gets there |
|---|---|---|---|
| **personal** | its owner, and agents acting for them | SNAPSHOT or RELEASE | the default in a user-owned group |
| **team** | the owning team's members, and their agents | SNAPSHOT or RELEASE | the default in a team-owned group; teams can work on SNAPSHOTs together |
| **shared** | all users | **RELEASE only** | an admin shares a RELEASE |

- **References must be visible to the entry's audience** (rule R5). A team
  entry references team or shared entries; a shared entry references
  shared entries only. Sharing with `closure` shares the dependencies too,
  within the admin's authority.
  - Closure follows **derived edges only** (the ones `resolve` walks). A
    manual edge to an unshared entry refuses the share, so a share never
    reaches further than its dependencies.
  - **A shared entry means one thing to everyone.** Its floating
    references resolve among shared releases only, for every viewer,
    the owner included. An unshared release never changes what a shared
    entry resolves to.
- **Invisible means nonexistent.** An entry the caller can't see behaves
  as if it doesn't exist:
  - `get` returns "not found", never "forbidden";
  - related counts and neighborhoods count only visible edges;
  - warnings never name invisible coordinates.
- **Authoring rule** (this replaces the removed sensitivity field):
  **anything visible to an agent may be sent to its model provider.**
  Most agents use cloud models. Keep internal topology (hosts, addresses,
  bucket names, egress lists) out of team and shared entries, or keep
  those entries personal and use them only with local-model agents.

**Who may promote**

**An agent never promotes on its own:** for every kind, an agent's promote
returns "needs user", bound to the revision and MAC (section 6). The last
column says whether an agent may even prepare that request.

| Kinds | Who confirms | Agent may request |
|---|---|---|
| `kind`, `relation`, `agent`, `skill`, `task`, `workflow`, `prompt`, `policy`, `service`, `model`, `git` (agents **execute or follow** these, or they point at code) | maintainer of the owning group | **no** |
| `schema`, `json`, `yaml`, `toml`, `openapi`, `text`, `csv`, `dataset` (data and descriptions) | member | yes |
| added kinds (`registry.kind.added`) | an admin creates and promotes the kind itself; its entries follow the kind's own `promotion` | per the kind |
| generated files: any entry whose metadata names a `generator` (today, generated `toml`) | a system principal with the `generate:<kind>` grant, which alone also writes it (rule T1) | (system only) |

- **Bootstrap:** a release must pin a released kind, and the seed loads
  kinds as SNAPSHOTs. A one-time, idempotent `istando bootstrap` (admin)
  releases the built-in kinds and relations: `registry.kind:kind` first
  (self-pinned), then the other kinds, then the relations. A promote that
  hits an unreleased kind fails, pointing at bootstrap. Kinds are never
  released as a side effect of someone else's promote. Bootstrap also
  releases new versions of built-in kinds that the seed adds, and
  re-indexes those kinds' entries for text search.
- **get re-checks a SNAPSHOT.** It returns `problems`: what fails or
  warns if the SNAPSHOT were written now, so a schema that appeared or
  changed after the write shows up before promotion refuses it.
  `resolve` warns for each SNAPSHOT dependency, since it can still change.
- **Consumers should run only RELEASEs** of executable kinds.
- **Search returns the current versions by default:** each artifact's
  newest release, plus its newest SNAPSHOT only when that is newer.
  That is the consumer's choice: the RELEASE is stable, the SNAPSHOT is
  the latest and can still change. `all` returns every version that is
  not yanked or purged; it is for the people and coding agents who edit
  the registry, not for choosing what to use. `get` on
  `g:a` or a floating version resolves to RELEASEs only.
- **Every entry is returned with provenance:** author, promoter, release
  date.

## 8. Deleting things

- **SNAPSHOTs** can be deleted by their group's maintainer (or owner, for
  personal groups). The registry shows the dependents first, and their
  references become visible dangling references. Revisions go with the
  SNAPSHOT; the audit row remains.
- **RELEASEs are never deleted, only purged,** by an **admin**, with a
  required reason.
  - **The reason is scanned too.** "Contained key AKIA…" would otherwise
    become a new leak that survives in the tombstone.
  - **Later versions usually carry the same leak:** 1.2.1-SNAPSHOT is
    normally started from 1.2.0, and the scanner already missed it once.
    So purge takes the **leaked text itself**, which is held in memory
    only and never stored or logged. It finds **every version and
    revision of the artifact that contains it**, and purges (releases) or
    deletes (SNAPSHOTs) all of them in the same transaction. At minimum,
    purge offers "this version and all later ones".
  - **Text gets copied between entries**, so purge can also search
    **every artifact** for the leaked text.
  - **The purge request is the most sensitive request Istando handles:**
    - it is accepted only from the admin CLI, never through an MCP shim;
    - its body is excluded from request logs, error reports and panic
      traces.
  - **Before confirming,** purge shows every affected version and
    everything that depends on them; the confirmation is bound to that
    plan (section 7).
  - **Removed:**
    - the release's content and summary;
    - **the promoted SNAPSHOT it came from, with all its revisions**;
    - tags, derived edges and search-index rows of both;
    - any content echoed in audit details.
  - **Kept, as a tombstone:** the coordinate, a **keyed hash** (HMAC) of
    the content with the key's id, who purged it, when and why.
    - The hash is keyed, so known parts of a leaked text can't be
      guessed offline.
    - Dependents fail with "purged on … by …".
    - The version number can never be reused.
  - **The bytes really go:**
    - `istando-server` sets `secure_delete` on **every connection it opens**;
      the setting is not stored in the file.
    - A purge ends with a full-text-index optimize and a write-ahead-log
      checkpoint. A checkpoint can come back "busy" while readers are
      active, so the server checks the result and retries until it
      completes.
    - Older backups still hold the content until they age out.
    - Caches drop it (section 11).
  - **The HMAC key** lives in the deployment's secrets manager, never in
    the database file or its backups.
    - Each stored MAC records its key id. After a key rotation, old MACs
      stay valid under their old key id, and new writes use the new key.
    - MACs from different keys are never compared.
    - **Old keys are kept, verify-only,** as long as any MAC uses them.
      That includes tombstones, which can't be re-MACed because their
      content is gone.
    - If an old key leaks, offline guessing becomes possible again for
      that key's tombstones. Treat it like any leaked secret.
  - **Kinds and relations** that other entries are validated against
    cannot be purged while in use. Reserved ones never can.
- **Scanner re-runs:** when scanner rules change, a rescan job checks
  every stored field and reports hits to admins.

## 9. Search

Details in design-notes.md sections 2–5.
- **Level 1:** groupId (exact or subtree), artifactId (exact or glob),
  kind, version pattern (`1.2.3`, `1.2.x`, `1.x`), status, audience.
- **Level 2:** tags. They apply to each artifact's current versions by
  default (the newest active RELEASE and a newer SNAPSHOT), or every
  version with `all`; `latestMatching` is an option.
- **Level 3: text.** FTS5 over coordinates, `summary` and each kind's
  searchable fields (descriptions, tool descriptions, capabilities).
  **Phase 2:** local-model embeddings of the same text.
- **Ranking signals** (phase 2): usage counts, success rates and last use,
  reported by consumers; `eval` results.

## 10. Security rules

- **No secrets and no PCI data: a rule for authors.** Entries refer to
  secrets only by reference (`secret://…`).
- **What Istando does about it:** it rejects writes that match known secret
  and card-number patterns. These are heuristics, so they can't catch
  everything.
  - Every stored field is scanned on write, including purge reasons
    (DESIGN section 7).
  - A hit is rejected with the field path and offset, never the value.
  - An admin can approve a confirmed false positive.
  - **Anything that gets past the scanner is removed with purge.**
- **Istando never fetches arbitrary URLs.** No remote `$ref`s, no git clones.
  Release-gate live checks run only during promotion by a user, and only
  to hosts on the deployment's allow-list. They are **point-in-time**: a
  release records "answered at promotion", not "works".
- Plain-`http` hosts allowed for services are deployment configuration.
- **Registry content is instructions** for the agents that follow it.
  Mitigations:
  - agents cannot promote executable kinds;
  - RELEASE-only by default;
  - provenance on every entry;
  - audit.

## 11. Architecture and access

```
agent ── stdio ──► istando-mcp (thin shim, per session) ──┐
                                                          ├── HTTPS/REST ──► istando-server ──► SQLite file
person ── istando CLI / UI ───────────────────────────────┘                  (sole owner)
```

**istando-server** (Go, REST):
- **The only process that opens the database file.** It runs on the
  host, outside any sandbox agents run in, and agents have no file access.
- It holds the HMAC key (fetched from the secrets manager at start) and
  the deployment configuration (plain-http hosts, the live-check
  allow-list).
- It sets `secure_delete` on every connection.
- **It runs every check-then-write invariant in a `BEGIN IMMEDIATE`
  transaction**: promotion and closure, edge re-resolution, the R5
  pre-check, refusing to purge kinds in use. One writer at a time, so no
  races.
- It authenticates every request by bearer token (section 6).
- The REST API mirrors the MCP tools one to one.

**istando-mcp** (Go, thin):
- An MCP server over stdio, one per agent session.
- It holds that session's **agent token**, translates MCP calls to REST,
  and has no database access.
- **Optional in-memory cache.** Never on disk, because purged content
  must not linger. Two rules:
  - **RELEASE content** is immutable, so it can be cached by coordinate
    and content MAC, but only for the token that fetched it (visibility
    can change through sharing or group reassignment). Entries expire
    after **60 seconds** without revalidation. Revalidation is a cheap
    conditional request: status and MAC, no body.
  - **Everything else** (status, tags, neighborhoods, search results,
    SNAPSHOTs): very short or no caching (≤ 10 seconds).
  - **Purged or yanked** content is therefore gone from every cache
    within 60 seconds.
  - **Invalidation hints:** each shim holds a server-sent-events stream
    (`GET /v1/events`) to istando-server. Purge, yank and status changes send
    hints on it, so caches usually drop entries at once. Best effort; the
    TTL is the guarantee.

**Reaching istando-server from inside a sandbox** (for example a VM-based
sandbox runtime such as Discobox):
- The sandbox's proxy routes by the `Host` header, and strict clients
  refuse plain HTTP to non-loopback addresses.
- So:
  - istando-server serves **TLS** on the address the sandboxes use (for a
    VM runtime, the bridge address);
  - its certificate is **pinned in each sandbox** (Discobox:
    `discobox trust`);
  - the shim connects with that name, so the `Host` header matches.

**Listeners.** istando-server serves on an explicit list of `IP:port`
addresses, each named in its configuration (`-listen`, repeatable):
- **loopback**, plain HTTP allowed;
- optionally **the sandbox bridge address**, for agents in sandboxes;
- optionally **a private overlay network address** (such as Tailscale or
  WireGuard), so other machines of the same owner can use it.

Every non-loopback listener is **TLS only**. There is no wildcard bind:
`0.0.0.0`, `::`, a missing host and hostnames are refused. A LAN
address is never configured: the server can't tell a LAN address from a
bridge, so this is a deployment rule. Clients pin the
server's certificate (`-ca-file`).

Threat model for the overlay: the overlay network's own access rules
limit which devices can reach the port, and Istando's bearer tokens
still decide what each caller may do.

**MCP tools** (the same operations over REST). Tool names carry no
prefix: clients already namespace by server name (Claude Code shows
`mcp__istando__search`), and dots are not portable in tool names.
- `search`, `get`, `resolve`, `list_kinds`.
- `get_index`: coordinate, name and summary of what the caller can
  see, filtered by group, artifact, kind, text and status. By default
  each artifact's newest active release, plus its newest SNAPSHOT when
  that is newer; deprecated and yanked versions only when `status` asks
  for them. `all` lists every matching version, and `tombstones` adds
  the tombstones.
- `create_snapshot`, `update_snapshot` (base revision
  required), `delete_snapshot`.
- `promote` (`closure`; returns "needs user" for kinds agents can't
  promote).
- `deprecate`, `yank`, `unyank` (same rule as promotion).
- `relate` / `unrelate` (manual edges only).
- `set_name`, `alias` / `unalias`: an artifact's display name and the
  other names it is found by. They belong to the artifact, not a
  version, and are for search only: never an address, never unique.
  They need write access to the group, are scanned like a summary, and a
  purge with leaked text clears any name or alias that holds it.
- `tag` / `untag`.

**Touch ID approvals (nod).** When an agent's `promote` or
`delete_snapshot` needs its user, and the user has enrolled an approval
key (`istando approver enroll`), the server shows the Touch ID sheet on
its Mac (`istando-server -approve-helper`) and waits up to 2 minutes. The
sheet's text is built from the service, the agent, the action and the
coordinate; the agent's optional `reason` is shown labeled as its words.
The approval is a signature by a Secure Enclave key that signs only with
the person's Touch ID or login password, over a request bound to the
revision and content MAC; the server verifies it against the enrolled
public key and acts as the person (`approvedBy` in the result). Declining
returns `declined`. Without a key or an approver, the agent gets "needs
user" as before. Only a person enrolls their own key; replacing it needs
the current key's approval; a lost key is reset on the server's host
(`istando-server approver-reset`).

Once a person has enrolled a key, their own token needs the sheet too for
what needs them in person: promote, delete, purge (on confirm), bootstrap,
principals, tokens, teams, groups, share and scanner approvals. Reads and
routine writes never ask. So a token read by someone else (an agent
running as the same macOS user, say) can't do more than that person's
agents can. It fails closed: with a key enrolled, an action that can't
show the sheet is refused. Commands on the server's host
(`istando-server ...`) don't ask; they are the recovery path.

**People only** (CLI or UI with a user token):
- `istando bootstrap` (admin);
- `istando promote` for executable kinds;
- `istando share`;
- `istando purge`;
- `istando reassign-group`;
- user, team and token administration.

## 12. Not in scope

- **No privacy or data-residency flags.** A `privacy: local-only`
  flag was considered and dropped: Istando could check it but not enforce
  it, so it would imply a guarantee it couldn't give. Consumers enforce
  data boundaries where enforcement is real: network egress and
  credentials, for example with a sandbox runtime.
- **No sensitivity or cloud-exposure filtering.** It depended on agents
  correctly declaring which model they use, the same weakness. In its
  place is an authoring rule: anything visible to an agent may reach its
  model provider (section 7).
- **No human-proof approval.** Promotion is role-checked and audited, not
  proof that a person was present (section 6). Hardware-backed
  confirmation (Touch ID) can be added later if Istando ever needs to be a
  security boundary.
- **No code.** Code lives in git; the `git` kind points to it.
- **Policies are stored, not enforced.** A `policy` entry is guidance for
  consumers.
- **Data is documented, not governed.** Istando never validates, stores or
  gates anyone's data. `dataset` and `schema` entries describe it.

## 13. Open

1. Whether `eval` results gate promotion, once `eval` exists.
