// Package jschema compiles and applies JSON Schema 2020-12 documents: the
// envelope (layer 1), kinds' metadata and content schemas (layer 2) and
// bodies of the schema kind (layer 1b). It never fetches anything: $refs
// are local, registry schemas through the reg: scheme, or (for kind
// definitions only) the envelope.
package jschema

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"
	"golang.org/x/text/language"
	"golang.org/x/text/message"
)

// Dialect is the only JSON Schema dialect Istando accepts.
const Dialect = "https://json-schema.org/draft/2020-12/schema"

// EnvelopeID is the envelope schema's $id; kind definitions reference its
// $defs.
const EnvelopeID = "registry:envelope:1.0.0"

// ErrNotFound is returned by a Lookup for a coordinate with no schema.
var ErrNotFound = errors.New("no such schema")

// Lookup returns the parsed body of the schema entry at a version
// coordinate (groupId:artifactId:version).
type Lookup func(coord string) (any, error)

// Error is a compile or validation failure. Path is the field path in the
// schema (compile) or the instance (validate).
type Error struct {
	Rule string // e.g. "schema.draft", "schema.ref", "schema.regex", "schema.invalid"
	Path string
	Msg  string
}

func (e *Error) Error() string {
	if e.Path == "" {
		return e.Rule + ": " + e.Msg
	}
	return e.Rule + " at " + e.Path + ": " + e.Msg
}

// Errors is a list of failures, sorted by path.
type Errors []*Error

func (es Errors) Error() string {
	s := make([]string, len(es))
	for i, e := range es {
		s[i] = e.Error()
	}
	return strings.Join(s, "; ")
}

// Options control which $refs a schema may use.
type Options struct {
	// Lookup resolves reg: refs. Nil means reg: refs fail as not found.
	Lookup Lookup
	// KindDefinition allows refs to the envelope (EnvelopeID#...).
	KindDefinition bool
}

// Schema is a compiled schema.
type Schema struct{ s *jsonschema.Schema }

var (
	coordRE = regexp.MustCompile(`^[a-z][a-z0-9-]*(\.[a-z][a-z0-9-]*)*:[a-z][a-z0-9]*(-[a-z0-9]+)*:(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-SNAPSHOT)?$`)
	printer = message.NewPrinter(language.English)
	rootURL = "urn:istando:schema"
)

// Compiler compiles schemas. It holds the envelope schema
// (seed/envelope.yaml), which kind definitions may reference.
type Compiler struct {
	envelope any
	once     sync.Once
	env      *Schema
	envErr   error
}

// New returns a compiler with the given envelope document.
func New(envelope any) *Compiler { return &Compiler{envelope: envelope} }

// Envelope returns the compiled envelope schema (layer 1).
func (cc *Compiler) Envelope() (*Schema, error) {
	cc.once.Do(func() {
		// The seed's envelope is trusted and carries the reserved $id,
		// so it skips CheckRefs.
		cc.env, cc.envErr = cc.compile(cc.envelope, "", Options{KindDefinition: true})
	})
	return cc.env, cc.envErr
}

// Compile checks and compiles a schema document:
//   - $schema is the 2020-12 dialect or absent;
//   - every $ref and $dynamicRef is local, reg:<coordinate>, or (kind
//     definitions only) the envelope; nothing is fetched;
//   - it is valid against the 2020-12 meta-schema;
//   - every pattern compiles as RE2 (Go regexp);
//   - format is asserted.
func (cc *Compiler) Compile(doc any, opt Options) (*Schema, error) {
	if m, ok := doc.(map[string]any); ok {
		if d, has := m["$schema"]; has && d != Dialect {
			return nil, &Error{Rule: "schema.draft", Path: "$schema", Msg: fmt.Sprintf("only JSON Schema 2020-12 (%s) is accepted", Dialect)}
		}
	}
	if err := CheckRefs(doc, opt); err != nil {
		return nil, err
	}
	return cc.compile(doc, "", opt)
}

// CompileAt compiles the schema at a JSON pointer inside a larger document
// (e.g. "/components/schemas/Quote" in an OpenAPI 3.1 description). The
// caller checks the document's refs with CheckRefs first.
func (cc *Compiler) CompileAt(doc any, pointer string, opt Options) (*Schema, error) {
	return cc.compile(doc, pointer, opt)
}

func (cc *Compiler) compile(doc any, pointer string, opt Options) (*Schema, error) {
	c := jsonschema.NewCompiler()
	c.DefaultDraft(jsonschema.Draft2020)
	c.AssertFormat()
	c.UseLoader(loader{opt})
	if opt.KindDefinition && cc.envelope != nil {
		if err := c.AddResource(EnvelopeID, cc.envelope); err != nil {
			return nil, err
		}
	}
	if err := c.AddResource(rootURL, doc); err != nil {
		return nil, &Error{Rule: "schema.invalid", Msg: err.Error()}
	}
	loc := rootURL
	if pointer != "" {
		loc += "#" + pointer
	}
	s, err := c.Compile(loc)
	if err != nil {
		return nil, compileError(err)
	}
	return &Schema{s}, nil
}

// Validate applies the schema to a decoded value (maps, slices, strings,
// numbers as json.Number, int or float64, bools, nil).
func (s *Schema) Validate(v any) error {
	err := s.s.Validate(v)
	if err == nil {
		return nil
	}
	var ve *jsonschema.ValidationError
	if !errors.As(err, &ve) {
		return &Error{Rule: "schema.validate", Msg: err.Error()}
	}
	return flatten(ve, "schema.validate")
}

// CheckRefs checks every $ref and $dynamicRef in a document: local,
// reg:<exact coordinate>, or (kind definitions only) the envelope. It also
// rejects a $id that would shadow a registry schema or the envelope, and
// a nested $schema naming another dialect.
func CheckRefs(doc any, opt Options) error { return checkRefs(doc, "", opt) }

// dataKeywords hold instance data, not schemas, when they are keywords.
var dataKeywords = map[string]bool{"enum": true, "const": true, "examples": true, "default": true}

// nameMaps are keywords whose object keys are names, each mapping to a
// schema; a key there called "default" or "enum" is a name, not data.
var nameMaps = map[string]bool{"properties": true, "patternProperties": true, "$defs": true, "definitions": true, "dependentSchemas": true}

func checkRefs(v any, path string, opt Options) error {
	switch t := v.(type) {
	case map[string]any:
		for _, k := range sortedKeys(t) {
			p := k
			if path != "" {
				p = path + "." + k
			}
			switch {
			case k == "$ref" || k == "$dynamicRef":
				if ref, ok := t[k].(string); ok { // else the meta-schema reports it
					if err := checkRef(ref, p, opt); err != nil {
						return err
					}
				}
			case k == "$id":
				if id, ok := t[k].(string); ok && (strings.HasPrefix(id, "reg:") || strings.HasPrefix(id, "registry:")) {
					return &Error{Rule: "schema.id", Path: p, Msg: "a $id may not claim a registry coordinate; refer to registry schemas with $ref"}
				}
			case k == "$schema":
				if path != "" && t[k] != Dialect {
					return &Error{Rule: "schema.draft", Path: p, Msg: fmt.Sprintf("only JSON Schema 2020-12 (%s) is accepted", Dialect)}
				}
			case dataKeywords[k]:
				// instance data
			case nameMaps[k]:
				m, _ := t[k].(map[string]any)
				for _, name := range sortedKeys(m) {
					if err := checkRefs(m[name], p+"."+name, opt); err != nil {
						return err
					}
				}
			default:
				if err := checkRefs(t[k], p, opt); err != nil {
					return err
				}
			}
		}
	case []any:
		for i, c := range t {
			if err := checkRefs(c, fmt.Sprintf("%s[%d]", path, i), opt); err != nil {
				return err
			}
		}
	}
	return nil
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func checkRef(ref, path string, opt Options) error {
	base, _, _ := strings.Cut(ref, "#")
	switch {
	case base == "":
		return nil
	case strings.HasPrefix(base, "reg:"):
		if !coordRE.MatchString(strings.TrimPrefix(base, "reg:")) {
			return &Error{Rule: "schema.ref", Path: path, Msg: "a reg: ref names an exact version coordinate, e.g. reg:finance:quote-record:1.0.0"}
		}
		return nil
	case base == EnvelopeID && opt.KindDefinition:
		return nil
	case coordRE.MatchString(base):
		return &Error{Rule: "schema.ref", Path: path, Msg: "registry refs need the reg: prefix, e.g. reg:" + base}
	}
	return &Error{Rule: "schema.ref", Path: path, Msg: "remote and relative refs are not allowed; use a local ref (#/...) or a registry schema (reg:...)"}
}

type loader struct{ opt Options }

func (l loader) Load(url string) (any, error) {
	coord, ok := strings.CutPrefix(url, "reg:")
	if !ok {
		return nil, fmt.Errorf("refs to %s are not allowed", url)
	}
	if l.opt.Lookup == nil {
		return nil, ErrNotFound
	}
	return l.opt.Lookup(coord)
}

func compileError(err error) error {
	var (
		re *jsonschema.InvalidRegexError
		se *jsonschema.SchemaValidationError
		le *jsonschema.LoadURLError
	)
	switch {
	case errors.As(err, &re):
		return &Error{Rule: "schema.regex", Path: pointerPath(re.URL),
			Msg: fmt.Sprintf("pattern is not valid RE2 (Go regexp; no lookaround or backreferences): %v", re.Err)}
	case errors.As(err, &se):
		var ve *jsonschema.ValidationError
		if errors.As(se.Err, &ve) {
			return flatten(ve, "schema.meta")
		}
		return &Error{Rule: "schema.meta", Msg: se.Err.Error()}
	case errors.As(err, &le):
		if errors.Is(le.Err, ErrNotFound) {
			return &Error{Rule: "schema.ref-missing", Msg: fmt.Sprintf("%s: no such schema", le.URL)}
		}
		return &Error{Rule: "schema.ref", Msg: fmt.Sprintf("%s: %v", le.URL, le.Err)}
	}
	return &Error{Rule: "schema.invalid", Msg: err.Error()}
}

// pointerPath turns "urn:istando:schema#/properties/id/pattern" into
// "properties.id.pattern".
func pointerPath(url string) string {
	_, frag, _ := strings.Cut(url, "#")
	return pathOf(strings.Split(strings.TrimPrefix(frag, "/"), "/"))
}

func pathOf(tokens []string) string {
	var sb strings.Builder
	for _, t := range tokens {
		if t == "" {
			continue
		}
		t = strings.ReplaceAll(strings.ReplaceAll(t, "~1", "/"), "~0", "~")
		if isIndex(t) {
			sb.WriteString("[" + t + "]")
			continue
		}
		if sb.Len() > 0 {
			sb.WriteByte('.')
		}
		sb.WriteString(t)
	}
	return sb.String()
}

func isIndex(s string) bool {
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return s != ""
}

// flatten collects the leaf failures of a validation error tree.
func flatten(ve *jsonschema.ValidationError, rule string) error {
	var out Errors
	var walk func(*jsonschema.ValidationError)
	walk = func(e *jsonschema.ValidationError) {
		if len(e.Causes) == 0 {
			r, msg := rule, e.ErrorKind.LocalizedString(printer)
			if p, ok := e.ErrorKind.(*kind.Pattern); ok {
				if hint := envelopePatternHint(e.SchemaURL); hint != "" {
					msg = fmt.Sprintf("%q: %s", p.Got, hint)
				}
			}
			if f, ok := e.ErrorKind.(*kind.Format); ok && f.Want == "regex" && rule == "schema.meta" {
				// The meta-schema checks patterns with Go's regexp.
				r = "schema.regex"
				msg = "pattern is not valid RE2 (Go regexp; no lookaround or backreferences): " + msg
			}
			out = append(out, &Error{Rule: r, Path: pathOf(e.InstanceLocation), Msg: msg})
			return
		}
		for _, c := range e.Causes {
			walk(c)
		}
	}
	walk(ve)
	sort.SliceStable(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// envelopeHints say in words what the envelope's patterns want, so a
// refusal reads "needs an exact version" rather than a regex.
var envelopeHints = map[string]string{
	"groupId":        "a groupId is lowercase and dotted, e.g. finance or finance.research",
	"artifactId":     "an artifactId is lowercase kebab-case starting with a letter, e.g. stock-quotes (for a name that starts with a digit, spell it out or prefix it: five-xb, n5xb)",
	"version":        "a version is MAJOR.MINOR.PATCH or MAJOR.MINOR.PATCH-SNAPSHOT, e.g. 1.0.0",
	"releaseVersion": "needs a release version, MAJOR.MINOR.PATCH, e.g. 1.0.0",
	"artifactRef":    "needs groupId:artifactId, e.g. finance:quotes",
	"versionRef":     "needs an exact version, e.g. finance:quotes:1.0.0 or finance:quotes:1.1.0-SNAPSHOT; a floating 1.x is not allowed here",
	"floatingRef":    "needs a floating reference, e.g. finance:quotes:1.x",
	"toolRef":        "needs a service tool, e.g. finance:quotes-service:1.x#get_quotes",
	"secretRef":      "needs a secret reference, e.g. secret://finance/api-key",
	"tag":            "a tag is lowercase with an optional namespace, e.g. stable or source:yahoo",
	"timezone":       "needs an IANA timezone, e.g. America/Chicago",
}

// envelopePatternHint is the hint for a pattern failure at one of the
// envelope's $defs, or "".
func envelopePatternHint(schemaURL string) string {
	if !strings.HasPrefix(schemaURL, EnvelopeID+"#/$defs/") {
		return ""
	}
	def, _, _ := strings.Cut(strings.TrimPrefix(schemaURL, EnvelopeID+"#/$defs/"), "/")
	return envelopeHints[def]
}
