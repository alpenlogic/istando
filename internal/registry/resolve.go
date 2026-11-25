package registry

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// ResolveOptions shape a Resolve.
type ResolveOptions struct {
	// AllowYanked lets a pinned reference to a yanked release resolve,
	// with a warning (SPEC section 4).
	AllowYanked bool
}

// Resolved is one entry in a resolution.
type Resolved struct {
	Coord   string   // exact version
	Kind    string   //
	Status  string   // active, deprecated or yanked (with AllowYanked)
	Via     []string // the chain of coordinates from the root to here
	Field   string   // the reference field on the last link
	Written string   // the reference as written, when it was floating
}

// Resolution is the transitive closure of an entry's dependencies.
type Resolution struct {
	Root     string
	Entries  []Resolved // the root first, then breadth-first
	Warnings []string
}

// Resolve computes the closure of an entry over derived dependency edges
// (never manual ones), with exact versions (SPEC section 5). A floating
// reference resolves to the newest usable release in its major (among
// shared releases, when the entry making it is shared) and is reported
// with the version it resolved to. A reference to something
// missing, invisible, purged or (unless allowed) yanked fails the
// resolution.
//
// One artifact gets one version. A floating reference is satisfied by a
// usable release of that artifact already chosen in its major, and a
// version pinned elsewhere in the closure is preferred over the newest
// release when it is in the floating major, so adding a release never
// breaks an entry that didn't change. A conflict is two pins that
// differ, or a pin outside a floating reference's major; it names both
// paths.
func (s *Service) Resolve(ctx context.Context, p *Principal, coord string, opt ResolveOptions) (*Resolution, error) {
	db := s.st.DB
	v := newViewer(ctx, db, p)
	if !pinned(coord) {
		t, ok, err := (&reg{q: db, p: p}).Resolve(ctx, coord)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, noRelease(ctx, db, p, coord)
		}
		coord = t.Coord
	}
	root, err := exactRow(ctx, db, p, coord)
	if err != nil {
		return nil, err
	}
	if root.status == "purged" || (root.state == "release" && !root.releasedAt.Valid) {
		return nil, notFound(coord)
	}
	prefer := map[int64]choice{}
	for {
		res, repick, err := resolveOnce(ctx, v, root, opt, prefer)
		if repick == nil || err != nil {
			return res, err
		}
		if have, ok := prefer[repick.r.artifactPK]; ok {
			// Two pins inside one floating major: a pin-vs-pin conflict.
			return nil, conflict(have, repick.via, repick.r.coord())
		}
		prefer[repick.r.artifactPK] = *repick // start again, preferring the pinned version
	}
}

// choice is the version picked for an artifact, and how.
type choice struct {
	r     *row
	via   []string
	float string // the floating reference that picked it, if any
}

// usable is a finished release that floating resolution may pick.
func usable(r *row) bool {
	return r.released() && (r.status == "active" || r.status == "deprecated")
}

// satisfies reports whether release r meets floating reference coord
// (g:a:N.x: in major N; g:a: any major).
func satisfies(coord string, r *row) bool {
	_, _, vs, _ := splitCoord(coord)
	if major, ok := strings.CutSuffix(vs, ".x"); ok {
		return usable(r) && major == fmt.Sprint(r.v.Major)
	}
	return usable(r)
}

// resolveOnce walks the closure once. It returns a row to prefer and
// start again when a pinned reference meets a floating choice it could
// have satisfied.
func resolveOnce(ctx context.Context, v *viewer, root *row, opt ResolveOptions, prefer map[int64]choice) (*Resolution, *choice, error) {
	res := &Resolution{Root: root.coord()}
	chosen := map[int64]choice{root.artifactPK: {r: root}}
	res.Entries = append(res.Entries, Resolved{Coord: root.coord(), Kind: root.kind, Status: root.status})
	type node struct {
		r   *row
		via []string
	}
	queue := []node{{root, nil}}
	for len(queue) > 0 {
		n := queue[0]
		queue = queue[1:]
		edges, err := v.edgeRows(`
			SELECT rel.artifact_id, e.origin, e.source_field, e.object_coord, e.object_pk, e.object_version_pk
			FROM edge e JOIN artifact rel ON rel.pk = e.relation_pk
			WHERE e.subject_version_pk = ? AND e.origin = 'derived' ORDER BY e.pk`, n.r.pk)
		if err != nil {
			return nil, nil, err
		}
		via := append(append([]string{}, n.via...), n.r.coord())
		for _, e := range edges {
			where := fmt.Sprintf("%s (%s of %s)", e.objectCoord, e.field, n.r.coord())
			floating := !pinned(e.objectCoord)
			var t *row
			if floating {
				if e.other.Valid {
					if have, ok := chosen[e.other.Int64]; ok {
						if satisfies(e.objectCoord, have.r) {
							continue // the version already chosen will do
						}
						return nil, nil, conflict(have, via, e.objectCoord)
					}
					if pr, ok := prefer[e.other.Int64]; ok && satisfies(e.objectCoord, pr.r) {
						t = pr.r
					}
				}
				if t == nil {
					if t, err = v.targetFrom(n.r, e.objectCoord, e.other.Int64); err != nil {
						return nil, nil, err
					}
					if t == nil || !t.released() {
						return nil, nil, invalid("no usable release for "+where, nil)
					}
					if skipped, err := newerYanked(ctx, v.q, t); err != nil {
						return nil, nil, err
					} else if skipped != "" {
						res.Warnings = append(res.Warnings, fmt.Sprintf("%s resolved to %s: %s is yanked", where, t.coord(), skipped))
					}
				}
			} else if e.otherVersion.Valid {
				if t, err = v.rowByPK(e.otherVersion.Int64); err != nil {
					return nil, nil, err
				}
			}
			if t == nil {
				return nil, nil, invalid(where+" does not exist", nil)
			}
			if have, ok := chosen[t.artifactPK]; ok {
				switch {
				case have.r.pk == t.pk:
					continue
				case have.float != "" && satisfies(have.float, t):
					return nil, &choice{r: t, via: via}, nil // a pin the floating choice could have used
				}
				return nil, nil, conflict(have, via, t.coord())
			}
			if err := statusCheck(v, t, where, opt, res); err != nil {
				return nil, nil, err
			}
			if t.state == "snapshot" {
				res.Warnings = append(res.Warnings, where+" is a SNAPSHOT: it can still change")
			}
			c := choice{r: t, via: via}
			rv := Resolved{Coord: t.coord(), Kind: t.kind, Status: t.status, Via: via, Field: e.field}
			if floating {
				c.float, rv.Written = e.objectCoord, e.objectCoord
			}
			chosen[t.artifactPK] = c
			res.Entries = append(res.Entries, rv)
			queue = append(queue, node{t, via})
		}
	}
	return res, nil, nil
}

// statusCheck fails or warns on a dependency's status.
func statusCheck(v *viewer, t *row, where string, opt ResolveOptions, res *Resolution) error {
	switch t.status {
	case "purged":
		by, err := v.name(t.purgedBy.Int64)
		if err != nil {
			return err
		}
		return invalid(fmt.Sprintf("%s was purged on %s by %s: %s", where, t.purgedAt.String, by, t.statusReason.String), nil)
	case "yanked":
		if !opt.AllowYanked {
			return invalid(where+" is yanked; resolve with allowYanked to use it anyway", nil)
		}
		res.Warnings = append(res.Warnings, where+" is yanked")
	case "deprecated":
		msg := where + " is deprecated: " + t.statusReason.String
		if t.replacedBy.Valid {
			msg += "; use " + t.replacedBy.String
		}
		res.Warnings = append(res.Warnings, msg)
	}
	return nil
}

// conflict reports two paths that need different versions of one
// artifact.
func conflict(have choice, via []string, want string) error {
	return &Error{Code: CodeConflict, Msg: fmt.Sprintf("version conflict on %s:%s: %s needs %s, %s needs %s",
		have.r.group, have.r.art, path(have.via, have.r), have.r.v, strings.Join(via, " -> "), want)}
}

func path(via []string, end *row) string {
	if len(via) == 0 {
		return "the root"
	}
	return strings.Join(append(append([]string{}, via...), end.coord()), " -> ")
}

// newerYanked names a newer release in the same major that is yanked,
// which floating resolution skipped over to reach r.
func newerYanked(ctx context.Context, q querier, r *row) (string, error) {
	var major, minor, patch int64
	err := q.QueryRowContext(ctx, `
		SELECT major, minor, patch FROM version
		WHERE artifact_pk = ? AND state = 'release' AND status = 'yanked' AND major = ? AND (minor, patch) > (?, ?)
		ORDER BY minor DESC, patch DESC LIMIT 1`, r.artifactPK, r.v.Major, r.v.Minor, r.v.Patch).Scan(&major, &minor, &patch)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s:%s:%d.%d.%d", r.group, r.art, major, minor, patch), nil
}
