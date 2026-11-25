# Registry seed: reserved kinds and relations

Revision 3, 2026-11-23. These are the entries the registry creates
on first start. Everything is `1.0.0-SNAPSHOT` until reviewed and promoted.

- `envelope.yaml`: JSON Schema (in YAML) for the fields every entry
  has, whatever its kind: coordinate, kind, summary, tags, related.
- `registry.kind/*.yaml`: one `kind` entry per reserved kind. Each holds:
  - `contentType`: what the entry's body is;
  - `metadataSchema`: JSON Schema for the kind-specific fields beside the
    envelope. Istando stores them separately from the body; in Markdown kinds they may be written and read as frontmatter;
  - `contentSchema`: JSON Schema for the body, for structured kinds;
  - `indexed`: metadata fields exposed to search filters;
  - `refFields`: metadata fields that reference other entries, the
    relation each one derives, and pinned (`version`) or floating
    (`artifact`);
  - `searchable`: fields indexed for text search;
  - `maxBodyBytes`: the body size limit;
  - `promotion`: the minimum role, and whether agents may promote it.
- `registry.relation/relations.yaml`: the starting relation entries
  (predicates).

Conventions:
- Reserved kinds live in group `registry.kind`, relations in
  `registry.relation`. An entry's `kind` field is the kind's full
  coordinate (`registry.kind:task`).
- Coordinates in references: `groupId:artifactId:version` (version-scoped)
  or `groupId:artifactId` (artifact-scoped).
- Schemas use JSON Schema draft 2020-12, written in YAML and stored as JSON.
- No TOML except the `toml` kind: hand-written config, or generated
  files, which only their generator writes (rule T1).

Open review questions are marked `# REVIEW:` inline.

Kinds defined: kind, relation, agent, skill, task, workflow, schema, json,
yaml, toml, openapi, text, csv, policy, prompt, model, service, dataset, git.

These are the built-in kinds: they ship with Istando and live in
`registry.kind`. An admin can add further kinds in `registry.kind.added`;
kind names are unique across both groups, and anywhere a kind is named,
its short name (`skill`) works as well as its coordinate.

What each kind requires is in its `metadataSchema` here; the rules that
look across entries (an agent has exactly one system prompt, services use
https, git URIs carry no credentials, and so on) live in
`internal/validate`. Valid sample entries are in `../examples/examples.yaml`.
