package jschema

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"istando.dev/internal/syntax"
)

func parse(t *testing.T, s string) any {
	t.Helper()
	v, err := syntax.ParseJSON([]byte(s))
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func envelopeDoc(t *testing.T) any {
	t.Helper()
	b, err := os.ReadFile("../../seed/envelope.yaml")
	if err != nil {
		t.Fatal(err)
	}
	_, v, err := syntax.ParseYAML(b)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// lookup knows one registry schema.
func lookup(coord string) (any, error) {
	if coord == "finance:quote-record:1.0.0" {
		return map[string]any{"type": "object", "required": []any{"ticker"},
			"$defs": map[string]any{"ticker": map[string]any{"type": "string"}}}, nil
	}
	return nil, ErrNotFound
}

func rule(err error) string {
	var e *Error
	var es Errors
	switch {
	case err == nil:
		return ""
	case errors.As(err, &es):
		return es[0].Rule
	case errors.As(err, &e):
		return e.Rule
	}
	return "?" + err.Error()
}

func TestCompile(t *testing.T) {
	tests := []struct {
		name, in, rule string
	}{
		// The DESIGN section 7 table.
		{"draft-07", `{"$schema":"http://json-schema.org/draft-07/schema#"}`, "schema.draft"},
		{"invalid regex", `{"pattern":"("}`, "schema.regex"},
		{"remote ref", `{"$ref":"https://example.com/s.json"}`, "schema.ref"},
		{"registry ref that exists", `{"$ref":"reg:finance:quote-record:1.0.0"}`, ""},
		{"unprefixed coordinate", `{"$ref":"finance:quote-record:1.0.0"}`, "schema.ref"},
		// More.
		{"2020-12 declared", `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object"}`, ""},
		{"no $schema", `{"type":"string"}`, ""},
		{"local ref", `{"$defs":{"a":{"type":"string"}},"$ref":"#/$defs/a"}`, ""},
		{"registry ref with fragment", `{"$ref":"reg:finance:quote-record:1.0.0#/$defs/ticker"}`, ""},
		{"registry ref missing", `{"$ref":"reg:finance:nope:1.0.0"}`, "schema.ref-missing"},
		{"reg: floating is not allowed", `{"$ref":"reg:finance:quote-record:1.x"}`, "schema.ref"},
		{"relative ref", `{"$ref":"other.json"}`, "schema.ref"},
		{"file ref", `{"$ref":"file:///etc/passwd"}`, "schema.ref"},
		{"nested remote ref", `{"properties":{"a":{"items":{"$ref":"http://x/y"}}}}`, "schema.ref"},
		{"dynamicRef remote", `{"$dynamicRef":"https://x/y#a"}`, "schema.ref"},
		{"envelope ref outside kind definitions", `{"$ref":"registry:envelope:1.0.0#/$defs/tag"}`, "schema.ref"},
		{"ref-looking enum value is data", `{"enum":[{"$ref":"https://x"}]}`, ""},
		{"lookahead", `{"pattern":"^(?=a)"}`, "schema.regex"},
		{"backreference", `{"pattern":"(a)\\1"}`, "schema.regex"},
		{"meta-schema: bad type", `{"type":"strin"}`, "schema.meta"},
		{"meta-schema: minLength negative", `{"minLength":-1}`, "schema.meta"},
		{"property named default is a schema", `{"properties":{"default":{"$ref":"reg:finance:quote-record:1.x"}}}`, "schema.ref"},
		{"property named enum is a schema", `{"properties":{"enum":{"$ref":"https://x/y"}}}`, "schema.ref"},
		{"$defs entry named const", `{"$defs":{"const":{"$ref":"finance:quote-record:1.0.0"}}}`, "schema.ref"},
		{"default keyword stays data", `{"default":{"$ref":"https://x"}}`, ""},
		{"$id shadowing a registry schema", `{"$defs":{"x":{"$id":"reg:finance:quote-record:1.0.0","type":"integer"}},"$ref":"reg:finance:quote-record:1.0.0"}`, "schema.id"},
		{"$id shadowing the envelope", `{"$id":"registry:envelope:1.0.0"}`, "schema.id"},
		{"nested $schema of another draft", `{"$defs":{"x":{"$schema":"http://json-schema.org/draft-07/schema#"}}}`, "schema.draft"},
		{"nested $schema of 2020-12", `{"$defs":{"x":{"$schema":"https://json-schema.org/draft/2020-12/schema"}}}`, ""},
	}
	c := New(envelopeDoc(t))
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := c.Compile(parse(t, tt.in), Options{Lookup: lookup})
			if got := rule(err); got != tt.rule {
				t.Fatalf("rule %q (%v), want %q", got, err, tt.rule)
			}
		})
	}
}

// A $dynamicRef resolves across into a registry schema's $dynamicAnchor
// only through the reg: lookup.
func TestDynamicRefIntoRegistry(t *testing.T) {
	look := func(coord string) (any, error) {
		if coord == "finance:tree:1.0.0" {
			return parse(t, `{"$dynamicAnchor":"node","type":"object","properties":{"kids":{"type":"array","items":{"$dynamicRef":"#node"}}}}`), nil
		}
		return nil, ErrNotFound
	}
	s, err := New(nil).Compile(parse(t, `{"$ref":"reg:finance:tree:1.0.0"}`), Options{Lookup: look})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Validate(parse(t, `{"kids":[{"kids":[]}]}`)); err != nil {
		t.Fatalf("valid tree rejected: %v", err)
	}
	if err := s.Validate(parse(t, `{"kids":[{"kids":5}]}`)); err == nil {
		t.Fatal("invalid tree accepted")
	}
	if _, err := New(nil).Compile(parse(t, `{"$dynamicRef":"reg:finance:tree:1.x#node"}`), Options{Lookup: look}); rule(err) != "schema.ref" {
		t.Fatalf("floating dynamicRef: %v", err)
	}
}

func TestRegexErrorPath(t *testing.T) {
	_, err := New(nil).Compile(parse(t, `{"properties":{"id":{"pattern":"(?<=x)"}}}`), Options{})
	var es Errors
	if !errors.As(err, &es) || es[0].Rule != "schema.regex" || es[0].Path != "properties.id.pattern" {
		t.Fatalf("error %v, want path properties.id.pattern", err)
	}
}

func TestKindDefinitionUsesEnvelope(t *testing.T) {
	doc := parse(t, `{"type":"object","properties":{"schemaRef":{"$ref":"registry:envelope:1.0.0#/$defs/versionRef"}}}`)
	s, err := New(envelopeDoc(t)).Compile(doc, Options{KindDefinition: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Validate(map[string]any{"schemaRef": "finance:quote-record:1.0.0"}); err != nil {
		t.Fatalf("valid ref rejected: %v", err)
	}
	err = s.Validate(map[string]any{"schemaRef": "finance:quote-record"})
	var es Errors
	if !errors.As(err, &es) || es[0].Path != "schemaRef" {
		t.Fatalf("error %v, want one at schemaRef", err)
	}
}

func TestValidateFormatsAndPaths(t *testing.T) {
	s, err := New(nil).Compile(parse(t, `{
		"type":"object",
		"properties":{
			"when":{"type":"string","format":"date"},
			"list":{"type":"array","items":{"type":"integer"}}
		}}`), Options{})
	if err != nil {
		t.Fatal(err)
	}
	err = s.Validate(map[string]any{"when": "2026-13-45", "list": []any{1, "x"}})
	var es Errors
	if !errors.As(err, &es) || len(es) != 2 {
		t.Fatalf("errors %v", err)
	}
	if es[0].Path != "list[1]" || es[1].Path != "when" {
		t.Fatalf("paths %q %q", es[0].Path, es[1].Path)
	}
	if !strings.Contains(es[1].Msg, "date") {
		t.Fatalf("message %q", es[1].Msg)
	}
}

func TestEnvelopeValidates(t *testing.T) {
	s, err := New(envelopeDoc(t)).Envelope()
	if err != nil {
		t.Fatal(err)
	}
	ok := map[string]any{"groupId": "finance", "artifactId": "quotes", "version": "1.0.0-SNAPSHOT", "kind": "registry.kind:dataset", "tags": []any{"source:yahoo"}}
	if err := s.Validate(ok); err != nil {
		t.Fatal(err)
	}
	for name, bad := range map[string]map[string]any{
		"reserved scheme group": {"groupId": "https", "artifactId": "x", "version": "1.0.0", "kind": "registry.kind:text"},
		"leading-zero version":  {"groupId": "a", "artifactId": "x", "version": "01.0.0", "kind": "registry.kind:text"},
		"upper-case tag":        {"groupId": "a", "artifactId": "x", "version": "1.0.0", "kind": "registry.kind:text", "tags": []any{"Bad"}},
		"missing kind":          {"groupId": "a", "artifactId": "x", "version": "1.0.0"},
	} {
		if s.Validate(bad) == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// Every seed kind's metadata and content schemas compile under the kind
// definition rules.
func TestSeedKindSchemasCompile(t *testing.T) {
	c := New(envelopeDoc(t))
	files, err := filepath.Glob("../../seed/registry.kind/*.yaml")
	if err != nil || len(files) == 0 {
		t.Fatalf("seed kinds: %v", err)
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		_, v, err := syntax.ParseYAML(b)
		if err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		for _, key := range []string{"metadataSchema", "contentSchema"} {
			doc, ok := v.(map[string]any)[key]
			if !ok {
				continue
			}
			if _, err := c.Compile(doc, Options{KindDefinition: true}); err != nil {
				t.Errorf("%s %s: %v", filepath.Base(f), key, err)
			}
		}
	}
}

// A pattern from the envelope fails in words, not as a regex.
func TestEnvelopePatternHint(t *testing.T) {
	c := New(envelopeDoc(t))
	s, err := c.Compile(parse(t, `{"type":"object","properties":{"schemaRef":{"$ref":"registry:envelope:1.0.0#/$defs/versionRef"}}}`),
		Options{KindDefinition: true})
	if err != nil {
		t.Fatal(err)
	}
	err = s.Validate(map[string]any{"schemaRef": "finance:quotes:1.x"})
	var es Errors
	if !errors.As(err, &es) || len(es) != 1 || !strings.Contains(es[0].Msg, "needs an exact version") || strings.Contains(es[0].Msg, "^") {
		t.Fatalf("got %v", err)
	}
	if es[0].Path != "schemaRef" {
		t.Fatalf("path %q", es[0].Path)
	}
}
