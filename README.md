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

Beta 1 is under construction, built in six milestones:

| # | Milestone | Status |
|---|-----------|--------|
| 1 | SQLite schema and seed loader | Done |
| 2 | Validation | Done |
| 3 | Snapshot and promotion lifecycle, permissions | Next |
| 4 | Search | |
| 5 | `get` and `resolve` | |
| 6 | MCP server | |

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

## Layout

| Path | What |
|---|---|
| `cmd/istando-server` | The registry service, the only process that opens the database |
| `internal/store` | Schema and connection setup |
| `internal/seed` | Seed loader |
| `internal/syntax` | Strict content parsers |
| `internal/version` | Version parsing and ordering |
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

The server listens on loopback by default and refuses to listen on all
interfaces.

## License

Apache License 2.0. See [LICENSE](LICENSE).
