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
// reference resolves to the newest usable release in its major and is
// reported with the version it resolved to. Two paths that need different
// versions of one artifact are a conflict, reported with both paths. A
// reference to something missing, invisible, purged or (unless allowed)
// yanked fails the resolution.
func (s *Service) Resolve(ctx context.Context, p *Principal, coord string, opt ResolveOptions) (*Resolution, error) {
	db := s.st.DB
	v := newViewer(ctx, db, p)
	if !pinned(coord) {
		t, ok, err := (&reg{q: db, p: p}).Resolve(ctx, coord)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, notFound(coord)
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
	res := &Resolution{Root: root.coord()}
	type node struct {
		r   *row
		via []string
	}
	chosen := map[int64]node{root.artifactPK: {root, nil}}
	res.Entries = append(res.Entries, Resolved{Coord: root.coord(), Kind: root.kind, Status: root.status})
	queue := []node{{root, nil}}
	for len(queue) > 0 {
		n := queue[0]
		queue = queue[1:]
		edges, err := v.edgeRows(`
			SELECT rel.artifact_id, e.origin, e.source_field, e.object_coord, e.object_pk, e.object_version_pk
			FROM edge e JOIN artifact rel ON rel.pk = e.relation_pk
			WHERE e.subject_version_pk = ? AND e.origin = 'derived' ORDER BY e.pk`, n.r.pk)
		if err != nil {
			return nil, err
		}
		via := append(append([]string{}, n.via...), n.r.coord())
		for _, e := range edges {
			where := fmt.Sprintf("%s (%s of %s)", e.objectCoord, e.field, n.r.coord())
			var t *row
			floating := !pinned(e.objectCoord)
			if floating {
				target, ok, err := (&reg{q: db, p: p}).Resolve(ctx, e.objectCoord)
				if err != nil {
					return nil, err
				}
				if !ok {
					return nil, invalid("no usable release for "+where, nil)
				}
				pk, err := versionPK(ctx, db, target.Coord)
				if err != nil {
					return nil, err
				}
				if t, err = v.rowByPK(pk); err != nil {
					return nil, err
				}
				if skipped, err := newerYanked(ctx, db, t); err != nil {
					return nil, err
				} else if skipped != "" {
					res.Warnings = append(res.Warnings, fmt.Sprintf("%s resolved to %s: %s is yanked", where, t.coord(), skipped))
				}
			} else if e.otherVersion.Valid {
				if t, err = v.rowByPK(e.otherVersion.Int64); err != nil {
					return nil, err
				}
			}
			if t == nil {
				return nil, invalid(where+" does not exist", nil)
			}
			switch t.status {
			case "purged":
				by, err := v.name(t.purgedBy.Int64)
				if err != nil {
					return nil, err
				}
				return nil, invalid(fmt.Sprintf("%s was purged on %s by %s: %s", where, t.purgedAt.String, by, t.statusReason.String), nil)
			case "yanked":
				if !opt.AllowYanked {
					return nil, invalid(where+" is yanked; resolve with allowYanked to use it anyway", nil)
				}
				res.Warnings = append(res.Warnings, where+" is yanked")
			case "deprecated":
				msg := where + " is deprecated: " + t.statusReason.String
				if t.replacedBy.Valid {
					msg += "; use " + t.replacedBy.String
				}
				res.Warnings = append(res.Warnings, msg)
			}
			if have, ok := chosen[t.artifactPK]; ok {
				if have.r.pk != t.pk {
					return nil, &Error{Code: CodeConflict, Msg: fmt.Sprintf("version conflict on %s:%s: %s needs %s, %s needs %s",
						t.group, t.art, path(have.via, have.r), have.r.v, path(via, t), t.v)}
				}
				continue
			}
			chosen[t.artifactPK] = node{t, via}
			rv := Resolved{Coord: t.coord(), Kind: t.kind, Status: t.status, Via: via, Field: e.field}
			if floating {
				rv.Written = e.objectCoord
			}
			res.Entries = append(res.Entries, rv)
			queue = append(queue, node{t, via})
		}
	}
	return res, nil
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
