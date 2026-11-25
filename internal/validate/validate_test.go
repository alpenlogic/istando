package validate

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"testing"

	"istando.dev"
	"istando.dev/internal/seed"
	"istando.dev/internal/syntax"
	"istando.dev/internal/version"
)

// fakeRegistry holds targets by exact coordinate.
type fakeRegistry struct {
	targets   map[string]*Target
	relations map[string]*Relation
	edges     map[string][]string // relation|from -> to (g:a)
	kinds     map[string]string   // kind name -> group
	datasets  map[string]string   // g:a -> uri
}

func (f *fakeRegistry) Resolve(_ context.Context, ref string) (*Target, bool, error) {
	if t, ok := f.targets[ref]; ok {
		return t, true, nil
	}
	parts := strings.Split(ref, ":")
	want := ""
	switch len(parts) {
	case 2:
	case 3:
		if !strings.HasSuffix(parts[2], ".x") {
			return nil, false, nil
		}
		want = strings.TrimSuffix(parts[2], ".x") + "."
	default:
		return nil, false, nil
	}
	var best *Target
	var bestV version.V
	prefix := parts[0] + ":" + parts[1] + ":"
	for c, t := range f.targets {
		vs, ok := strings.CutPrefix(c, prefix)
		if !ok || !t.Release || !strings.HasPrefix(vs, want) {
			continue
		}
		v, _ := version.Parse(vs)
		if best == nil || version.Compare(v, bestV) > 0 {
			best, bestV = t, v
		}
	}
	return best, best != nil, nil
}

func (f *fakeRegistry) Relation(_ context.Context, name string) (*Relation, bool, error) {
	r, ok := f.relations[name]
	return r, ok, nil
}

func (f *fakeRegistry) Reaches(_ context.Context, rel, from, to string) (bool, error) {
	seen := map[string]bool{}
	var walk func(string) bool
	walk = func(n string) bool {
		if n == to {
			return true
		}
		if seen[n] {
			return false
		}
		seen[n] = true
		for _, m := range f.edges[rel+"|"+n] {
			if walk(m) {
				return true
			}
		}
		return false
	}
	return walk(from), nil
}

func (f *fakeRegistry) KindIn(_ context.Context, name string) (string, bool, error) {
	g, ok := f.kinds[name]
	return g, ok, nil
}

func (f *fakeRegistry) DatasetURIs(_ context.Context, except string) (map[string]string, error) {
	out := map[string]string{}
	for k, v := range f.datasets {
		if k != except {
			out[k] = v
		}
	}
	return out, nil
}

func (f *fakeRegistry) add(coord, kind string, release bool, contentType, body string, md map[string]any) {
	f.targets[coord] = &Target{Coord: coord, Kind: kind, Release: release, ContentType: contentType, Body: []byte(body), Metadata: md}
}

// fixture loads the seed's kinds and relations and a few entries to
// reference.
type fixture struct {
	v     *Validator
	reg   *fakeRegistry
	kinds map[string]*Kind
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	s, err := seed.Parse(istando.SeedFS)
	if err != nil {
		t.Fatal(err)
	}
	reg := &fakeRegistry{targets: map[string]*Target{}, relations: map[string]*Relation{},
		edges: map[string][]string{}, kinds: map[string]string{}, datasets: map[string]string{}}
	f := &fixture{reg: reg, kinds: map[string]*Kind{}}
	for _, e := range s.Kinds {
		k, err := ParseKind(e.GroupID, e.ArtifactID, e.Metadata)
		if err != nil {
			t.Fatal(err)
		}
		f.kinds[e.ArtifactID] = k
		reg.kinds[e.ArtifactID] = e.GroupID
	}
	for _, e := range s.Relations {
		reg.relations[e.ArtifactID] = ParseRelation(e.ArtifactID, e.Metadata)
	}
	f.v = New(s.Envelope, reg, seed.ReservedKinds)

	reg.add("finance:quote-record:1.0.0", "registry.kind:schema", true, "application/json",
		`{"type":"object","required":["ticker"],"properties":{"ticker":{"type":"string"},"price":{"type":"number"},"shares":{"type":["integer","null"]},"active":{"type":"boolean"}}}`, nil)
	reg.add("finance:quote-record:1.1.0-SNAPSHOT", "registry.kind:schema", false, "application/json", `{"type":"object"}`, nil)
	reg.add("models:local:1.0.0", "registry.kind:model", true, "text/markdown", "", nil)
	reg.add("finance:quotes-service:1.2.0", "registry.kind:service", true, "text/markdown", "",
		map[string]any{"tools": []any{map[string]any{"name": "get_quotes", "description": "x"}}})
	reg.add("finance:watcher:1.0.0", "registry.kind:agent", true, "text/markdown", "prompt",
		map[string]any{"tools": []any{"finance:quotes-service:1.x#get_quotes"}})
	reg.add("finance:fetch:1.0.0", "registry.kind:task", true, "text/markdown", "fetch", nil)
	reg.add("finance:policy:1.0.0", "registry.kind:policy", true, "text/markdown", "", nil)
	reg.add("data:data-service:1.0.0", "registry.kind:service", true, "text/markdown", "", nil)
	reg.add("finance:src:1.0.0", "registry.kind:git", true, "text/markdown", "", nil)
	reg.datasets["finance:prices"] = "s3://data/finance/prices/"
	return f
}

// entry builds an entry of a built-in kind; md may be nil.
func entry(kind, ver, contentType, body string, md map[string]any) *Entry {
	v, err := version.Parse(ver)
	if err != nil {
		panic(err)
	}
	return &Entry{GroupID: "finance", ArtifactID: "thing", Version: v, Kind: "registry.kind:" + kind,
		Summary: "A test entry.", ContentType: contentType, Body: []byte(body), Metadata: md}
}

func (f *fixture) run(t *testing.T, e *Entry, m Mode) *Result {
	t.Helper()
	k := f.kinds[strings.TrimPrefix(e.Kind, "registry.kind:")]
	if k == nil {
		t.Fatalf("no kind %s", e.Kind)
	}
	r, err := f.v.Validate(context.Background(), e, k, m)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// summary renders issues as "rule@path" ("!" marks warnings), sorted.
func summary(r *Result) string {
	var s []string
	for _, i := range r.Issues {
		x := i.Rule + "@" + i.Path
		if i.Warning {
			x = "!" + x
		}
		s = append(s, x)
	}
	sort.Strings(s)
	return strings.Join(s, " ")
}

func yamlMap(t *testing.T, s string) map[string]any {
	t.Helper()
	_, v, err := syntax.ParseYAML([]byte(s))
	if err != nil {
		t.Fatal(err)
	}
	return v.(map[string]any)
}

func TestValidate(t *testing.T) {
	f := newFixture(t)
	agentMD := func(extra string) map[string]any {
		return yamlMap(t, "description: Watches tickers and writes alerts for review.\n"+
			"modelRef: models:local:1.0.0\ntools: [\"finance:quotes-service:1.x#get_quotes\"]\n"+
			"limits: {maxTurns: 10, timeout: 5m}\n"+extra)
	}
	tests := []struct {
		name string
		e    *Entry
		mode Mode
		want string
	}{
		{"text ok", entry("text", "1.0.0-SNAPSHOT", "text/plain", "hello\n", nil), Write, ""},
		{"wrong content type", entry("text", "1.0.0-SNAPSHOT", "text/markdown", "x", nil), Write, "content.type@contentType"},
		{"json duplicate key", entry("json", "1.0.0-SNAPSHOT", "application/json", `{"a":1,"a":2}`, nil), Write, "json.duplicate-key@body.a"},
		{"json against schemaRef", entry("json", "1.0.0-SNAPSHOT", "application/json", `{"price":1}`,
			map[string]any{"schemaRef": "finance:quote-record:1.0.0"}), Write, "schema.validate@body"},
		{"json schemaRef ok", entry("json", "1.0.0-SNAPSHOT", "application/json", `{"ticker":"X"}`,
			map[string]any{"schemaRef": "finance:quote-record:1.0.0"}), Write, ""},
		{"yaml anchor", entry("yaml", "1.0.0-SNAPSHOT", "application/yaml", "a: &x 1\n", nil), Write, "yaml.anchor@body.a"},
		{"toml table redefined", entry("toml", "1.0.0-SNAPSHOT", "application/toml", "[t]\n[t]\n",
			map[string]any{"generatedFrom": "finance:src:1.0.0", "generator": "jarvis-gen"}), Write, "toml.parse@body.t"},

		// Envelope (layer 1).
		{"bad version tag", func() *Entry {
			e := entry("text", "1.0.0-SNAPSHOT", "text/plain", "x", nil)
			e.Tags = []string{"Bad"}
			return e
		}(), Write, "schema.validate@tags[0]"},
		{"reserved group", func() *Entry {
			e := entry("text", "1.0.0-SNAPSHOT", "text/plain", "x", nil)
			e.GroupID = "registry.misc"
			return e
		}(), Write, "envelope.group@groupId"},

		// R7.
		{"body too big", entry("text", "1.0.0-SNAPSHOT", "text/plain", strings.Repeat("a", 131073), nil), Write, "R7@body"},
		{"summary too long", func() *Entry {
			e := entry("text", "1.0.0-SNAPSHOT", "text/plain", "x", nil)
			e.Summary = strings.Repeat("é", 501)
			return e
		}(), Write, "R7@summary schema.validate@summary"},

		// R1, R2.
		{"missing ref on snapshot is a warning", entry("json", "1.0.0-SNAPSHOT", "application/json", `{}`,
			map[string]any{"schemaRef": "finance:nope:1.0.0"}), Write, "!R1@metadata.schemaRef"},
		{"missing ref at promotion is an error", entry("json", "1.0.0", "application/json", `{}`,
			map[string]any{"schemaRef": "finance:nope:1.0.0"}), Promote, "R1@metadata.schemaRef"},
		{"wrong target kind", entry("json", "1.0.0-SNAPSHOT", "application/json", `{}`,
			map[string]any{"schemaRef": "models:local:1.0.0"}), Write, "R1@metadata.schemaRef"},
		{"release refs a snapshot", entry("json", "1.0.0", "application/json", `{}`,
			map[string]any{"schemaRef": "finance:quote-record:1.1.0-SNAPSHOT"}), Promote, "R2@metadata.schemaRef"},

		{"promoting a SNAPSHOT that refs a SNAPSHOT", entry("json", "1.0.0-SNAPSHOT", "application/json", `{}`,
			map[string]any{"schemaRef": "finance:quote-record:1.1.0-SNAPSHOT"}), Promote, "R2@metadata.schemaRef"},
		{"promoting a SNAPSHOT with a missing ref", entry("json", "1.0.0-SNAPSHOT", "application/json", `{}`,
			map[string]any{"schemaRef": "finance:nope:1.0.0"}), Promote, "R1@metadata.schemaRef"},
		{"promoting a SNAPSHOT schema with a missing reg ref", entry("schema", "1.0.0-SNAPSHOT", "application/json", `{"$ref":"reg:finance:later:1.0.0"}`, nil), Promote, "schema.ref-missing@body"},

		// Schema kind.
		{"schema ok with reg ref", entry("schema", "1.0.0-SNAPSHOT", "application/json", `{"$ref":"reg:finance:quote-record:1.0.0"}`, nil), Write, ""},
		{"schema remote ref", entry("schema", "1.0.0-SNAPSHOT", "application/json", `{"$ref":"https://example.com/s.json"}`, nil), Write, "schema.ref@body.$ref"},
		{"schema draft-07", entry("schema", "1.0.0-SNAPSHOT", "application/json", `{"$schema":"http://json-schema.org/draft-07/schema#"}`, nil), Write, "schema.draft@body.$schema"},
		{"schema missing reg target on snapshot", entry("schema", "1.0.0-SNAPSHOT", "application/json", `{"$ref":"reg:finance:later:1.0.0"}`, nil), Write, "!schema.ref-missing@body"},
		{"release schema refs a snapshot schema", entry("schema", "1.0.0", "application/json", `{"$ref":"reg:finance:quote-record:1.1.0-SNAPSHOT"}`, nil), Promote, "schema.ref@body"},

		// CSV.
		{"csv ok", entry("csv", "1.0.0-SNAPSHOT", "text/csv", "ticker,price,shares,active\nX,1.5,,true\n",
			map[string]any{"rowSchemaRef": "finance:quote-record:1.0.0"}), Write, ""},
		{"csv ambiguous integer", entry("csv", "1.0.0-SNAPSHOT", "text/csv", "ticker,shares\nX,0123\n",
			map[string]any{"rowSchemaRef": "finance:quote-record:1.0.0"}), Write, "csv.cell@body[1].shares"},
		{"csv upper-case boolean", entry("csv", "1.0.0-SNAPSHOT", "text/csv", "ticker,active\nX,TRUE\n",
			map[string]any{"rowSchemaRef": "finance:quote-record:1.0.0"}), Write, "csv.cell@body[1].active"},
		{"csv row fails schema", entry("csv", "1.0.0-SNAPSHOT", "text/csv", "price\n1\n",
			map[string]any{"rowSchemaRef": "finance:quote-record:1.0.0"}), Write, "csv.row-schema@body[1]"},
		{"csv formula is a warning", entry("csv", "1.0.0-SNAPSHOT", "text/csv", "a,b\n=SUM(A1),-5\n", nil), Write, "!csv.formula@body[1].a"},
		{"csv formula after a minus sign", entry("csv", "1.0.0-SNAPSHOT", "text/csv", "a\n-1+cmd|' /C calc'!A0\n", nil), Write, "!csv.formula@body[1].a"},
		{"csv negative numbers and a dash", entry("csv", "1.0.0-SNAPSHOT", "text/csv", "a,b,c\n-5,-0.5e3,-\n", nil), Write, ""},
		{"csv card number in a cell", entry("csv", "1.0.0-SNAPSHOT", "text/csv", "name,card\nx,\"4111 1111 1111 1111\"\n", nil), Write, "R3@body[1].card"},
		// Raw and parsed scans report a span once, where its field was considered.
		{"yaml comment still scanned", entry("yaml", "1.0.0-SNAPSHOT", "application/yaml", "# token q8ZtR3vXk9Lm2Wp7Yb4Nc6Hd1Jf5Gs0Ae8Ui3Ko7\na: 1\n", nil), Write, "R3@body"},
		{"yaml value reported once", entry("yaml", "1.0.0-SNAPSHOT", "application/yaml", "notes: q8ZtR3vXk9Lm2Wp7Yb4Nc6Hd1Jf5Gs0Ae8Ui3Ko7\n", nil), Write, "R3@body.notes"},
		{"json request id", entry("json", "1.0.0-SNAPSHOT", "application/json", `{"request_id":"6a7e466379af0a71039d60cc78e72282","next_url":"https://api.massive.com/v2/aggs/ticker/AAPL/range/1/day/2020-01-03/2020-01-10?cursor=bGltaXQ9MiZzb3J0PWFzYyZ0aW1lc3RhbXA9MTU3"}`, nil), Write, ""},

		// R3 elsewhere.
		{"card number in summary", func() *Entry {
			e := entry("text", "1.0.0-SNAPSHOT", "text/plain", "x", nil)
			e.Summary = "Card 4111111111111111."
			return e
		}(), Write, "R3@summary"},
		{"metadata outside the kind's schema", entry("text", "1.0.0-SNAPSHOT", "text/plain", "x", map[string]any{"note": "x"}), Write, "schema.validate@metadata"},

		// Agent rules.
		{"agent ok", entry("agent", "1.0.0-SNAPSHOT", "text/markdown", "You watch tickers.", agentMD("")), Write, ""},
		{"agent without prompt", entry("agent", "1.0.0-SNAPSHOT", "text/markdown", "  \n", agentMD("")), Write, "A3@body"},
		{"agent with two prompts", entry("agent", "1.0.0-SNAPSHOT", "text/markdown", "x", agentMD("promptRef: finance:p:1.0.0\n")), Write, "!R1@metadata.promptRef A3@body"},
		{"agent tool not on service", entry("agent", "1.0.0-SNAPSHOT", "text/markdown", "x",
			yamlMap(t, "description: Watches tickers and writes alerts for review.\nmodelRef: models:local:1.0.0\ntools: [\"finance:quotes-service:1.x#delete_all\"]\nlimits: {maxTurns: 1, timeout: 1m}\n")), Write, "A2@metadata.tools[0]"},

		// Task tools subset of agent's.
		{"task tool outside agent", entry("task", "1.0.0-SNAPSHOT", "text/markdown", "x",
			yamlMap(t, "agentRef: finance:watcher:1.0.0\ntools: [\"finance:quotes-service:1.x#get_quotes\", \"data:data-service:1.x#get_quotes\"]\ntrigger: {onDemand: true}\noutput: {schemaRef: finance:quote-record:1.0.0}\n")),
			Write, "A2@metadata.tools[1] A2@metadata.tools[1]"},

		// Dataset.
		{"dataset overlapping uri", entry("dataset", "1.0.0-SNAPSHOT", "text/markdown", "x",
			yamlMap(t, "uri: s3://data/finance/\nformat: parquet\nrecordSchemaRef: finance:quote-record:1.0.0\naccessVia: data:data-service:1.x\nretention: 2y\n")), Write, "D2@metadata.uri"},
		{"dataset accessVia not a service", entry("dataset", "1.0.0-SNAPSHOT", "text/markdown", "x",
			yamlMap(t, "uri: s3://other/\nformat: parquet\nrecordSchemaRef: finance:quote-record:1.0.0\naccessVia: finance:policy:1.x\nretention: 2y\n")), Write, "R1@metadata.accessVia"},

		// Git.
		{"git release with branch", entry("git", "1.0.0", "text/markdown", "x",
			yamlMap(t, "uri: https://github.com/example/repo.git\ncommit: main\nlanguage: go\n")), Promote, "G1@metadata.commit"},
		{"promoting a git SNAPSHOT that names a branch", entry("git", "1.0.0-SNAPSHOT", "text/markdown", "x",
			yamlMap(t, "uri: https://github.com/example/repo.git\ncommit: main\nlanguage: go\n")), Promote, "G1@metadata.commit"},
		{"git dotdot path", entry("git", "1.0.0-SNAPSHOT", "text/markdown", "x",
			yamlMap(t, "uri: https://github.com/example/repo.git\ncommit: main\npath: a/../b\nlanguage: go\n")), Write, "G1@metadata.path"},
		{"git ssh ok", entry("git", "1.0.0-SNAPSHOT", "text/markdown", "x",
			yamlMap(t, "uri: git@github.com:example/repo.git\ncommit: main\nlanguage: go\n")), Write, ""},

		// Prompt.
		{"prompt vars", entry("prompt", "1.0.0-SNAPSHOT", "text/markdown", "Hello {{name}}, {{ other }}.",
			yamlMap(t, "variables: [{name: name}, {name: missing}]\n")), Write, "P1@body P1@metadata.variables"},
		{"prompt optional var unused", entry("prompt", "1.0.0-SNAPSHOT", "text/markdown", "Hi {{name}}",
			yamlMap(t, "variables: [{name: name}, {name: tone, required: false}]\n")), Write, ""},

		// Workflow.
		{"workflow ok", entry("workflow", "1.0.0-SNAPSHOT", "text/markdown", "x",
			yamlMap(t, "steps:\n  - {id: a, ref: finance:fetch:1.0.0}\n  - {id: b, ref: finance:fetch:1.0.0, after: [a], when: \"size(steps.a.output.items) > 0\"}\n")), Write, ""},
		{"workflow cycle and later step", entry("workflow", "1.0.0-SNAPSHOT", "text/markdown", "x",
			yamlMap(t, "steps:\n  - {id: a, ref: finance:fetch:1.0.0, after: [b]}\n  - {id: b, ref: finance:fetch:1.0.0, after: [a]}\n  - {id: c, ref: finance:fetch:1.0.0, when: \"steps.a.output == (1\"}\n")),
			Write, "W1@metadata.steps[0].after W1@metadata.steps[2].when W1@metadata.steps[2].when"},
		{"workflow unknown after", entry("workflow", "1.0.0-SNAPSHOT", "text/markdown", "x",
			yamlMap(t, "steps:\n  - {id: a, ref: finance:fetch:1.0.0, after: [zz]}\n")), Write, "W1@metadata.steps[0].after"},

		// Kinds (K1).
		{"added kind ok", &Entry{GroupID: "registry.kind.added", ArtifactID: "my-app-policy", Version: version.V{Major: 1, Snapshot: true},
			Kind: KindKind, Summary: "An app policy.", Metadata: yamlMap(t, "contentType: text/markdown\nmetadataSchema: {type: object}\nmaxBodyBytes: 4096\npromotion: {minRole: member, agentsMayPromote: true}\n")}, Write, ""},
		{"added kind with a built-in name", &Entry{GroupID: "registry.kind.added", ArtifactID: "skill", Version: version.V{Major: 1, Snapshot: true},
			Kind: KindKind, Summary: "x", Metadata: yamlMap(t, "contentType: text/markdown\n")}, Write, "K1@artifactId K1@artifactId"},
		{"unknown built-in kind", &Entry{GroupID: "registry.kind", ArtifactID: "gadget", Version: version.V{Major: 1, Snapshot: true},
			Kind: KindKind, Summary: "x", Metadata: yamlMap(t, "contentType: text/markdown\n")}, Write, "K1@artifactId"},
		{"kind outside kind groups", &Entry{GroupID: "finance", ArtifactID: "gadget", Version: version.V{Major: 1, Snapshot: true},
			Kind: KindKind, Summary: "x", Metadata: yamlMap(t, "contentType: text/markdown\n")}, Write, "K1@groupId"},
		{"added kind with a bad schema", &Entry{GroupID: "registry.kind.added", ArtifactID: "gadget", Version: version.V{Major: 1, Snapshot: true},
			Kind: KindKind, Summary: "x", Metadata: yamlMap(t, "contentType: text/markdown\nmetadataSchema: {type: object, properties: {a: {pattern: \"(?=x)\"}}}\n")}, Write, "schema.regex@metadata.metadataSchema.properties.a.pattern"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := f.run(t, tt.e, tt.mode)
			if got := summary(r); got != tt.want {
				for _, i := range r.Issues {
					t.Log(i)
				}
				t.Fatalf("got  %q\nwant %q", got, tt.want)
			}
		})
	}
}

func TestDerivedEdges(t *testing.T) {
	f := newFixture(t)
	md := yamlMap(t, "steps:\n  - {id: a, ref: finance:fetch:1.0.0}\n  - {id: b, ref: finance:missing:1.0.0}\noutput: {schemaRef: finance:quote-record:1.0.0}\n")
	r := f.run(t, entry("workflow", "1.0.0-SNAPSHOT", "text/markdown", "x", md), Write)
	var got []string
	for _, e := range r.Edges {
		got = append(got, fmt.Sprintf("%s %s %s %v", e.Relation, e.SourceField, e.ObjectCoord, e.Target != nil))
	}
	want := "has-part steps[0].ref finance:fetch:1.0.0 true|has-part steps[1].ref finance:missing:1.0.0 false|produces output.schemaRef finance:quote-record:1.0.0 true"
	if strings.Join(got, "|") != want {
		t.Fatalf("edges\n%s\nwant\n%s", strings.Join(got, "|"), want)
	}
}

func TestEdgeCycle(t *testing.T) {
	f := newFixture(t)
	// finance:fetch already has-part finance:thing; thing has-part fetch closes the loop.
	f.reg.edges["has-part|finance:fetch"] = []string{"finance:thing"}
	md := yamlMap(t, "steps:\n  - {id: a, ref: finance:fetch:1.0.0}\n")
	r := f.run(t, entry("workflow", "1.0.0-SNAPSHOT", "text/markdown", "x", md), Write)
	if got := summary(r); got != "R4@metadata.steps[0].ref" {
		t.Fatalf("got %q", got)
	}
}

func TestPromoteTurnsWarningsIntoErrors(t *testing.T) {
	f := newFixture(t)
	r := f.run(t, entry("csv", "1.0.0-SNAPSHOT", "text/csv", "a\n=1\n", nil), Write)
	if !r.OK(Write) || r.OK(Promote) {
		t.Fatalf("OK(Write)=%v OK(Promote)=%v", r.OK(Write), r.OK(Promote))
	}
}

func TestOpenAPI(t *testing.T) {
	f := newFixture(t)
	tests := []struct {
		name, ct, body, want string
	}{
		{"3.0 rejected", "application/yaml", "openapi: 3.0.3\ninfo: {title: x, version: '1'}\npaths: {}\n", "openapi.version@body.openapi"},
		{"swagger rejected", "application/yaml", "swagger: \"2.0\"\n", "openapi.version@body.swagger"},
		{"duplicate path key", "application/yaml", "openapi: 3.1.0\npaths:\n  /a: {}\n  /a: {}\n", "yaml.duplicate-key@body.paths./a"},
		{"3.1 ok", "application/yaml",
			"openapi: 3.1.0\ninfo: {title: x, version: '1'}\npaths:\n  /q:\n    get:\n      operationId: getQ\n      responses:\n        '200':\n          content:\n            application/json:\n              schema: {$ref: '#/components/schemas/Q'}\ncomponents:\n  schemas:\n    Q: {type: object}\n", ""},
		{"lint warnings", "application/json",
			`{"openapi":"3.1.0","paths":{"/q":{"get":{}}},"components":{"schemas":{"Unused":{"type":"object"}}}}`,
			"!openapi.operation-id@body.paths./q.get !openapi.unused-component@body.components.schemas.Unused"},
		{"bad component regex", "application/json",
			`{"openapi":"3.1.0","components":{"schemas":{"A":{"pattern":"(?=x)"}}}}`,
			"!openapi.unused-component@body.components.schemas.A schema.regex@body.components.schemas.A.pattern"},
		{"metadata version differs", "application/json", `{"openapi":"3.2.0"}`, "openapi.version@metadata.openapiVersion"},
		{"remote ref", "application/json", `{"openapi":"3.1.0","components":{"schemas":{"A":{"$ref":"http://x/y"}}}}`, "schema.ref@body.components.schemas.A.$ref"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			md := map[string]any{"openapiVersion": "3.1.0", "role": "provided"}
			r := f.run(t, entry("openapi", "1.0.0-SNAPSHOT", tt.ct, tt.body, md), Write)
			if got := summary(r); got != tt.want {
				for _, i := range r.Issues {
					t.Log(i)
				}
				t.Fatalf("got  %q\nwant %q", got, tt.want)
			}
		})
	}
}

// Every seed kind and relation passes layers 1-3 against its own kind.
func TestSeedEntriesValidate(t *testing.T) {
	f := newFixture(t)
	s, err := seed.Parse(istando.SeedFS)
	if err != nil {
		t.Fatal(err)
	}
	for _, se := range append(s.Kinds, s.Relations...) {
		e := &Entry{GroupID: se.GroupID, ArtifactID: se.ArtifactID, Version: se.Version, Kind: se.Kind,
			Summary: se.Summary, Tags: se.Tags, Metadata: se.Metadata}
		r := f.run(t, e, Write)
		if !r.OK(Write) || len(r.Issues) > 0 {
			t.Errorf("%s: %s", e.Coord(), summary(r))
		}
	}
}

// Neither %#v nor slog on a Result prints a flagged span.
func TestResultNeverPrintsSpans(t *testing.T) {
	f := newFixture(t)
	key := "AKIA" + "IOSFODNN7EXAMPLE"
	r := f.run(t, entry("text", "1.0.0-SNAPSHOT", "text/plain", "key "+key, nil), Write)
	if len(r.Hits) != 1 {
		t.Fatalf("hits %v", r.Hits)
	}
	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("validate", "result", r, "hits", r.Hits)
	out := fmt.Sprintf("%v %+v %#v", r, r, r) + buf.String()
	if strings.Contains(out, "IOSFODNN") {
		t.Fatalf("span leaked:\n%s", out)
	}
}

// Metadata from ParseJSON carries json.Number, which R7's canonical JSON
// accepts.
func TestJSONNumberMetadata(t *testing.T) {
	f := newFixture(t)
	md, err := syntax.ParseJSON([]byte(`{"language":"en-GB"}`))
	if err != nil {
		t.Fatal(err)
	}
	r := f.run(t, entry("text", "1.0.0-SNAPSHOT", "text/plain", "x", md.(map[string]any)), Write)
	if s := summary(r); s != "" {
		t.Fatalf("issues %s", s)
	}
	md2, _ := syntax.ParseJSON([]byte(`{"description":"Watches tickers and writes alerts for review.","modelRef":"models:local:1.0.0","tools":[],"limits":{"maxTurns":10,"timeout":"5m"}}`))
	r = f.run(t, entry("agent", "1.0.0-SNAPSHOT", "text/markdown", "prompt", md2.(map[string]any)), Write)
	if s := summary(r); s != "" {
		t.Fatalf("issues %s", s)
	}
}
