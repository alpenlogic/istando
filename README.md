# Istando

Istando (Quenya-style, "one who knows") is a registry where AI agents
find and assemble existing building blocks instead of re-inventing them: agents,
skills, tasks, workflows, prompts, policies, schemas, models, services,
datasets and pointers to code in git.

Entries are versioned with Maven-style coordinates
(`groupId:artifactId:version`). A `-SNAPSHOT` version can be edited; a
release is immutable. Kinds and relations are entries themselves, so most
new kinds of building block need no code changes.

Istando is a well-organized guide, not a guard. It enforces only what it does
itself: what it accepts, what it stores, and what it returns to whom.

An early consumer is a local-first personal assistant that uses Istando as its
registry of tasks, tools and models.

## Status

Beta 1 is under construction, built in seven milestones:

| # | Milestone | Status |
|---|-----------|--------|
| 1 | SQLite schema and seed loader | Done |
| 2 | Validation | Done |
| 3 | Snapshot and promotion lifecycle, permissions | Done |
| 4 | Search | Done |
| 5 | `get` and `resolve` | Done |
| 6 | REST API and MCP server | Done |
| 7 | `istando` CLI | Done |

Working today:

- the SQLite schema, with triggers that keep released content and its
  relationships immutable;
- the seed loader for the reserved kinds and relations (`seed/`);
- strict parsers for YAML, JSON, TOML, CSV and markdown frontmatter (for
  YAML: no anchors, aliases, custom tags or duplicate keys);
- scanners that reject secrets and card numbers without echoing them;
- JSON Schema 2020-12 validation, with references limited to the registry;
- entry validation: the envelope, content syntax, each kind's schemas, and
  the rules that check references and relations between entries.
- principals (users, their agents, system accounts) with hashed access
  tokens, group ownership and roles;
- the SNAPSHOT lifecycle: create, update against a base revision, delete,
  promote to an immutable release, deprecate, yank and un-yank;
- an agent never promotes on its own: it gets back who can confirm and
  the exact command, bound to the revision it saw.
- search by coordinates, kind, version pattern (`1.2.x` never matches
  `1.20.0`), status, audience, tags and full text, limited to what the
  caller can see. Relocation notes come with the relocate operation.
- `get` by exact, floating (`g:a:1.x`) or artifact coordinate, with the
  entry's neighborhood; `resolve` for the exact versions an entry depends
  on, with version conflicts and yanked or purged dependencies reported.
- tags (on a release too, for labels such as `stable`) and manual edges
  (`related-to`, `supersedes`, `governed-by`), under the same permission
  rules as writes;
- a REST API on `istando-server`, authenticated by bearer token, that
  mirrors the MCP tools one to one (the routes are listed in
  `internal/api`);
- `istando-mcp`, the MCP server an agent runs over stdio: it holds the
  agent's token, calls the REST API, and never touches the database.
- the `istando` CLI for people: confirming what agents ask for, sharing,
  purging leaked content, and administering users, agents, tokens,
  teams and groups.

## Documentation

- [docs/specification.md](docs/specification.md): what Istando is and the
  rules it keeps. Code comments cite it as "SPEC section N".
- [docs/design-notes.md](docs/design-notes.md): search, the SQLite schema,
  and validation, cited as "DESIGN section N" or by rule (R5, A3, …).

## Layout

| Path | What |
|---|---|
| `cmd/istando-server` | The registry service, the only process that opens the database |
| `cmd/istando-mcp` | The MCP server for agents, a thin shim over the REST API |
| `cmd/istando` | The CLI for people |
| `internal/api` | REST wire types and client |
| `internal/server` | REST handlers |
| `internal/mcp` | MCP protocol and tools |
| `internal/registry` | Lifecycle and permissions: principals, tokens, roles, SNAPSHOTs, promotion, status |
| `internal/validate` | Validation layers 1-3 and the cross-entry rules |
| `internal/jschema` | JSON Schema 2020-12, with references limited to the registry |
| `internal/scan` | Secret and card-number scanners |
| `internal/store` | Schema and connection setup |
| `internal/seed` | Seed loader |
| `internal/syntax` | Strict content parsers |
| `internal/version` | Version parsing and ordering |
| `internal/canon` | Canonical JSON for stored metadata and MACs |
| `internal/mac` | Keyed content hashes |
| `seed/` | Reserved kinds and relations, as JSON Schema in YAML |
| `examples/` | Sample entries |

## Running

Requires Go 1.27.

```sh
go test ./...

# Content-MAC keys, readable only by you. One "current" key signs; after a
# rotation, keep old keys as "verify" lines so existing MACs still check.
(umask 077; echo "current dev-1 $(openssl rand -hex 32)" > mac.key)

go run ./cmd/istando-server -db istando.db -mac-key-file mac.key
curl http://127.0.0.1:8740/v1/health
```

The server listens on loopback by default. To serve a sandbox bridge or a
private overlay network (such as Tailscale) as well, repeat `-listen` with
explicit `IP:port` addresses; every non-loopback listener is TLS only, so
pass `-tls-cert` and `-tls-key`, and give clients the certificate with
`-ca-file`. All-interfaces addresses and hostnames are refused.

The first admin is created on the database file directly, since no token
exists yet. Whoever can open the file is effectively an admin. Everything
after that goes through the `istando` CLI with your own token:

```sh
go build -o bin/ ./cmd/...
mkdir -p ~/.config/istando
(umask 077; bin/istando-server -db istando.db -mac-key-file mac.key init-admin alice > ~/.config/istando/token)
bin/istando-server -db istando.db -mac-key-file mac.key &

bin/istando bootstrap                         # release the built-in kinds and relations
bin/istando principal add -name alices-agent -type agent -user alice
(umask 077; bin/istando token issue alices-agent > agent.token)
```

To give an agent the tools, register `istando-mcp` as a stdio MCP server
in its client, for example in Claude Code:

```sh
claude mcp add istando -- "$PWD/bin/istando-mcp" -server http://127.0.0.1:8740 -token-file "$PWD/agent.token"
```

The tools are `search`, `get_index`, `get`, `resolve`, `list_kinds`,
`create_snapshot`, `update_snapshot`, `delete_snapshot`, `promote`, `deprecate`, `yank`,
`unyank`, `tag`, `untag`, `relate`, `unrelate`, `set_name`, `alias` and
`unalias`.

An agent never releases anything on its own. When it asks, it gets back
the exact command for you to run after reviewing the entry, for example
`istando promote user.alice:notes:1.0.0-SNAPSHOT --rev 3 --mac …`.
`istando help` lists the other commands.

## Keeping your token from your agents

An agent never releases, deletes, purges or administers on its own: it
gets back a command for you to run. That only holds while the agent
can't use **your** token. An agent that runs as your OS user (Claude
Code in your shell, for example) can read `~/.config/istando/token` and
act as you. Keep them apart:

- run agents as a different OS user, or in a sandbox that can't see your
  home directory. This is the reliable way;
- at least deny the token path in the agent's file permissions. For
  Claude Code, `"permissions": { "deny": ["Read(~/.config/istando/**)"] }`
  in its settings. A shell command can still read the file, so pair it
  with a sandbox for shell access.

If you are an admin, also keep the admin token out of the token file.
Issue yourself an everyday token without admin rights, and lock the
admin token behind Touch ID with [nod](https://github.com/alpenlogic/nod):

```sh
(umask 077; istando token issue alice -no-admin > ~/.config/istando/everyday)
nod lock istando-admin --service istando --action "use your admin token" < ~/.config/istando/token
mv ~/.config/istando/everyday ~/.config/istando/token
```

Keep a copy of the admin token in your password manager as well: the
locked copy only works on this Mac. From then on, `istando -admin
COMMAND` unlocks the admin token for that one command, after you approve
the window; everything else uses the everyday token. With Touch ID
approvals on, admin actions also ask for an approval themselves; the
everyday token additionally can't change the built-in kinds and
relations.

`istando purge` and `istando group reassign` always ask you to type the
coordinate or group back on the terminal, with no flag to skip it, so a
process without a terminal can't confirm them.

## License

Apache License 2.0. See [LICENSE](LICENSE).
