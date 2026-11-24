package registry

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// Entry is a stored version as a caller sees it, with its provenance and
// neighborhood (SPEC section 5: retrieval brings context with it).
type Entry struct {
	Coord        string
	ResolvedFrom string // the floating or artifact coordinate asked for, if any
	Kind         string
	State        string // snapshot, promoted or release
	Status       string // active, deprecated, yanked, purged
	StatusReason string
	ReplacedBy   string
	Shared       bool
	Summary      string
	Tags         []string
	Metadata     map[string]any
	ContentType  string
	Body         []byte
	Rev          int64
	MAC          string
	Author       string
	Promoter     string
	ReleasedAt   string
	PurgedBy     string // tombstones only
	PurgedAt     string
	Neighbors    []Neighbor
}

// Neighbor is an entry one or more edges away.
type Neighbor struct {
	Depth     int
	From      string // the coordinate this edge hangs off
	Relation  string
	Direction string // out (From references it) or in (it references From)
	Origin    string // derived or manual
	Field     string // derived edges: the concrete reference field
	Coord     string // exact version; for a dangling reference, as written
	Dangling  bool   // nothing the caller can see is there
	Kind      string
	Summary   string
	Tags      []string
	Status    string
}

// GetOptions shape a Get.
type GetOptions struct {
	// Depth is how many edges out the neighborhood goes: 1 by default,
	// at most MaxDepth.
	Depth int
}

// MaxDepth bounds a neighborhood.
const MaxDepth = 3

// Get returns one version. coord is exact (g:a:1.2.3, g:a:1.2.3-SNAPSHOT),
// floating (g:a:1.x: the newest usable release in that major) or an
// artifact (g:a: its newest usable release). An exact lookup returns
// yanked and deprecated versions with their status, and a purged one as a
// tombstone with no content. Invisible means not found.
func (s *Service) Get(ctx context.Context, p *Principal, coord string, opt GetOptions) (*Entry, error) {
	depth := opt.Depth
	switch {
	case depth == 0:
		depth = 1
	case depth < 0 || depth > MaxDepth:
		return nil, invalid(fmt.Sprintf("depth must be between 1 and %d", MaxDepth), nil)
	}
	db := s.st.DB
	asked := ""
	if !pinned(coord) {
		t, ok, err := (&reg{q: db, p: p}).Resolve(ctx, coord)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, notFound(coord)
		}
		asked, coord = coord, t.Coord
	}
	r, err := exactRow(ctx, db, p, coord)
	if err != nil {
		return nil, err
	}
	if r.state == "release" && !r.releasedAt.Valid {
		return nil, notFound(coord) // mid-promotion
	}
	v := newViewer(ctx, db, p)
	e := &Entry{Coord: r.coord(), ResolvedFrom: asked, Kind: r.kind, State: r.state, Status: r.status,
		StatusReason: r.statusReason.String, ReplacedBy: r.replacedBy.String, Shared: r.shared,
		ContentType: r.contentType.String, Rev: r.rev, MAC: r.mac, ReleasedAt: r.releasedAt.String}
	if e.Author, err = v.name(r.createdBy); err != nil {
		return nil, err
	}
	if r.promotedBy.Valid {
		if e.Promoter, err = v.name(r.promotedBy.Int64); err != nil {
			return nil, err
		}
	}
	if r.status == "purged" {
		// A tombstone: who purged it, when and why; never the content.
		if e.PurgedBy, err = v.name(r.purgedBy.Int64); err != nil {
			return nil, err
		}
		e.PurgedAt = r.purgedAt.String
		return e, nil
	}
	e.Summary, e.Body = r.summary.String, r.content
	if e.Metadata, err = r.meta(); err != nil {
		return nil, err
	}
	if e.Tags, err = v.tags(r.pk); err != nil {
		return nil, err
	}
	e.Neighbors, err = v.neighborhood(r, depth)
	return e, err
}

func newViewer(ctx context.Context, q querier, p *Principal) *viewer {
	return &viewer{ctx: ctx, q: q, p: p, seen: map[string]bool{}, owners: map[string]string{}, names: map[int64]string{}}
}

func (v *viewer) name(pk int64) (string, error) {
	if n, ok := v.names[pk]; ok {
		return n, nil
	}
	var n string
	if err := v.q.QueryRowContext(v.ctx, `SELECT name FROM principal WHERE pk = ?`, pk).Scan(&n); err != nil {
		return "", err
	}
	v.names[pk] = n
	return n, nil
}

func (v *viewer) tags(vpk int64) ([]string, error) {
	c := []*candidate{{row: &row{pk: vpk}}}
	err := loadTags(v.ctx, v.q, c)
	return c[0].tags, err
}

// rowByPK loads a version row by pk, or nil if the caller can't see it.
func (v *viewer) rowByPK(pk int64) (*row, error) {
	r, err := scanRow(v.q.QueryRowContext(v.ctx, `SELECT `+rowColsNoContent+` WHERE v.pk = ?`, pk))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if ok, err := v.sees(r.group, r.shared); err != nil || !ok {
		return nil, err
	}
	return r, nil
}

// newestVisible is the version an artifact-scoped edge end stands for:
// the newest usable release the caller sees, else the newest version.
func (v *viewer) newestVisible(artifact int64) (*row, error) {
	rows, err := v.q.QueryContext(v.ctx, `SELECT `+rowColsNoContent+`
		WHERE v.artifact_pk = ? AND v.status <> 'purged' AND v.state <> 'promoted' AND (v.state <> 'release' OR v.released_at IS NOT NULL)
		ORDER BY v.state = 'release' AND v.status IN ('active','deprecated') DESC, v.major DESC, v.minor DESC, v.patch DESC, v.snapshot`, artifact)
	if err != nil {
		return nil, err
	}
	var list []*row
	for rows.Next() {
		r, err := scanRow(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		list = append(list, r)
	}
	rows.Close()
	for _, r := range list {
		if ok, err := v.sees(r.group, r.shared); err != nil {
			return nil, err
		} else if ok {
			return r, nil
		}
	}
	return nil, rows.Err()
}

// neighborhood walks edges breadth-first up to depth. What the caller
// can't see is absent: an incoming edge from an invisible entry is not
// listed, and an outgoing reference to one shows as dangling, with only
// the coordinate the entry's own fields already contain.
func (v *viewer) neighborhood(start *row, depth int) ([]Neighbor, error) {
	var out []Neighbor
	visited := map[int64]bool{start.pk: true}
	frontier := []*row{start}
	for d := 1; d <= depth && len(frontier) > 0; d++ {
		var next []*row
		for _, r := range frontier {
			ns, reached, err := v.edgesOf(r, d)
			if err != nil {
				return nil, err
			}
			out = append(out, ns...)
			for _, n := range reached {
				if !visited[n.pk] {
					visited[n.pk] = true
					next = append(next, n)
				}
			}
		}
		frontier = next
	}
	return out, nil
}

type edgeRow struct {
	relation, origin, field, objectCoord string
	other, otherVersion                  sql.NullInt64
}

func (v *viewer) edgeRows(query string, args ...any) ([]edgeRow, error) {
	rows, err := v.q.QueryContext(v.ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []edgeRow
	for rows.Next() {
		var e edgeRow
		if err := rows.Scan(&e.relation, &e.origin, &e.field, &e.objectCoord, &e.other, &e.otherVersion); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// edgesOf lists the edges out of and into one version (and its artifact's
// manual edges), and the visible versions they reach.
func (v *viewer) edgesOf(r *row, depth int) ([]Neighbor, []*row, error) {
	var out []Neighbor
	var reached []*row
	outs, err := v.edgeRows(`
		SELECT rel.artifact_id, e.origin, ifnull(e.source_field, ''), e.object_coord, e.object_pk, e.object_version_pk
		FROM edge e JOIN artifact rel ON rel.pk = e.relation_pk
		WHERE e.removed_at IS NULL AND (e.subject_version_pk = ? OR (e.subject_version_pk IS NULL AND e.subject_pk = ?))
		ORDER BY e.pk`, r.pk, r.artifactPK)
	if err != nil {
		return nil, nil, err
	}
	for _, e := range outs {
		n := Neighbor{Depth: depth, From: r.coord(), Relation: e.relation, Direction: "out", Origin: e.origin, Field: e.field, Coord: e.objectCoord}
		var t *row
		switch {
		case e.otherVersion.Valid:
			t, err = v.rowByPK(e.otherVersion.Int64)
		case e.other.Valid:
			// Floating or artifact reference: what it resolves to now.
			var tg *row
			if target, ok, rerr := (&reg{q: v.q, p: v.p}).Resolve(v.ctx, e.objectCoord); rerr != nil {
				err = rerr
			} else if ok {
				if pk, perr := versionPK(v.ctx, v.q, target.Coord); perr != nil {
					err = perr
				} else {
					tg, err = v.rowByPK(pk)
				}
			} else if !pinned(e.objectCoord) && !strings.Contains(e.objectCoord, ".x") {
				tg, err = v.newestVisible(e.other.Int64) // an artifact with no usable release yet
			}
			t = tg
		}
		if err != nil {
			return nil, nil, err
		}
		if t == nil {
			n.Dangling = true
			out = append(out, n)
			continue
		}
		if err := v.fill(&n, t); err != nil {
			return nil, nil, err
		}
		out = append(out, n)
		reached = append(reached, t)
	}
	ins, err := v.edgeRows(`
		SELECT rel.artifact_id, e.origin, ifnull(e.source_field, ''), e.object_coord, e.subject_pk, e.subject_version_pk
		FROM edge e JOIN artifact rel ON rel.pk = e.relation_pk
		WHERE e.removed_at IS NULL AND (e.object_version_pk = ? OR (e.object_version_pk IS NULL AND e.object_pk = ?))
		ORDER BY e.pk`, r.pk, r.artifactPK)
	if err != nil {
		return nil, nil, err
	}
	for _, e := range ins {
		var s *row
		if e.otherVersion.Valid {
			s, err = v.rowByPK(e.otherVersion.Int64)
		} else {
			s, err = v.newestVisible(e.other.Int64)
		}
		if err != nil {
			return nil, nil, err
		}
		// Invisible subjects are absent; a promoted SNAPSHOT is
		// represented by its release.
		if s == nil || s.state == "promoted" || s.pk == r.pk {
			continue
		}
		n := Neighbor{Depth: depth, From: r.coord(), Relation: e.relation, Direction: "in", Origin: e.origin, Field: e.field}
		if err := v.fill(&n, s); err != nil {
			return nil, nil, err
		}
		out = append(out, n)
		reached = append(reached, s)
	}
	return out, reached, nil
}

func (v *viewer) fill(n *Neighbor, r *row) error {
	n.Coord, n.Kind, n.Status = r.coord(), r.kind, r.status
	if r.status == "purged" {
		return nil
	}
	n.Summary = r.summary.String
	var err error
	n.Tags, err = v.tags(r.pk)
	return err
}
