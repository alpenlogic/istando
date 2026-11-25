package validate

import (
	"context"
	"fmt"
	"strings"
)

// refValue is one reference found at a concrete metadata path.
type refValue struct {
	path  string // concrete, e.g. steps[2].ref
	value string
}

// refValues expands a refField path ("a.b", "a[]", "a[].b") over the
// metadata into concrete paths and their string values.
func refValues(md map[string]any, path string) []refValue {
	var out []refValue
	var walk func(v any, rest []string, at string)
	walk = func(v any, rest []string, at string) {
		if len(rest) == 0 {
			if s, ok := v.(string); ok {
				out = append(out, refValue{at, s})
			}
			return
		}
		seg := rest[0]
		name, each := strings.CutSuffix(seg, "[]")
		m, ok := v.(map[string]any)
		if !ok {
			return
		}
		child, ok := m[name]
		if !ok {
			return
		}
		p := join(at, name)
		if !each {
			walk(child, rest[1:], p)
			return
		}
		list, _ := child.([]any)
		for i, c := range list {
			walk(c, rest[1:], fmt.Sprintf("%s[%d]", p, i))
		}
	}
	walk(md, strings.Split(path, "."), "")
	return out
}

// artifactOf returns g:a of a coordinate (g:a, g:a:1.2.3, g:a:1.x).
func artifactOf(coord string) string {
	parts := strings.SplitN(coord, ":", 3)
	if len(parts) < 2 {
		return coord
	}
	return parts[0] + ":" + parts[1]
}

// releasing reports whether the entry is, or is becoming, a release:
// a release write, or a promotion (which may validate the SNAPSHOT as
// stored). Release rules (R2, G1's full SHA) and "missing is an error"
// follow it.
func releasing(e *Entry, m Mode) bool { return !e.Version.Snapshot || m == Promote }

// references are rules R1, R2 and R4 over the kind's reference fields and
// the envelope's related items. Derived edges go into the result.
func (v *Validator) references(ctx context.Context, e *Entry, k *Kind, m Mode, r *Result) error {
	release := releasing(e, m)
	for _, rf := range k.RefFields {
		for _, rv := range refValues(nonNil(e.Metadata), rf.Path) {
			obj, _, _ := strings.Cut(rv.value, "#") // a toolRef names a service
			path := join("metadata", rv.path)
			edge := Edge{Relation: rf.Relation, SourceField: rv.path, ObjectCoord: obj}
			t, ok, err := v.reg.Resolve(ctx, obj)
			if err != nil {
				return err
			}
			switch {
			case !ok:
				r.add(Issue{Layer: "3", Rule: "R1", Path: path, Msg: v.missing(ctx, obj), Warning: !release})
			case len(rf.TargetKinds) > 0 && !contains(rf.TargetKinds, t.Kind):
				// Not attached as the edge's target: R1 has rejected
				// the write, and R4 would only repeat it.
				r.add(Issue{Layer: "3", Rule: "R1", Path: path, Msg: fmt.Sprintf("%s is a %s; this field takes %s", obj, t.Kind, strings.Join(rf.TargetKinds, " or "))})
			case release && !t.Release:
				r.add(Issue{Layer: "3", Rule: "R2", Path: path, Msg: obj + " is a SNAPSHOT; a release references releases only"})
				edge.Target = t
			default:
				edge.Target = t
			}
			if err := v.edgeRules(ctx, e, edge, path, r); err != nil {
				return err
			}
			r.Edges = append(r.Edges, edge)
		}
	}
	for i, rel := range e.Related {
		path := fmt.Sprintf("related[%d]", i)
		t, ok, err := v.reg.Resolve(ctx, rel.Ref)
		if err != nil {
			return err
		}
		edge := Edge{Relation: rel.Relation, ObjectCoord: rel.Ref}
		if !ok {
			r.add(Issue{Layer: "3", Rule: "R1", Path: path + ".ref", Msg: v.missing(ctx, rel.Ref), Warning: !release})
		} else {
			edge.Target = t
		}
		if err := v.edgeRules(ctx, e, edge, path, r); err != nil {
			return err
		}
	}
	return nil
}

// Relate checks one manual edge added on its own (istando.relate): the
// target exists as the writer sees it, and the edge obeys rule R4. The
// result's single edge carries the target.
func (v *Validator) Relate(ctx context.Context, e *Entry, rel Related) (*Result, error) {
	r := &Result{}
	t, ok, err := v.reg.Resolve(ctx, rel.Ref)
	if err != nil {
		return nil, err
	}
	if !ok {
		r.add(Issue{Layer: "3", Rule: "R1", Path: "ref", Msg: v.missing(ctx, rel.Ref)})
		return r, nil
	}
	edge := Edge{Relation: rel.Relation, ObjectCoord: rel.Ref, Target: t}
	if err := v.edgeRules(ctx, e, edge, "relation", r); err != nil {
		return nil, err
	}
	r.Edges = append(r.Edges, edge)
	return r, nil
}

// edgeRules is R4: the relation exists, and the edge obeys its subject
// and object kinds and its cycle rule.
func (v *Validator) edgeRules(ctx context.Context, e *Entry, edge Edge, path string, r *Result) error {
	rel, ok, err := v.reg.Relation(ctx, edge.Relation)
	if err != nil {
		return err
	}
	if !ok {
		r.add(Issue{Layer: "3", Rule: "R4", Path: path, Msg: "no relation named " + edge.Relation})
		return nil
	}
	if len(rel.SubjectKinds) > 0 && !contains(rel.SubjectKinds, e.Kind) {
		r.add(Issue{Layer: "3", Rule: "R4", Path: path, Msg: fmt.Sprintf("%s edges can't start at a %s", rel.Name, e.Kind)})
	}
	if edge.Target == nil {
		return nil
	}
	if len(rel.ObjectKinds) > 0 && !contains(rel.ObjectKinds, edge.Target.Kind) {
		r.add(Issue{Layer: "3", Rule: "R4", Path: path, Msg: fmt.Sprintf("%s edges can't point at a %s", rel.Name, edge.Target.Kind)})
	}
	if rel.AllowCycles {
		return nil
	}
	self := e.GroupID + ":" + e.ArtifactID
	to := artifactOf(edge.Target.Coord)
	cycle := to == self
	if !cycle {
		if cycle, err = v.reg.Reaches(ctx, rel.Name, to, self); err != nil {
			return err
		}
	}
	if cycle {
		r.add(Issue{Layer: "3", Rule: "R4", Path: path, Msg: fmt.Sprintf("%s edge to %s would make a cycle", rel.Name, to)})
	}
	return nil
}

// SnapshotsOnly is implemented by a Registry that can tell a reference to
// an artifact (g:a or g:a:1.x) with no usable release, only SNAPSHOTs,
// from one to nothing at all.
type SnapshotsOnly interface {
	SnapshotsOnly(ctx context.Context, ref string) (bool, error)
}

// missing says why a reference resolved to nothing: an artifact with only
// SNAPSHOTs has "no release yet", anything else "does not exist".
func (v *Validator) missing(ctx context.Context, ref string) string {
	if so, ok := v.reg.(SnapshotsOnly); ok {
		if yes, err := so.SnapshotsOnly(ctx, ref); err == nil && yes {
			return ref + " has no release yet, only SNAPSHOTs"
		}
	}
	return ref + " does not exist"
}
