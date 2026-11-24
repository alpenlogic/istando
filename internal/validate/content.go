package validate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/alpenlogic/htg/internal/jschema"
	"github.com/alpenlogic/htg/internal/syntax"
)

// content is layer 1b: the body parses strictly as its content type, then
// the built-in kinds' own content rules. It returns the parsed body for
// structured types (a *syntax.CSV for csv), or nil.
func (v *Validator) content(ctx context.Context, e *Entry, k *Kind, m Mode, r *Result) any {
	if (k.Coord == KindKind || k.Coord == "registry.kind:relation") && len(e.Body) == 0 {
		return nil // kinds and relations are metadata-only
	}
	if !contains(k.ContentTypes, e.ContentType) {
		r.add(Issue{Layer: "1b", Rule: "content.type", Path: "contentType",
			Msg: fmt.Sprintf("%s bodies are %s, not %q", k.Coord, strings.Join(k.ContentTypes, " or "), e.ContentType)})
		return nil
	}
	if r.rejectsBody() {
		return nil // R7: too big to parse
	}
	var (
		body any
		err  error
	)
	switch e.ContentType {
	case "application/json":
		body, err = syntax.ParseJSON(e.Body)
	case "application/yaml":
		_, body, err = syntax.ParseYAML(e.Body)
	case "application/toml":
		body, err = syntax.ParseTOML(e.Body)
	case "text/csv":
		var c *syntax.CSV
		if c, err = syntax.ParseCSV(e.Body); err == nil {
			body = c
		}
	case "text/markdown":
		_, err = syntax.ParseMarkdown(e.Body)
	case "text/plain":
		err = syntax.CheckText(e.Body)
	default:
		err = &syntax.Error{Rule: "content.type", Msg: "unsupported content type " + e.ContentType}
	}
	if err != nil {
		syntaxIssue(err, r)
		return nil
	}
	release := !e.Version.Snapshot
	switch k.Coord {
	case "registry.kind:schema":
		v.schemaBody(ctx, body, release, m, r)
	case "registry.kind:openapi":
		v.openapiBody(ctx, e, body, release, m, r)
	case "registry.kind:json", "registry.kind:yaml":
		if ref, ok := e.Metadata["schemaRef"].(string); ok {
			v.againstRef(ctx, ref, body, release, r)
		}
	case "registry.kind:csv":
		c := body.(*syntax.CSV)
		formulaWarnings(c, r)
		if ref, ok := e.Metadata["rowSchemaRef"].(string); ok {
			v.csvRows(ctx, ref, c, release, r)
		}
	}
	return body
}

// rejectsBody reports whether R7 already rejected the body's size.
func (r *Result) rejectsBody() bool {
	for _, i := range r.Issues {
		if i.Rule == "R7" && i.Path == "body" {
			return true
		}
	}
	return false
}

func syntaxIssue(err error, r *Result) {
	var se *syntax.Error
	if errors.As(err, &se) {
		r.add(Issue{Layer: "1b", Rule: se.Rule, Path: join("body", se.Path), Line: se.Line, Msg: se.Msg})
		return
	}
	r.add(Issue{Layer: "1b", Rule: "content", Path: "body", Msg: err.Error()})
}

// lookup resolves reg: refs for the schema compiler: the target must be a
// schema or openapi entry, and a release may reference releases only (R2).
func (v *Validator) lookup(ctx context.Context, release bool) jschema.Lookup {
	return func(coord string) (any, error) {
		t, ok, err := v.reg.Resolve(ctx, coord)
		switch {
		case err != nil:
			return nil, err
		case !ok:
			return nil, jschema.ErrNotFound
		case t.Kind != "registry.kind:schema" && t.Kind != "registry.kind:openapi":
			return nil, fmt.Errorf("%s is a %s, not a schema", coord, t.Kind)
		case release && !t.Release:
			return nil, fmt.Errorf("%s is a SNAPSHOT; a release references releases only (R2)", coord)
		}
		return parseTarget(t)
	}
}

func parseTarget(t *Target) (any, error) {
	if t.ContentType == "application/yaml" {
		_, v, err := syntax.ParseYAML(t.Body)
		return v, err
	}
	return syntax.ParseJSON(t.Body)
}

// compileIssues reports a compile failure. A missing registry schema is a
// warning on a SNAPSHOT write, so related schemas can be drafted in any
// order.
func compileIssues(err error, path string, release bool, m Mode, r *Result) {
	var list jschema.Errors
	var one *jschema.Error
	switch {
	case errors.As(err, &list):
	case errors.As(err, &one):
		list = jschema.Errors{one}
	default:
		r.add(Issue{Layer: "1b", Rule: "schema", Path: path, Msg: err.Error()})
		return
	}
	for _, e := range list {
		warn := e.Rule == "schema.ref-missing" && !release && m == Write
		r.add(Issue{Layer: "1b", Rule: e.Rule, Path: join(path, e.Path), Msg: e.Msg, Warning: warn})
	}
}

// schemaBody: the body is a JSON Schema 2020-12 document that compiles,
// with refs local or to registry schemas. An absent $schema means
// 2020-12; the body is not rewritten, since it is stored as given.
func (v *Validator) schemaBody(ctx context.Context, body any, release bool, m Mode, r *Result) {
	if _, ok := body.(map[string]any); !ok {
		if _, isBool := body.(bool); !isBool {
			r.add(Issue{Layer: "1b", Rule: "schema.invalid", Path: "body", Msg: "a schema is a JSON object (or true/false)"})
			return
		}
	}
	if _, err := v.jc.Compile(body, jschema.Options{Lookup: v.lookup(ctx, release)}); err != nil {
		compileIssues(err, "body", release, m, r)
	}
}

// againstRef validates a json or yaml body against its schemaRef. A
// missing schema is R1's finding, not repeated here.
func (v *Validator) againstRef(ctx context.Context, ref string, body any, release bool, r *Result) {
	s, ok := v.refSchema(ctx, ref, release, "metadata.schemaRef", r)
	if ok {
		schemaIssues(s.Validate(body), "1b", "body", r)
	}
}

func (v *Validator) refSchema(ctx context.Context, ref string, release bool, field string, r *Result) (*jschema.Schema, bool) {
	t, ok, err := v.reg.Resolve(ctx, ref)
	if err != nil || !ok || t.Kind != "registry.kind:schema" {
		return nil, false // R1 reports it
	}
	doc, err := parseTarget(t)
	if err != nil {
		r.add(Issue{Layer: "1b", Rule: "schema.invalid", Path: field, Msg: fmt.Sprintf("%s does not parse: %v", ref, err)})
		return nil, false
	}
	s, err := v.jc.Compile(doc, jschema.Options{Lookup: v.lookup(ctx, release)})
	if err != nil {
		r.add(Issue{Layer: "1b", Rule: "schema.invalid", Path: field, Msg: fmt.Sprintf("%s does not compile: %v", ref, err)})
		return nil, false
	}
	return s, true
}

// Typed CSV cells. A cell converts only when the row schema's property
// type asks for it, and only from one exact spelling:
//
//	integer  -?(0|[1-9][0-9]*)            fits int64; "0123", " 42", "1e5", "+1" rejected
//	number   JSON number grammar          "1e5" and "-0.5" yes; ".5", "1.", "NaN" no
//	boolean  true | false                 lower case only; "TRUE", "yes", "1" rejected
//	null     the empty cell               only when the type includes "null"
//
// A cell whose spelling fits none of the requested types is rejected
// rather than guessed. Without a type (or with "string"), cells are
// strings and the empty cell is "".
var (
	cellInteger = regexp.MustCompile(`^-?(0|[1-9][0-9]*)$`)
	cellNumber  = regexp.MustCompile(`^-?(0|[1-9][0-9]*)(\.[0-9]+)?([eE][+-]?[0-9]+)?$`)
)

func (v *Validator) csvRows(ctx context.Context, ref string, c *syntax.CSV, release bool, r *Result) {
	s, ok := v.refSchema(ctx, ref, release, "metadata.rowSchemaRef", r)
	if !ok {
		return
	}
	t, _, _ := v.reg.Resolve(ctx, ref)
	doc, _ := parseTarget(t)
	types := propertyTypes(doc)
	for j, row := range c.Rows {
		obj := map[string]any{}
		bad := false
		for i, cell := range row {
			name := c.Header[i]
			val, err := convertCell(cell, types[name])
			if err != nil {
				r.add(Issue{Layer: "1b", Rule: "csv.cell", Path: fmt.Sprintf("body[%d].%s", j+1, name), Line: c.Lines[j], Msg: err.Error()})
				bad = true
				continue
			}
			obj[name] = val
		}
		if bad {
			continue
		}
		if err := s.Validate(obj); err != nil {
			before := len(r.Issues)
			schemaIssues(err, "1b", fmt.Sprintf("body[%d]", j+1), r)
			for n := before; n < len(r.Issues); n++ {
				r.Issues[n].Rule = "csv.row-schema"
				r.Issues[n].Line = c.Lines[j]
			}
		}
	}
}

// propertyTypes reads each top-level property's declared type(s).
func propertyTypes(doc any) map[string][]string {
	out := map[string][]string{}
	m, _ := doc.(map[string]any)
	props, _ := m["properties"].(map[string]any)
	for name, p := range props {
		pm, _ := p.(map[string]any)
		switch t := pm["type"].(type) {
		case string:
			out[name] = []string{t}
		case []any:
			out[name] = stringList(t)
		}
	}
	return out
}

func convertCell(cell string, types []string) (any, error) {
	if len(types) == 0 || contains(types, "string") {
		if cell == "" && contains(types, "null") && !contains(types, "string") {
			return nil, nil
		}
		return cell, nil
	}
	if cell == "" {
		if contains(types, "null") {
			return nil, nil
		}
		return nil, fmt.Errorf("empty cell; the schema wants %s", strings.Join(types, " or "))
	}
	if contains(types, "integer") && cellInteger.MatchString(cell) {
		if _, err := strconv.ParseInt(cell, 10, 64); err == nil {
			return json.Number(cell), nil
		}
		return nil, errors.New("integer out of 64-bit range")
	}
	if contains(types, "number") && cellNumber.MatchString(cell) {
		return json.Number(cell), nil
	}
	if contains(types, "boolean") && (cell == "true" || cell == "false") {
		return cell == "true", nil
	}
	return nil, fmt.Errorf("cell is not a %s in its one accepted spelling", strings.Join(types, " or "))
}

// formulaWarnings flags cells a spreadsheet app may run as a formula.
// HTG is a guide, not a guard: a warning, not a rejection.
func formulaWarnings(c *syntax.CSV, r *Result) {
	for j, row := range c.Rows {
		for i, cell := range row {
			if cell == "" {
				continue
			}
			switch cell[0] {
			case '=', '+', '@', '\t', '\r':
			case '-':
				if len(cell) == 1 || (cell[1] >= '0' && cell[1] <= '9') || cell[1] == '.' {
					continue
				}
			default:
				continue
			}
			r.add(Issue{Layer: "1b", Rule: "csv.formula", Path: fmt.Sprintf("body[%d].%s", j+1, c.Header[i]), Line: c.Lines[j],
				Msg: "cell may be read as a formula by spreadsheet apps", Warning: true})
		}
	}
}

var openapiVersion = regexp.MustCompile(`^3\.[12]\.(0|[1-9][0-9]*)$`)

var operations = []string{"get", "put", "post", "delete", "options", "head", "patch", "trace"}

// openapiBody: OpenAPI 3.1 or 3.2, refs local or registry, every
// component schema compiles; lint findings are warnings (errors at
// promotion). The OpenAPI meta-schema check is not in beta.1.
func (v *Validator) openapiBody(ctx context.Context, e *Entry, body any, release bool, m Mode, r *Result) {
	doc, ok := body.(map[string]any)
	if !ok {
		r.add(Issue{Layer: "1b", Rule: "openapi.invalid", Path: "body", Msg: "an OpenAPI description is an object"})
		return
	}
	if _, ok := doc["swagger"]; ok {
		r.add(Issue{Layer: "1b", Rule: "openapi.version", Path: "body.swagger", Msg: "Swagger 2.0 is not accepted; convert to OpenAPI 3.1"})
		return
	}
	ver, _ := doc["openapi"].(string)
	if !openapiVersion.MatchString(ver) {
		msg := "openapi must be 3.1.x or 3.2.x"
		if strings.HasPrefix(ver, "3.0") {
			msg = "OpenAPI 3.0 is not accepted; convert to 3.1 (its schemas are JSON Schema 2020-12)"
		}
		r.add(Issue{Layer: "1b", Rule: "openapi.version", Path: "body.openapi", Msg: msg})
		return
	}
	if mv, ok := e.Metadata["openapiVersion"].(string); ok && mv != ver {
		r.add(Issue{Layer: "1b", Rule: "openapi.version", Path: "metadata.openapiVersion", Msg: fmt.Sprintf("metadata says %s; the body says %s", mv, ver)})
	}
	opt := jschema.Options{Lookup: v.lookup(ctx, release)}
	if err := jschema.CheckRefs(doc, opt); err != nil {
		compileIssues(err, "body", release, m, r)
		return
	}
	comps, _ := doc["components"].(map[string]any)
	schemas, _ := comps["schemas"].(map[string]any)
	names := make([]string, 0, len(schemas))
	for n := range schemas {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		ptr := "/components/schemas/" + strings.ReplaceAll(strings.ReplaceAll(n, "~", "~0"), "/", "~1")
		if _, err := v.jc.CompileAt(doc, ptr, opt); err != nil {
			compileIssues(err, "body.components.schemas."+n, release, m, r)
		}
	}
	// Lint: every operation has an operationId; no unused component schemas.
	paths, _ := doc["paths"].(map[string]any)
	pathKeys := make([]string, 0, len(paths))
	for p := range paths {
		pathKeys = append(pathKeys, p)
	}
	sort.Strings(pathKeys)
	for _, p := range pathKeys {
		im, _ := paths[p].(map[string]any)
		for _, op := range operations {
			o, ok := im[op].(map[string]any)
			if !ok {
				continue
			}
			if id, _ := o["operationId"].(string); id == "" {
				r.add(Issue{Layer: "1b", Rule: "openapi.operation-id", Path: fmt.Sprintf("body.paths.%s.%s", p, op), Msg: "operation has no operationId", Warning: true})
			}
		}
	}
	used := map[string]bool{}
	collectRefs(doc, used)
	for _, n := range names {
		if !used["#/components/schemas/"+n] {
			r.add(Issue{Layer: "1b", Rule: "openapi.unused-component", Path: "body.components.schemas." + n, Msg: "component schema is never referenced", Warning: true})
		}
	}
}

func collectRefs(v any, out map[string]bool) {
	switch t := v.(type) {
	case map[string]any:
		for k, c := range t {
			if s, ok := c.(string); ok && k == "$ref" {
				out[s] = true
			}
			collectRefs(c, out)
		}
	case []any:
		for _, c := range t {
			collectRefs(c, out)
		}
	}
}
