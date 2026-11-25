package registry

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"istando.dev/internal/validate"
)

// Entry is a stored version as a caller sees it, with its provenance and
// neighborhood (SPEC section 5: retrieval brings context with it).
type Entry struct {
	Coord        string
	ResolvedFrom string // the floating or artifact coordinate asked for, if any
	Name         string // the artifact's display name, if set
	Aliases      []string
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
	// Neighbors lists edges, not distinct entries: an entry reached by
	// two edges appears twice.
	Neighbors []Neighbor
	// Truncated is set when the neighborhood hit MaxEdgesPerList or
	// MaxNeighbors; search finds the rest.
	Truncated bool
	// Problems, on a SNAPSHOT, is what fails or warns if it is checked
	// now: a schema or reference that appeared or changed since it was
	// written can make a body that passed then fail now. Releases were
	// checked when promoted and are fixed.
	Problems []validate.Issue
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

// Neighborhood bounds: depth, edges listed per direction per entry, and
// edges in all.
const (
	MaxDepth        = 3
	MaxEdgesPerList = 50
	MaxNeighbors    = 500
)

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
			return nil, noRelease(ctx, db, p, coord)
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
	if e.Name, e.Aliases, err = artifactNames(ctx, db, r.artifactPK); err != nil {
		return nil, err
	}
	if e.Metadata, err = r.meta(); err != nil {
		return nil, err
	}
	if e.Tags, err = v.tags(r.pk); err != nil {
		return nil, err
	}
	if e.Neighbors, e.Truncated, err = v.neighborhood(r, depth); err != nil {
		return nil, err
	}
	if r.state == "snapshot" {
		if e.Problems, err = s.recheck(ctx, db, p, r, e.Tags); err != nil {
			return nil, err
		}
	}
	return e, nil
}

// recheck validates a stored SNAPSHOT again, as the reader sees the
// registry, and returns every issue (as warnings: nothing is refused).
func (s *Service) recheck(ctx context.Context, q querier, p *Principal, r *row, tags []string) ([]validate.Issue, error) {
	en, err := entryOf(r)
	if err != nil {
		return nil, err
	}
	en.Tags = tags
	k, err := s.kindDef(ctx, q, r.kindVersion.Int64)
	if err != nil {
		return nil, err
	}
	res, err := s.v.With(&reg{q: q, p: p, self: r.group + ":" + r.art}).Validate(ctx, en, k, validate.Write)
	if err != nil {
		return nil, err
	}
	if err := s.dropAllowed(ctx, q, r.pk, res); err != nil {
		return nil, err
	}
	for i := range res.Issues {
		res.Issues[i].Warning = true
	}
	return res.Issues, nil
}

func newViewer(ctx context.Context, q querier, p *Principal) *viewer {
	return &viewer{ctx: ctx, q: q, p: p, seen: map[string]bool{}, owners: map[string]string{}, names: map[int64]string{}, targets: map[string]*row{}}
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
func (v *viewer) neighborhood(start *row, depth int) (out []Neighbor, truncated bool, err error) {
	visited := map[int64]bool{start.pk: true}
	frontier := []*row{start}
	for d := 1; d <= depth && len(frontier) > 0; d++ {
		var next []*row
		for _, r := range frontier {
			ns, reached, cut, err := v.edgesOf(r, d)
			if err != nil {
				return nil, false, err
			}
			truncated = truncated || cut
			if room := MaxNeighbors - len(out); len(ns) > room {
				ns, truncated = ns[:room], true
			}
			out = append(out, ns...)
			if len(out) >= MaxNeighbors {
				return out, true, nil
			}
			for _, n := range reached {
				if !visited[n.pk] {
					visited[n.pk] = true
					next = append(next, n)
				}
			}
		}
		frontier = next
	}
	return out, truncated, nil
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
// manual edges), and the visible versions they reach, at most
// MaxEdgesPerList each way.
func (v *viewer) edgesOf(r *row, depth int) (out []Neighbor, reached []*row, truncated bool, err error) {
	outs, err := v.edgeRows(`
		SELECT rel.artifact_id, e.origin, ifnull(e.source_field, ''), e.object_coord, e.object_pk, e.object_version_pk
		FROM edge e JOIN artifact rel ON rel.pk = e.relation_pk
		WHERE e.removed_at IS NULL AND (e.subject_version_pk = ? OR (e.subject_version_pk IS NULL AND e.subject_pk = ?))
		ORDER BY e.pk LIMIT ?`, r.pk, r.artifactPK, MaxEdgesPerList+1)
	if err != nil {
		return nil, nil, false, err
	}
	if len(outs) > MaxEdgesPerList {
		outs, truncated = outs[:MaxEdgesPerList], true
	}
	for _, e := range outs {
		n := Neighbor{Depth: depth, From: r.coord(), Relation: e.relation, Direction: "out", Origin: e.origin, Field: e.field, Coord: e.objectCoord}
		var t *row
		switch {
		case e.otherVersion.Valid:
			t, err = v.rowByPK(e.otherVersion.Int64)
		case e.other.Valid:
			t, err = v.targetFrom(r, e.objectCoord, e.other.Int64)
		}
		if err != nil {
			return nil, nil, false, err
		}
		if t == nil {
			n.Dangling = true
			out = append(out, n)
			continue
		}
		if err := v.fill(&n, t); err != nil {
			return nil, nil, false, err
		}
		out = append(out, n)
		reached = append(reached, t)
	}
	ins, err := v.incoming(r)
	if err != nil {
		return nil, nil, false, err
	}
	count := 0
	for _, e := range ins {
		var s *row
		if e.otherVersion.Valid {
			s, err = v.rowByPK(e.otherVersion.Int64)
		} else {
			s, err = v.newestVisible(e.other.Int64)
		}
		if err != nil {
			return nil, nil, false, err
		}
		// Invisible subjects are absent; a promoted SNAPSHOT is
		// represented by its release.
		if s == nil || s.state == "promoted" || s.pk == r.pk {
			continue
		}
		if count == MaxEdgesPerList {
			truncated = true
			break
		}
		count++
		n := Neighbor{Depth: depth, From: r.coord(), Relation: e.relation, Direction: "in", Origin: e.origin, Field: e.field}
		if err := v.fill(&n, s); err != nil {
			return nil, nil, false, err
		}
		out = append(out, n)
		reached = append(reached, s)
	}
	return out, reached, truncated, nil
}

// targetFrom is what a floating or artifact reference made by subject
// stands for. A shared entry means the same thing to everyone, so its
// references resolve among shared releases only, whoever is looking;
// anything else resolves as the caller sees it (target).
func (v *viewer) targetFrom(subject *row, coord string, artifact int64) (*row, error) {
	if subject == nil || !subject.shared {
		return v.target(coord, artifact)
	}
	key := "shared\x00" + coord
	if t, ok := v.targets[key]; ok {
		return t, nil
	}
	t, err := newestShared(v.ctx, v.q, artifact, coord)
	if err != nil {
		return nil, err
	}
	v.targets[key] = t
	return t, nil
}

// newestShared is the newest shared, usable release of an artifact, in
// the major a floating coordinate names; nil if there is none.
func newestShared(ctx context.Context, q querier, art int64, coord string) (*row, error) {
	where, args := "", []any{art}
	if _, _, vs, _ := splitCoord(coord); strings.HasSuffix(vs, ".x") {
		where = ` AND v.major = ?`
		args = append(args, strings.TrimSuffix(vs, ".x"))
	}
	r, err := scanRow(q.QueryRowContext(ctx, `SELECT `+rowCols+`
		WHERE v.artifact_pk = ? AND v.shared = 1 AND v.state = 'release' AND v.released_at IS NOT NULL
		  AND v.status IN ('active','deprecated')`+where+`
		ORDER BY v.major DESC, v.minor DESC, v.patch DESC LIMIT 1`, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return r, err
}

// target is what a floating or artifact reference stands for now, as the
// caller sees it: the newest usable release in the major (g:a:N.x) or
// overall (g:a), or for an artifact with no usable release yet, its
// newest visible version. nil if nothing visible is there.
func (v *viewer) target(coord string, artifact int64) (*row, error) {
	if t, ok := v.targets[coord]; ok {
		return t, nil
	}
	var t *row
	target, ok, err := (&reg{q: v.q, p: v.p}).Resolve(v.ctx, coord)
	switch {
	case err != nil:
		return nil, err
	case ok:
		pk, err := versionPK(v.ctx, v.q, target.Coord)
		if err != nil {
			return nil, err
		}
		if t, err = v.rowByPK(pk); err != nil {
			return nil, err
		}
	case !pinned(coord) && !strings.HasSuffix(coord, ".x"):
		if t, err = v.newestVisible(artifact); err != nil {
			return nil, err
		}
	}
	v.targets[coord] = t
	return t, nil
}

// incoming lists the edges that point at r: pinned to it (a manual edge
// by its coordinate), or floating or artifact references that resolve to
// it as the caller sees them. A
// floating reference into a major is not a user of every version in it.
// A pinned reference whose version is gone dangles and points at nothing.
func (v *viewer) incoming(r *row) ([]edgeRow, error) {
	pinnedIn, err := v.edgeRows(`
		SELECT rel.artifact_id, e.origin, ifnull(e.source_field, ''), e.object_coord, e.subject_pk, e.subject_version_pk
		FROM edge e JOIN artifact rel ON rel.pk = e.relation_pk
		WHERE e.removed_at IS NULL AND e.object_version_pk = ? ORDER BY e.pk`, r.pk)
	if err != nil {
		return nil, err
	}
	loose, err := v.edgeRows(`
		SELECT rel.artifact_id, e.origin, ifnull(e.source_field, ''), e.object_coord, e.subject_pk, e.subject_version_pk
		FROM edge e JOIN artifact rel ON rel.pk = e.relation_pk
		WHERE e.removed_at IS NULL AND e.object_version_pk IS NULL AND e.object_pk = ? ORDER BY e.pk`, r.artifactPK)
	if err != nil {
		return nil, err
	}
	for _, e := range loose {
		if pinned(e.objectCoord) {
			// A manual edge is artifact-scoped, so its object version is
			// never filled in: match its coordinate. A derived pinned
			// edge with no version dangles.
			if e.origin == "manual" && e.objectCoord == r.coord() {
				pinnedIn = append(pinnedIn, e)
			}
			continue
		}
		var subject *row
		if e.otherVersion.Valid {
			subject = &row{}
			if err := v.q.QueryRowContext(v.ctx, `SELECT shared FROM version WHERE pk = ?`, e.otherVersion.Int64).Scan(&subject.shared); err != nil {
				return nil, err
			}
		}
		t, err := v.targetFrom(subject, e.objectCoord, r.artifactPK)
		if err != nil {
			return nil, err
		}
		if t != nil && t.pk == r.pk {
			pinnedIn = append(pinnedIn, e)
		}
	}
	return pinnedIn, nil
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

// noRelease is the not-found for a floating or artifact coordinate. When
// the artifact has SNAPSHOTs the caller can see, it says so and names
// them, so "not found" doesn't read as "doesn't exist".
func noRelease(ctx context.Context, q querier, p *Principal, coord string) error {
	g, a, _, ok := splitCoord(coord)
	if !ok {
		return notFound(coord)
	}
	if seen, err := canSee(ctx, q, p, g, false); err != nil {
		return err
	} else if !seen {
		return notFound(coord)
	}
	rows, err := q.QueryContext(ctx, `SELECT `+rowColsNoContent+`
		WHERE a.group_id = ? AND a.artifact_id = ? AND v.state = 'snapshot'
		ORDER BY v.major DESC, v.minor DESC, v.patch DESC`, g, a)
	if err != nil {
		return err
	}
	defer rows.Close()
	var snaps []string
	for rows.Next() {
		r, err := scanRow(rows)
		if err != nil {
			return err
		}
		snaps = append(snaps, r.coord())
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(snaps) == 0 {
		return notFound(coord)
	}
	return &Error{Code: CodeNotFound, Msg: fmt.Sprintf("%s has no usable release yet; its SNAPSHOTs: %s", coord, strings.Join(snaps, ", "))}
}
