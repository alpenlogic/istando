package mcp

import (
	"context"
	"encoding/json"

	"istando.dev/internal/api"
)

// tool is one MCP tool and the REST call behind it.
type tool struct {
	name   string
	desc   string
	schema map[string]any
	hints  map[string]any // MCP tool annotations
	run    func(ctx context.Context, c *api.Client, args json.RawMessage) (any, error)
}

// Schema helpers.
func obj(required []string, props map[string]any) map[string]any {
	s := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func str(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
func boolean(desc string) map[string]any {
	return map[string]any{"type": "boolean", "description": desc}
}
func integer(desc string) map[string]any {
	return map[string]any{"type": "integer", "description": desc}
}
func enum(desc string, vals ...string) map[string]any {
	return map[string]any{"type": "string", "description": desc, "enum": vals}
}

var (
	readOnly    = map[string]any{"readOnlyHint": true}
	destructive = map[string]any{"readOnlyHint": false, "destructiveHint": true}
)

func strs(desc string) map[string]any {
	return map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": desc}
}

var reasonProp = str("Why you ask, in your own words (at most 300 characters). Shown on the Touch ID sheet, labeled as yours.")

var coordProp = str("Exact version coordinate, e.g. user.alice:notes:1.0.0 or user.alice:notes:1.1.0-SNAPSHOT.")

// writeProps are a SNAPSHOT's fields, shared by create and update.
func writeProps() map[string]any {
	return map[string]any{
		"groupId":     str("Owning group, e.g. user.alice or finance.reports."),
		"artifactId":  str("Lowercase name within the group."),
		"version":     str("MAJOR.MINOR.PATCH-SNAPSHOT."),
		"kind":        str("Kind short name from list_kinds, e.g. task, prompt, schema."),
		"summary":     str("One or two sentences; required before promotion. At most 500 characters."),
		"tags":        strs("Lowercase tags, optional namespace: source:yahoo."),
		"related":     map[string]any{"type": "array", "description": "Manual edges.", "items": obj([]string{"ref", "relation"}, map[string]any{"ref": str("Coordinate."), "relation": enum("", "related-to", "supersedes", "governed-by")})},
		"metadata":    map[string]any{"type": "object", "description": "Kind-specific fields; the kind's schema says which."},
		"contentType": str("Only when the kind allows more than one."),
		"body":        str("The content, as text."),
	}
}

var tools = []*tool{
	{
		name:  "search",
		hints: readOnly,
		desc:  "Search entries you can see. Every filter is optional; they combine with AND. By default each artifact gives its newest active release, plus its newest SNAPSHOT only when that is newer. That is your choice: the release is stable; the SNAPSHOT is the latest work and can still change. Use one of these. all lists every version that is not yanked, for editing the registry, not for choosing what to use; latest keeps just the highest; status picks another status. For a quick list of what exists, use get_index.",
		schema: obj(nil, map[string]any{
			"groupId":        str("Exact group, or a subtree: finance.*"),
			"artifactId":     str("Exact, or a glob with *."),
			"kind":           strs("Kind names, any of."),
			"version":        str("Exact version, or leading parts then wildcards: 1.x, 1.2.x."),
			"all":            boolean("Every matching version, releases and SNAPSHOTs, not just the current ones. With no status: active and deprecated (not yanked)."),
			"status":         enum("Default active.", "active", "deprecated", "yanked", "any"),
			"tagsAll":        strs("Has every tag (exact, or namespace:*)."),
			"tagsAny":        strs("Has at least one."),
			"tagsNone":       strs("Has none."),
			"text":           str("Full-text words over coordinates, summaries and searchable fields."),
			"audience":       map[string]any{"type": "array", "items": enum("", "personal", "team", "shared", "system"), "description": "Any of."},
			"latest":         boolean("Only the highest of the versions picked per artifact."),
			"latestMatching": boolean("Tag filters pick the newest version that has the tags, not just the newest release."),
			"limit":          integer("Default 50, at most 500."),
			"cursor":         str("From a previous result's next."),
		}),
		run: func(ctx context.Context, c *api.Client, args json.RawMessage) (any, error) {
			var q api.Query
			if err := decode(args, &q); err != nil {
				return nil, err
			}
			return c.Search(ctx, q)
		},
	},
	{
		name:  "get_index",
		hints: readOnly,
		desc: "List what you can see as coordinate, name and summary; filters are optional and combine with AND. " +
			"By default each artifact gives its newest active release, plus its newest SNAPSHOT only when that is newer: use the release for stable, the SNAPSHOT for the latest, which can still change. " +
			"Deprecated and yanked versions appear only when status asks for them.",
		schema: obj(nil, map[string]any{
			"groupId":    str("Exact group, or a subtree: finance.*"),
			"artifactId": str("Exact, or a glob with *."),
			"kind":       strs("Kind names, any of."),
			"text":       str("Words that must all appear in the coordinate, summary or the kind's searchable fields."),
			"status":     enum("Default active.", "active", "deprecated", "yanked", "any"),
			"all":        boolean("Every matching version, not just the current ones. With no status: active and deprecated (not yanked)."),
			"tombstones": boolean("Also list purged versions (tombstones)."),
			"limit":      integer("Default 500, at most 1000."),
			"cursor":     str("From a previous result's next."),
		}),
		run: func(ctx context.Context, c *api.Client, args json.RawMessage) (any, error) {
			var q api.IndexQuery
			if err := decode(args, &q); err != nil {
				return nil, err
			}
			return c.Index(ctx, q)
		},
	},
	{
		name:  "get",
		hints: readOnly,
		desc:  "Read one entry with its neighborhood. coord may be exact, floating (g:a:1.x, the newest usable release in major 1) or an artifact (g:a).",
		schema: obj([]string{"coord"}, map[string]any{
			"coord": str("g:a:1.2.3, g:a:1.2.3-SNAPSHOT, g:a:1.x or g:a."),
			"depth": integer("Neighborhood depth, 1 (default) to 3."),
		}),
		run: func(ctx context.Context, c *api.Client, args json.RawMessage) (any, error) {
			var a struct {
				Coord string `json:"coord"`
				Depth int    `json:"depth"`
			}
			if err := decode(args, &a); err != nil {
				return nil, err
			}
			return c.Get(ctx, a.Coord, a.Depth)
		},
	},
	{
		name:  "resolve",
		hints: readOnly,
		desc:  "Resolve an entry's dependencies to exact versions (derived edges only). Fails on conflicts, missing or yanked dependencies.",
		schema: obj([]string{"coord"}, map[string]any{
			"coord":       str("The root: exact, floating or artifact coordinate."),
			"allowYanked": boolean("Let pinned yanked dependencies resolve, with a warning."),
		}),
		run: func(ctx context.Context, c *api.Client, args json.RawMessage) (any, error) {
			var a struct {
				Coord       string `json:"coord"`
				AllowYanked bool   `json:"allowYanked"`
			}
			if err := decode(args, &a); err != nil {
				return nil, err
			}
			return c.Resolve(ctx, a.Coord, a.AllowYanked)
		},
	},
	{
		name:   "list_kinds",
		hints:  readOnly,
		desc:   "List every released kind with its content types and promotion rule; minRole says who may promote it.",
		schema: obj(nil, map[string]any{}),
		run: func(ctx context.Context, c *api.Client, args json.RawMessage) (any, error) {
			if err := decode(args, &struct{}{}); err != nil {
				return nil, err
			}
			return c.ListKinds(ctx)
		},
	},
	{
		name:   "create_snapshot",
		desc:   "Create a new SNAPSHOT. Warnings in the result must be fixed before promotion.",
		schema: obj([]string{"groupId", "artifactId", "version", "kind"}, writeProps()),
		run: func(ctx context.Context, c *api.Client, args json.RawMessage) (any, error) {
			var w api.Write
			if err := decode(args, &w); err != nil {
				return nil, err
			}
			return c.Create(ctx, w)
		},
	},
	{
		name: "update_snapshot",
		desc: "Replace a SNAPSHOT with a new revision. Send the whole entry, and the rev you read as baseRev; a newer revision means someone else changed it, so read it again.",
		schema: func() map[string]any {
			p := writeProps()
			p["coord"] = coordProp
			p["baseRev"] = integer("The revision your edit starts from.")
			return obj([]string{"coord", "baseRev", "groupId", "artifactId", "version", "kind"}, p)
		}(),
		run: func(ctx context.Context, c *api.Client, args json.RawMessage) (any, error) {
			var a struct {
				Coord string `json:"coord"`
				api.Update
			}
			if err := decode(args, &a); err != nil {
				return nil, err
			}
			return c.Update(ctx, a.Coord, a.Update)
		},
	},
	{
		name:  "delete_snapshot",
		hints: destructive,
		desc: "Ask to delete a SNAPSHOT. Deletion is a person's call. If your user has Touch ID approvals set up, the sheet appears on their Mac " +
			"and this call waits for them (up to 2 minutes): approvedBy on success, declined if they decline. Otherwise you get needs-user with the command your user runs.",
		schema: obj([]string{"coord"}, map[string]any{"coord": coordProp, "reason": reasonProp}),
		run: func(ctx context.Context, c *api.Client, args json.RawMessage) (any, error) {
			var a struct {
				Coord  string `json:"coord"`
				Reason string `json:"reason"`
			}
			if err := decode(args, &a); err != nil {
				return nil, err
			}
			return c.Delete(ctx, a.Coord, api.Bound{Reason: a.Reason})
		},
	},
	{
		name: "promote",
		desc: "Ask to release a SNAPSHOT. Agents never release on their own. If the promotion would pass and your user has Touch ID approvals set up, " +
			"the sheet appears on their Mac and this call waits for them (up to 2 minutes): approvedBy on success, declined if they decline. " +
			"Otherwise you get needs-user with the command your user runs. Some kinds are a person's call from the start.",
		schema: obj([]string{"coord"}, map[string]any{"coord": coordProp, "reason": reasonProp}),
		run: func(ctx context.Context, c *api.Client, args json.RawMessage) (any, error) {
			var a struct {
				Coord  string `json:"coord"`
				Reason string `json:"reason"`
			}
			if err := decode(args, &a); err != nil {
				return nil, err
			}
			return c.Promote(ctx, a.Coord, api.Bound{Reason: a.Reason})
		},
	},
	{
		name: "deprecate",
		desc: "Deprecate a release: still usable, with a warning. Allowed for agents only on kinds they may request promotion of.",
		schema: obj([]string{"coord", "reason"}, map[string]any{
			"coord":       coordProp,
			"reason":      str("Why; shown to everyone who uses it."),
			"replacement": str("A release to use instead."),
		}),
		run: func(ctx context.Context, c *api.Client, args json.RawMessage) (any, error) {
			var a struct {
				Coord       string `json:"coord"`
				Reason      string `json:"reason"`
				Replacement string `json:"replacement"`
			}
			if err := decode(args, &a); err != nil {
				return nil, err
			}
			return nil, c.Deprecate(ctx, a.Coord, a.Reason, a.Replacement)
		},
	},
	{
		name:  "yank",
		hints: destructive,
		desc:  "Yank a release: floating references skip it and pinned ones fail. Same rule as deprecate.",
		schema: obj([]string{"coord", "reason"}, map[string]any{
			"coord":  coordProp,
			"reason": str("Why; shown to everyone who uses it."),
		}),
		run: func(ctx context.Context, c *api.Client, args json.RawMessage) (any, error) {
			var a struct {
				Coord  string `json:"coord"`
				Reason string `json:"reason"`
			}
			if err := decode(args, &a); err != nil {
				return nil, err
			}
			return nil, c.Yank(ctx, a.Coord, a.Reason)
		},
	},
	{
		name:   "unyank",
		desc:   "Undo a yank, restoring the status and reason it replaced.",
		schema: obj([]string{"coord"}, map[string]any{"coord": coordProp}),
		run: func(ctx context.Context, c *api.Client, args json.RawMessage) (any, error) {
			var a struct {
				Coord string `json:"coord"`
			}
			if err := decode(args, &a); err != nil {
				return nil, err
			}
			return nil, c.Unyank(ctx, a.Coord)
		},
	},
	tagTool("tag", "Add tags to a version. On a release, tags steer which version consumers get, so agents may only tag releases of kinds they may request promotion of."),
	tagTool("untag", "Remove tags from a version, under the same rule as tag."),
	relateTool("relate", "Add a manual edge (related-to, supersedes or governed-by) from an artifact to an entry. Manual edges never affect resolve."),
	relateTool("unrelate", "Remove a manual edge, named as it was added."),
	{
		name: "set_name",
		desc: "Set an artifact's display name, shown by get_index and found by text search. It belongs to the artifact, " +
			"so it holds across versions. It is never an address. An empty name clears it.",
		schema: obj([]string{"subject", "name"}, map[string]any{
			"subject": str("The artifact, as groupId:artifactId."),
			"name":    str("At most 100 characters; empty clears it."),
		}),
		run: func(ctx context.Context, c *api.Client, args json.RawMessage) (any, error) {
			var a struct {
				Subject string `json:"subject"`
				Name    string `json:"name"`
			}
			if err := decode(args, &a); err != nil {
				return nil, err
			}
			return nil, c.SetName(ctx, a.Subject, a.Name)
		},
	},
	aliasTool("alias", "Add other names an artifact is found by in text search (get_index, search). Search only: an alias is never an address and need not be unique."),
	aliasTool("unalias", "Remove aliases from an artifact, ignoring case."),
}

func aliasTool(name, desc string) *tool {
	return &tool{
		name: name, desc: desc,
		schema: obj([]string{"subject", "aliases"}, map[string]any{
			"subject": str("The artifact, as groupId:artifactId."),
			"aliases": strs("Aliases, each at most 64 characters; at most 32 per artifact."),
		}),
		run: func(ctx context.Context, c *api.Client, args json.RawMessage) (any, error) {
			var a struct {
				Subject string   `json:"subject"`
				Aliases []string `json:"aliases"`
			}
			if err := decode(args, &a); err != nil {
				return nil, err
			}
			if name == "alias" {
				return nil, c.Alias(ctx, a.Subject, a.Aliases)
			}
			return nil, c.Unalias(ctx, a.Subject, a.Aliases)
		},
	}
}

func tagTool(name, desc string) *tool {
	return &tool{
		name: name, desc: desc,
		schema: obj([]string{"coord", "tags"}, map[string]any{"coord": coordProp, "tags": strs("Tags, e.g. stable or source:yahoo.")}),
		run: func(ctx context.Context, c *api.Client, args json.RawMessage) (any, error) {
			var a struct {
				Coord string   `json:"coord"`
				Tags  []string `json:"tags"`
			}
			if err := decode(args, &a); err != nil {
				return nil, err
			}
			if name == "tag" {
				return nil, c.Tag(ctx, a.Coord, a.Tags)
			}
			return nil, c.Untag(ctx, a.Coord, a.Tags)
		},
	}
}

func relateTool(name, desc string) *tool {
	return &tool{
		name: name, desc: desc,
		schema: obj([]string{"subject", "relation", "ref"}, map[string]any{
			"subject":  str("The artifact the edge starts at, as groupId:artifactId."),
			"relation": enum("supersedes tells agents to prefer the subject, so it needs what deprecating the object needs.", "related-to", "supersedes", "governed-by"),
			"ref":      str("The coordinate the edge points at."),
		}),
		run: func(ctx context.Context, c *api.Client, args json.RawMessage) (any, error) {
			var a struct {
				Subject  string `json:"subject"`
				Relation string `json:"relation"`
				Ref      string `json:"ref"`
			}
			if err := decode(args, &a); err != nil {
				return nil, err
			}
			if name == "relate" {
				return nil, c.Relate(ctx, a.Subject, a.Relation, a.Ref)
			}
			return nil, c.Unrelate(ctx, a.Subject, a.Relation, a.Ref)
		},
	}
}

var toolByName = func() map[string]*tool {
	m := map[string]*tool{}
	for _, t := range tools {
		m[t.name] = t
	}
	return m
}()
