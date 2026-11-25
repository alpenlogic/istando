// Package validate runs validation layers 1-3 on an entry write and layer
// 3's reference checks again at promotion (DESIGN section 7):
//
//	1   envelope        coordinates, version, tags, related items
//	1b  content syntax  the body parses strictly as its content type
//	2   kind shape      the kind's metadataSchema and contentSchema
//	3   rules           references, derived edges, scanners, kind rules
//
// Permission rules (R6, T1) depend on who is writing and live with the
// lifecycle code.
package validate

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"istando.dev/internal/canon"
	"istando.dev/internal/jschema"
	"istando.dev/internal/scan"
	"istando.dev/internal/syntax"
	"istando.dev/internal/version"
)

// Group names (SPEC section 3).
const (
	KindGroup      = "registry.kind"
	AddedKindGroup = "registry.kind.added"
	KindKind       = "registry.kind:kind"
)

// Limits from rule R7.
const (
	MaxMetadataBytes = 16 << 10
	MaxSummaryChars  = 500
	MaxTags          = 32
)

// Entry is one entry as written.
type Entry struct {
	GroupID     string
	ArtifactID  string
	Version     version.V
	Kind        string // full coordinate; short names are resolved before validation
	Summary     string
	Tags        []string
	Related     []Related // manual edges requested on write
	Metadata    map[string]any
	ContentType string // the media type the body is in
	Body        []byte
}

// Coord is the entry's version coordinate.
func (e *Entry) Coord() string {
	return e.GroupID + ":" + e.ArtifactID + ":" + e.Version.String()
}

// Related is an envelope related item: a manual edge.
type Related struct {
	Ref      string
	Relation string
}

// Mode says whether this is a write or a promotion. At promotion, a
// reference to something missing is an error rather than a warning.
type Mode int

const (
	Write Mode = iota
	Promote
)

// Issue is one finding. Warnings never reject a SNAPSHOT write; at
// promotion every warning left is an error (layer 4).
type Issue struct {
	Layer   string // "1", "1b", "2", "3"
	Rule    string // e.g. "json.duplicate-key", "R1", "scan.pan"
	Path    string // field path: "groupId", "metadata.steps[2].ref", "body"
	Line    int    // body line, when known
	Offset  int    // character offset (scanner hits)
	Scanner string // R3: the scanner rule that matched, e.g. secret.prefix
	Msg     string
	Warning bool
}

func (i Issue) String() string {
	s := "layer " + i.Layer + " " + i.Rule
	if i.Path != "" {
		s += " at " + i.Path
	}
	if i.Line > 0 {
		s += fmt.Sprintf(" (line %d)", i.Line)
	}
	if i.Warning {
		s += " [warning]"
	}
	return s + ": " + i.Msg
}

// Edge is an edge derived from a reference field (rule R4).
type Edge struct {
	Relation    string // relation artifactId
	SourceField string // concrete path, e.g. steps[2].ref
	ObjectCoord string // as written (a toolRef's #tool removed)
	Target      *Target
}

// Result is the outcome of a validation.
type Result struct {
	Issues []Issue
	Edges  []Edge
	Body   any // the parsed body, for structured content types
	// Hits are the scanner hits behind the R3 issues. The flagged spans
	// stay inside them; the lifecycle code matches them against
	// scan_allow markers by HMAC.
	Hits []scan.Hit
}

// OK reports whether nothing rejects the write: no errors, and at
// promotion no warnings either.
func (r *Result) OK(m Mode) bool {
	for _, i := range r.Issues {
		if !i.Warning || m == Promote {
			return false
		}
	}
	return true
}

func (r *Result) add(i Issue) { r.Issues = append(r.Issues, i) }

// Validator validates entries against kinds, looking references up in a
// Registry.
type Validator struct {
	jc       *jschema.Compiler
	reg      Registry
	builtins map[string]bool // kind names Istando has built-in definitions for
}

// New returns a validator. envelope is the parsed seed/envelope.yaml;
// builtins are the built-in kind names (registry.kind accepts only these).
func New(envelope any, reg Registry, builtins []string) *Validator {
	b := map[string]bool{}
	for _, n := range builtins {
		b[n] = true
	}
	return &Validator{jc: jschema.New(envelope), reg: reg, builtins: b}
}

// With returns a validator that shares v's compiled schemas but looks
// references up in reg, so one Validator serves many writes.
func (v *Validator) With(reg Registry) *Validator {
	c := *v
	c.reg = reg
	return &c
}

// Validate runs layers 1-3. An error return means the registry could not
// be read; findings are in the Result.
func (v *Validator) Validate(ctx context.Context, e *Entry, k *Kind, m Mode) (*Result, error) {
	r := &Result{}
	v.envelope(e, r)
	v.limits(e, k, r)
	body := v.content(ctx, e, k, m, r)
	r.Body = body
	v.shape(e, k, body, r)
	if err := v.rules(ctx, e, k, body, m, r); err != nil {
		return nil, err
	}
	v.scanAll(e, body, r)
	return r, nil
}

// envelope is layer 1.
func (v *Validator) envelope(e *Entry, r *Result) {
	env := map[string]any{
		"groupId": e.GroupID, "artifactId": e.ArtifactID,
		"version": e.Version.String(), "kind": e.Kind,
	}
	if e.Summary != "" {
		env["summary"] = e.Summary
	}
	if e.Tags != nil {
		tags := make([]any, len(e.Tags))
		for i, t := range e.Tags {
			tags[i] = t
		}
		env["tags"] = tags
	}
	if e.Related != nil {
		rel := make([]any, len(e.Related))
		for i, x := range e.Related {
			rel[i] = map[string]any{"ref": x.Ref, "relation": x.Relation}
		}
		env["related"] = rel
	}
	es, err := v.jc.Envelope()
	if err != nil {
		r.add(Issue{Layer: "1", Rule: "envelope", Msg: err.Error()})
		return
	}
	schemaIssues(es.Validate(env), "1", "", r)
	if want, ok := registryGroups[e.GroupID]; ok && e.Kind != want {
		r.add(Issue{Layer: "1", Rule: "envelope.group", Path: "groupId", Msg: fmt.Sprintf("%s holds %s entries only", e.GroupID, want)})
	} else if !ok && strings.HasPrefix(e.GroupID, "registry.") {
		r.add(Issue{Layer: "1", Rule: "envelope.group", Path: "groupId", Msg: "registry.* is reserved; its groups hold kinds and relations"})
	}
}

// registryGroups are the system groups and the kind of entry each holds.
var registryGroups = map[string]string{
	KindGroup:           KindKind,
	AddedKindGroup:      KindKind,
	"registry.relation": "registry.kind:relation",
}

// limits is rule R7, checked early so oversized input is not parsed.
func (v *Validator) limits(e *Entry, k *Kind, r *Result) {
	if k.MaxBodyBytes > 0 && len(e.Body) > k.MaxBodyBytes {
		r.add(Issue{Layer: "3", Rule: "R7", Path: "body", Msg: fmt.Sprintf("body is %d bytes; %s allows %d", len(e.Body), k.Coord, k.MaxBodyBytes)})
	}
	if n := utf8.RuneCountInString(e.Summary); n > MaxSummaryChars {
		r.add(Issue{Layer: "3", Rule: "R7", Path: "summary", Msg: fmt.Sprintf("summary is %d characters; the limit is %d", n, MaxSummaryChars)})
	}
	if len(e.Tags) > MaxTags {
		r.add(Issue{Layer: "3", Rule: "R7", Path: "tags", Msg: fmt.Sprintf("%d tags; the limit is %d", len(e.Tags), MaxTags)})
	}
	if b, err := canon.JSON(nonNil(e.Metadata)); err != nil {
		r.add(Issue{Layer: "1", Rule: "metadata.json", Path: "metadata", Msg: err.Error()})
	} else if len(b) > MaxMetadataBytes {
		r.add(Issue{Layer: "3", Rule: "R7", Path: "metadata", Msg: fmt.Sprintf("metadata is %d bytes as canonical JSON; the limit is %d", len(b), MaxMetadataBytes)})
	}
}

// shape is layer 2: the kind's metadataSchema and contentSchema.
func (v *Validator) shape(e *Entry, k *Kind, body any, r *Result) {
	if k.MetadataSchema != nil {
		s, err := k.compiled(v.jc, "metadataSchema")
		if err != nil {
			r.add(Issue{Layer: "2", Rule: "kind.schema", Path: "metadataSchema", Msg: fmt.Sprintf("%s: %v", k.Coord, err)})
		} else {
			schemaIssues(s.Validate(nonNil(e.Metadata)), "2", "metadata", r)
		}
	}
	if k.ContentSchema != nil && body != nil {
		if _, isCSV := body.(*syntax.CSV); isCSV {
			return
		}
		s, err := k.compiled(v.jc, "contentSchema")
		if err != nil {
			r.add(Issue{Layer: "2", Rule: "kind.schema", Path: "contentSchema", Msg: fmt.Sprintf("%s: %v", k.Coord, err)})
		} else {
			schemaIssues(s.Validate(body), "2", "body", r)
		}
	}
}

// scanAll is rule R3 over every stored field of the write.
func (v *Validator) scanAll(e *Entry, body any, r *Result) {
	var hits []scan.Hit
	hits = append(hits, scan.Text("summary", e.Summary)...)
	for i, t := range e.Tags {
		hits = append(hits, scan.Text(fmt.Sprintf("tags[%d]", i), t)...)
	}
	hits = append(hits, scan.Value("metadata", nonNil(e.Metadata))...)
	// The body as text, for what parsing drops (comments, say). Where it
	// parses, each value is scanned again under its field path, which
	// decides exemptions; raw hits inside a parsed value are dropped, so
	// each span is reported once, where its field name was considered.
	raw := scan.Text("body", string(e.Body))
	if c, ok := body.(*syntax.CSV); ok {
		// Per cell as well, so quoting and delimiters can't split a
		// number or key across tokens.
		cells := slices.Clone(c.Header)
		for j, row := range c.Rows {
			for i, cell := range row {
				hits = append(hits, scan.Text(fmt.Sprintf("body[%d].%s", j+1, c.Header[i]), cell)...)
				cells = append(cells, cell)
			}
		}
		raw = scan.Outside(raw, cells)
	} else if body != nil {
		hits = append(hits, scan.Value("body", body)...)
		raw = scan.Outside(raw, scan.Strings(body))
	}
	hits = append(hits, raw...)
	seen := map[string]bool{}
	for _, h := range hits {
		key := fmt.Sprintf("%s/%s/%d", h.Rule, h.Path, h.Offset)
		if seen[key] {
			continue
		}
		seen[key] = true
		r.add(Issue{Layer: "3", Rule: "R3", Path: h.Path, Offset: h.Offset, Scanner: h.Rule, Msg: h.Message()})
		r.Hits = append(r.Hits, h)
	}
}

// schemaIssues turns jschema errors into issues under a path prefix.
func schemaIssues(err error, layer, prefix string, r *Result) {
	if err == nil {
		return
	}
	var list jschema.Errors
	switch t := err.(type) {
	case jschema.Errors:
		list = t
	case *jschema.Error:
		list = jschema.Errors{t}
	default:
		r.add(Issue{Layer: layer, Rule: "schema", Path: prefix, Msg: err.Error()})
		return
	}
	for _, e := range list {
		r.add(Issue{Layer: layer, Rule: e.Rule, Path: join(prefix, e.Path), Msg: e.Msg})
	}
}

func join(prefix, path string) string {
	switch {
	case prefix == "":
		return path
	case path == "":
		return prefix
	case strings.HasPrefix(path, "["):
		return prefix + path
	}
	return prefix + "." + path
}

func nonNil(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return m
}

func contains(list []string, s string) bool { return slices.Contains(list, s) }
