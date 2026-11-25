package registry

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"istando.dev/internal/syntax"
	"istando.dev/internal/validate"
	"istando.dev/internal/version"
)

// row is one version row with its artifact and kind.
type row struct {
	pk, artifactPK int64
	group, art     string
	kind           string // full kind coordinate
	kindArtifact   sql.NullInt64
	v              version.V
	state, status  string
	statusReason   sql.NullString
	replacedBy     sql.NullString
	shared         bool
	kindVersion    sql.NullInt64
	summary        sql.NullString
	contentType    sql.NullString
	metadata       sql.NullString
	content        []byte
	mac, macKeyID  string
	rev            int64
	createdBy      int64
	promotedBy     sql.NullInt64
	releasedAt     sql.NullString
	purgedBy       sql.NullInt64
	purgedAt       sql.NullString
}

func (r *row) coord() string { return r.group + ":" + r.art + ":" + r.v.String() }

// released is a finished release (its edges frozen).
func (r *row) released() bool { return r.state == "release" && r.releasedAt.Valid }

func (r *row) meta() (map[string]any, error) {
	if !r.metadata.Valid {
		return nil, nil
	}
	v, err := syntax.ParseJSON([]byte(r.metadata.String))
	if err != nil {
		return nil, fmt.Errorf("%s: stored metadata: %w", r.coord(), err)
	}
	m, _ := v.(map[string]any)
	return m, nil
}

const rowCols = `
	v.pk, a.pk, a.group_id, a.artifact_id,
	CASE WHEN a.kind_pk IS NULL THEN 'registry.kind:kind' ELSE ka.group_id || ':' || ka.artifact_id END, a.kind_pk,
	v.major, v.minor, v.patch, v.snapshot, v.state, v.status, v.status_reason, v.replaced_by, v.shared,
	v.kind_version_pk, v.summary, v.content_type, v.metadata, v.content, v.content_mac, v.mac_key_id, v.rev,
	v.created_by_pk, v.promoted_by_pk, v.released_at, v.purged_by_pk, v.purged_at
	FROM version v JOIN artifact a ON a.pk = v.artifact_pk LEFT JOIN artifact ka ON ka.pk = a.kind_pk`

// rowColsNoContent reads everything but the body, for listings.
var rowColsNoContent = strings.Replace(rowCols, "v.content,", "NULL,", 1)

func scanRow(sc interface{ Scan(...any) error }) (*row, error) {
	r := &row{}
	err := sc.Scan(&r.pk, &r.artifactPK, &r.group, &r.art, &r.kind, &r.kindArtifact,
		&r.v.Major, &r.v.Minor, &r.v.Patch, &r.v.Snapshot, &r.state, &r.status, &r.statusReason, &r.replacedBy, &r.shared,
		&r.kindVersion, &r.summary, &r.contentType, &r.metadata, &r.content, &r.mac, &r.macKeyID, &r.rev,
		&r.createdBy, &r.promotedBy, &r.releasedAt, &r.purgedBy, &r.purgedAt)
	return r, err
}

// splitCoord splits g:a or g:a:version.
func splitCoord(coord string) (group, art, ver string, ok bool) {
	parts := strings.Split(coord, ":")
	switch len(parts) {
	case 2:
		return parts[0], parts[1], "", parts[0] != "" && parts[1] != ""
	case 3:
		return parts[0], parts[1], parts[2], parts[0] != "" && parts[1] != "" && parts[2] != ""
	}
	return "", "", "", false
}

// exactRow loads the version at an exact coordinate, if p can see it.
// Purged versions are tombstones: they are returned, and callers decide.
func exactRow(ctx context.Context, q querier, p *Principal, coord string) (*row, error) {
	r, err := anyRow(ctx, q, coord)
	if err != nil {
		return nil, err
	}
	if ok, err := canSee(ctx, q, p, r.group, r.shared); err != nil {
		return nil, err
	} else if !ok {
		return nil, notFound(coord)
	}
	return r, nil
}

// anyRow loads the version at an exact coordinate whoever owns it, for
// admin operations that act across groups (share, purge).
func anyRow(ctx context.Context, q querier, coord string) (*row, error) {
	g, a, vs, ok := splitCoord(coord)
	if !ok || vs == "" {
		return nil, &Error{Code: CodeInvalid, Msg: fmt.Sprintf("%q is not a version coordinate (groupId:artifactId:version)", coord)}
	}
	v, err := version.Parse(vs)
	if err != nil {
		return nil, &Error{Code: CodeInvalid, Msg: err.Error()}
	}
	r, err := scanRow(q.QueryRowContext(ctx, `SELECT `+rowCols+`
		WHERE a.group_id = ? AND a.artifact_id = ? AND v.major = ? AND v.minor = ? AND v.patch = ? AND v.snapshot = ?`,
		g, a, v.Major, v.Minor, v.Patch, v.Snapshot))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, notFound(coord)
	}
	return r, err
}

// reg is the store-backed validate.Registry for one write, seen as the
// writer sees it.
type reg struct {
	ctx  context.Context
	q    querier
	p    *Principal
	self string // g:a of the entry being written
}

var _ validate.Registry = (*reg)(nil)

// Resolve finds what a reference points at: an exact version (SNAPSHOT or
// finished release), or for g:a:N.x and g:a the newest usable release
// (active or deprecated) in that major or overall.
// SnapshotsOnly reports whether a floating or artifact reference names an
// artifact the writer can see that has SNAPSHOTs but no usable release
// (in that major, for g:a:1.x).
func (r *reg) SnapshotsOnly(ctx context.Context, ref string) (bool, error) {
	g, a, vs, ok := splitCoord(ref)
	major, floating := strings.CutSuffix(vs, ".x")
	if !ok || (vs != "" && !floating) {
		return false, nil
	}
	visible, err := canSee(ctx, r.q, r.p, g, false)
	if err != nil || !visible {
		return false, err
	}
	where, args := "", []any{g, a}
	if floating {
		m, err := version.Parse(major + ".0.0")
		if err != nil {
			return false, nil
		}
		where, args = ` AND v.major = ?`, append(args, m.Major)
	}
	var n int
	err = r.q.QueryRowContext(ctx, `SELECT count(*) FROM version v JOIN artifact a ON a.pk = v.artifact_pk
		WHERE a.group_id = ? AND a.artifact_id = ? AND v.snapshot = 1 AND v.status <> 'purged'`+where, args...).Scan(&n)
	return n > 0, err
}

func (r *reg) Resolve(ctx context.Context, ref string) (*validate.Target, bool, error) {
	g, a, vs, ok := splitCoord(ref)
	if !ok {
		return nil, false, nil
	}
	visible, err := canSee(ctx, r.q, r.p, g, false)
	if err != nil {
		return nil, false, err
	}
	var row *row
	switch major, floating := strings.CutSuffix(vs, ".x"); {
	case vs == "" || floating:
		where := ""
		args := []any{g, a, visible}
		if floating {
			m, err := version.Parse(major + ".0.0")
			if err != nil {
				return nil, false, nil
			}
			where = ` AND v.major = ?`
			args = append(args, m.Major)
		}
		row, err = scanRow(r.q.QueryRowContext(ctx, `SELECT `+rowCols+`
			WHERE a.group_id = ? AND a.artifact_id = ? AND (? OR v.shared = 1)
			  AND v.state = 'release' AND v.released_at IS NOT NULL AND v.status IN ('active','deprecated')`+where+`
			ORDER BY v.major DESC, v.minor DESC, v.patch DESC LIMIT 1`, args...))
	default:
		v, perr := version.Parse(vs)
		if perr != nil {
			return nil, false, nil
		}
		row, err = scanRow(r.q.QueryRowContext(ctx, `SELECT `+rowCols+`
			WHERE a.group_id = ? AND a.artifact_id = ? AND (? OR v.shared = 1)
			  AND v.major = ? AND v.minor = ? AND v.patch = ? AND v.snapshot = ?
			  AND v.status <> 'purged' AND (v.state <> 'release' OR v.released_at IS NOT NULL)`,
			g, a, visible, v.Major, v.Minor, v.Patch, v.Snapshot))
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	md, err := row.meta()
	if err != nil {
		return nil, false, err
	}
	return &validate.Target{Coord: row.coord(), Kind: row.kind, Release: row.state == "release",
		Metadata: md, ContentType: row.contentType.String, Body: row.content}, true, nil
}

// Relation reads a relation definition: its newest release, or before
// bootstrap its newest SNAPSHOT.
func (r *reg) Relation(ctx context.Context, name string) (*validate.Relation, bool, error) {
	var md sql.NullString
	err := r.q.QueryRowContext(ctx, `
		SELECT v.metadata FROM version v JOIN artifact a ON a.pk = v.artifact_pk
		WHERE a.group_id = 'registry.relation' AND a.artifact_id = ? AND v.status IN ('active','deprecated')
		  AND (v.state <> 'release' OR v.released_at IS NOT NULL)
		ORDER BY v.state = 'release' DESC, v.major DESC, v.minor DESC, v.patch DESC LIMIT 1`, name).Scan(&md)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	v, err := syntax.ParseJSON([]byte(md.String))
	if err != nil {
		return nil, false, err
	}
	m, _ := v.(map[string]any)
	return validate.ParseRelation(name, m), true, nil
}

// Reaches walks edges of one relation, across all versions and manual
// edges, from artifact from to artifact to.
func (r *reg) Reaches(ctx context.Context, relation, from, to string) (bool, error) {
	fg, fa, _, ok1 := splitCoord(from)
	tg, ta, _, ok2 := splitCoord(to)
	if !ok1 || !ok2 {
		return false, nil
	}
	var found bool
	err := r.q.QueryRowContext(ctx, `
		WITH RECURSIVE walk(pk) AS (
		  SELECT pk FROM artifact WHERE group_id = ? AND artifact_id = ?
		  UNION
		  SELECT e.object_pk FROM edge e JOIN walk ON e.subject_pk = walk.pk
		  WHERE e.removed_at IS NULL AND e.object_pk IS NOT NULL
		    AND e.relation_pk = (SELECT pk FROM artifact WHERE group_id = 'registry.relation' AND artifact_id = ?)
		)
		SELECT EXISTS (SELECT 1 FROM walk JOIN artifact a ON a.pk = walk.pk WHERE a.group_id = ? AND a.artifact_id = ?)`,
		fg, fa, relation, tg, ta).Scan(&found)
	return found, err
}

// KindIn finds a kind named name in either kind group, other than the
// entry being written.
func (r *reg) KindIn(ctx context.Context, name string) (string, bool, error) {
	var g string
	err := r.q.QueryRowContext(ctx, `
		SELECT group_id FROM artifact
		WHERE group_id IN ('registry.kind','registry.kind.added') AND artifact_id = ? AND group_id || ':' || artifact_id <> ?
		ORDER BY group_id LIMIT 1`, name, r.self).Scan(&g)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return g, err == nil, err
}

// DatasetURIs returns the uri of each other visible dataset's newest
// version.
func (r *reg) DatasetURIs(ctx context.Context, except string) (map[string]string, error) {
	rows, err := r.q.QueryContext(ctx, `
		SELECT a.group_id, a.artifact_id, v.shared, v.metadata FROM version v JOIN artifact a ON a.pk = v.artifact_pk
		WHERE a.kind_pk = (SELECT pk FROM artifact WHERE group_id = 'registry.kind' AND artifact_id = 'dataset')
		  AND v.status <> 'purged' AND a.group_id || ':' || a.artifact_id <> ?
		ORDER BY a.pk, v.major DESC, v.minor DESC, v.patch DESC, v.snapshot`, except)
	if err != nil {
		return nil, err
	}
	type ds struct {
		g, a   string
		shared bool
		md     sql.NullString
	}
	var list []ds
	for rows.Next() {
		var d ds
		if err := rows.Scan(&d.g, &d.a, &d.shared, &d.md); err != nil {
			rows.Close()
			return nil, err
		}
		list = append(list, d)
	}
	rows.Close()
	out := map[string]string{}
	seen := map[string]bool{}
	for _, d := range list {
		key := d.g + ":" + d.a
		if seen[key] {
			continue
		}
		// The newest version the writer can see decides.
		if ok, err := canSee(ctx, r.q, r.p, d.g, d.shared); err != nil {
			return nil, err
		} else if !ok {
			continue
		}
		seen[key] = true
		v, err := syntax.ParseJSON([]byte(d.md.String))
		if err != nil {
			continue
		}
		m, _ := v.(map[string]any)
		if uri, ok := m["uri"].(string); ok {
			out[key] = uri
		}
	}
	return out, nil
}
