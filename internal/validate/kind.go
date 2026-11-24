package validate

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"istando.dev/internal/jschema"
)

// Kind is a kind definition: the metadata of a registry.kind:kind entry.
type Kind struct {
	Coord          string // the kind's own coordinate, e.g. registry.kind:task
	Name           string // its artifactId (short name)
	ContentTypes   []string
	MetadataSchema any
	ContentSchema  any
	RefFields      []RefField
	Searchable     []string
	Indexed        []string
	MaxBodyBytes   int
	MinRole        string
	AgentsPromote  bool

	mu       sync.Mutex
	schemas  map[string]*jschema.Schema
	compErrs map[string]error
}

// RefField declares a metadata field that references other entries.
type RefField struct {
	Path        string   // e.g. modelRef, output.schemaRef, steps[].ref
	Relation    string   // relation artifactId
	Floating    bool     // ref: floating (N.x) rather than version
	TargetKinds []string // full coordinates; empty = any
}

// ParseKind reads a kind definition from a kind entry's coordinate and
// metadata. The metadata has already passed the kind kind's own schema,
// so only the types Go needs are checked here.
func ParseKind(group, artifact string, md map[string]any) (*Kind, error) {
	k := &Kind{Coord: group + ":" + artifact, Name: artifact}
	switch ct := md["contentType"].(type) {
	case string:
		k.ContentTypes = []string{ct}
	case []any:
		for _, c := range ct {
			s, ok := c.(string)
			if !ok {
				return nil, fmt.Errorf("%s: contentType items must be strings", k.Coord)
			}
			k.ContentTypes = append(k.ContentTypes, s)
		}
	default:
		return nil, fmt.Errorf("%s: contentType is required", k.Coord)
	}
	k.MetadataSchema = md["metadataSchema"]
	k.ContentSchema = md["contentSchema"]
	k.Searchable = stringList(md["searchable"])
	k.Indexed = stringList(md["indexed"])
	if n, ok := number(md["maxBodyBytes"]); ok {
		k.MaxBodyBytes = n
	}
	if p, ok := md["promotion"].(map[string]any); ok {
		k.MinRole, _ = p["minRole"].(string)
		k.AgentsPromote, _ = p["agentsMayPromote"].(bool)
	}
	rfs, _ := md["refFields"].([]any)
	for i, x := range rfs {
		m, ok := x.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%s: refFields[%d] is not an object", k.Coord, i)
		}
		rf := RefField{TargetKinds: stringList(m["targetKinds"])}
		rf.Path, _ = m["path"].(string)
		rf.Relation, _ = m["relation"].(string)
		ref, _ := m["ref"].(string)
		rf.Floating = ref == "floating"
		if rf.Path == "" || rf.Relation == "" {
			return nil, fmt.Errorf("%s: refFields[%d] needs path and relation", k.Coord, i)
		}
		k.RefFields = append(k.RefFields, rf)
	}
	return k, nil
}

// compiled returns the kind's metadataSchema or contentSchema, compiled
// once per Kind.
func (k *Kind) compiled(jc *jschema.Compiler, which string) (*jschema.Schema, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if s, ok := k.schemas[which]; ok {
		return s, nil
	}
	if err, ok := k.compErrs[which]; ok {
		return nil, err
	}
	doc := k.MetadataSchema
	if which == "contentSchema" {
		doc = k.ContentSchema
	}
	s, err := jc.Compile(doc, jschema.Options{KindDefinition: true})
	if k.schemas == nil {
		k.schemas, k.compErrs = map[string]*jschema.Schema{}, map[string]error{}
	}
	if err != nil {
		k.compErrs[which] = err
		return nil, err
	}
	k.schemas[which] = s
	return s, nil
}

func stringList(v any) []string {
	list, _ := v.([]any)
	var out []string
	for _, x := range list {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func number(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case uint64:
		return int(n), true
	case float64:
		return int(n), n == float64(int(n))
	}
	return 0, false
}

// Target is what a reference resolves to.
type Target struct {
	Coord       string // exact version coordinate it resolved to
	Kind        string // full kind coordinate
	Release     bool
	Metadata    map[string]any
	ContentType string
	Body        []byte
}

// Relation is a relation definition (the metadata of a relation entry).
type Relation struct {
	Name         string
	Scope        string // version, artifact, either
	SubjectKinds []string
	ObjectKinds  []string
	AllowCycles  bool
}

// ParseRelation reads a relation definition from a relation entry's
// artifactId and metadata.
func ParseRelation(name string, md map[string]any) *Relation {
	r := &Relation{Name: name, SubjectKinds: stringList(md["subjectKinds"]), ObjectKinds: stringList(md["objectKinds"])}
	r.Scope, _ = md["scope"].(string)
	r.AllowCycles, _ = md["allowCycles"].(bool)
	return r
}

// FieldText returns the text at a searchable field path of the metadata
// ("a.b", "a[]", "a[].b"), in document order. A list of strings at the
// end of the path contributes each string.
func FieldText(md map[string]any, path string) []string {
	var out []string
	for _, rv := range refValues(nonNil(md), strings.TrimSuffix(path, "[]")+"[]") {
		out = append(out, rv.value)
	}
	if len(out) == 0 {
		for _, rv := range refValues(nonNil(md), path) {
			out = append(out, rv.value)
		}
	}
	return out
}

// Registry is what validation reads from the store. Every lookup is
// limited to what the writer can see: invisible means nonexistent.
type Registry interface {
	// Resolve resolves a reference as written. An exact coordinate
	// (g:a:1.2.3 or g:a:1.2.3-SNAPSHOT) finds that version; a floating
	// one (g:a:1.x) the newest usable release in that major; an
	// artifact one (g:a) the newest usable release. ok is false when
	// nothing visible matches.
	Resolve(ctx context.Context, ref string) (t *Target, ok bool, err error)
	// Relation returns a relation definition by artifactId.
	Relation(ctx context.Context, name string) (r *Relation, ok bool, err error)
	// Reaches reports whether the artifact at from reaches the artifact
	// at to over edges of relation (both g:a), for the cycle check.
	Reaches(ctx context.Context, relation, from, to string) (bool, error)
	// KindIn returns the group holding a kind named name, other than the
	// entry being written (rule K1).
	KindIn(ctx context.Context, name string) (group string, ok bool, err error)
	// DatasetURIs returns the uri of every other dataset artifact's newest
	// version, keyed by g:a (rule D2).
	DatasetURIs(ctx context.Context, except string) (map[string]string, error)
}
