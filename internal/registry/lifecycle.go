package registry

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"istando.dev/internal/canon"
	"istando.dev/internal/validate"
	"istando.dev/internal/version"
)

// Write is a SNAPSHOT as the caller sends it.
type Write struct {
	GroupID, ArtifactID, Version string
	Kind                         string // short name or full coordinate
	Summary                      string
	Tags                         []string
	Related                      []validate.Related
	Metadata                     map[string]any
	ContentType                  string // may be empty when the kind has one content type
	Body                         []byte
}

// Written is the outcome of a SNAPSHOT write.
type Written struct {
	Coord    string
	Rev      int64
	MAC      string           // content MAC of this revision
	Warnings []validate.Issue // what must be fixed before promotion
}

// Create writes a new SNAPSHOT. Releases are made only by Promote.
func (s *Service) Create(ctx context.Context, p *Principal, w Write) (*Written, error) {
	var out *Written
	err := s.st.Tx(ctx, func(tx *sql.Tx) error {
		v, err := version.Parse(w.Version)
		if err != nil {
			return invalid(err.Error(), nil)
		}
		if !v.Snapshot {
			return invalid(fmt.Sprintf("%s: new entries are SNAPSHOTs; a release is made only by promote", w.Version), nil)
		}
		kc, err := kindCoord(ctx, tx, w.Kind)
		if err != nil {
			return err
		}
		pin, kindArt, err := kindRelease(ctx, tx, kc)
		if err != nil {
			return err
		}
		k, err := s.kindDef(ctx, tx, pin)
		if err != nil {
			return err
		}
		if err := mayWrite(ctx, tx, p, w.GroupID, k); err != nil {
			return err
		}
		artPK, err := s.artifactFor(ctx, tx, w.GroupID, w.ArtifactID, kc, v)
		if err != nil {
			return err
		}
		e, err := entry(w, v, kc, k)
		if err != nil {
			return err
		}
		if err := mayWriteGenerated(p, w.GroupID, k, e.Metadata); err != nil {
			return err
		}
		res, err := s.check(ctx, tx, p, e, k, 0, validate.Write)
		if err != nil {
			return err
		}
		if artPK == 0 {
			r, err := tx.ExecContext(ctx, `INSERT INTO artifact (group_id, artifact_id, kind_pk, created_by_pk) VALUES (?, ?, ?, ?)`,
				e.GroupID, e.ArtifactID, kindArt, p.PK)
			if err != nil {
				return err
			}
			if artPK, err = r.LastInsertId(); err != nil {
				return err
			}
		}
		meta, sum, keyID, err := s.sums(e)
		if err != nil {
			return err
		}
		r, err := tx.ExecContext(ctx, `
			INSERT INTO version (artifact_pk, major, minor, patch, snapshot, state, kind_version_pk,
			                     summary, content_type, metadata, content, content_mac, mac_key_id, created_by_pk)
			VALUES (?, ?, ?, ?, 1, 'snapshot', ?, ?, ?, ?, ?, ?, ?, ?)`,
			artPK, v.Major, v.Minor, v.Patch, pin, nullString(e.Summary), e.ContentType, meta, body(e.Body), sum, keyID, p.PK)
		if err != nil {
			return err
		}
		vpk, err := r.LastInsertId()
		if err != nil {
			return err
		}
		if err := s.writeSnapshot(ctx, tx, p, artPK, vpk, 1, e, k, res, meta, sum, keyID); err != nil {
			return err
		}
		if err := resolveDangling(ctx, tx, e.GroupID, e.ArtifactID, v, artPK, vpk); err != nil {
			return err
		}
		if err := audit(ctx, tx, p.PK, p.actingFor(), "snapshot.create", e.Coord(), map[string]any{"rev": 1, "macKeyId": keyID}); err != nil {
			return err
		}
		out = &Written{Coord: e.Coord(), Rev: 1, MAC: sum, Warnings: res.Issues}
		return nil
	})
	return out, err
}

// artifactFor checks that a new SNAPSHOT fits its artifact: the kind is
// fixed for the artifact's life, and a version number is never reused,
// not even after a purge. It returns 0 for a new artifact.
func (s *Service) artifactFor(ctx context.Context, tx *sql.Tx, group, art, kind string, v version.V) (int64, error) {
	var pk int64
	var have string
	err := tx.QueryRowContext(ctx, `
		SELECT a.pk, CASE WHEN a.kind_pk IS NULL THEN 'registry.kind:kind' ELSE ka.group_id || ':' || ka.artifact_id END
		FROM artifact a LEFT JOIN artifact ka ON ka.pk = a.kind_pk WHERE a.group_id = ? AND a.artifact_id = ?`,
		group, art).Scan(&pk, &have)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if have != kind {
		return 0, invalid(fmt.Sprintf("%s:%s is a %s; an artifact's kind is fixed", group, art, have), nil)
	}
	// A purged version says so: there is nothing left to update.
	var used int
	var purgedAt, purgedBy sql.NullString
	if err := tx.QueryRowContext(ctx, `
		SELECT count(*), max(v.purged_at), max(pp.name) FROM version v
		LEFT JOIN principal pp ON pp.pk = v.purged_by_pk
		WHERE v.artifact_pk = ? AND v.major = ? AND v.minor = ? AND v.patch = ?`,
		pk, v.Major, v.Minor, v.Patch).Scan(&used, &purgedAt, &purgedBy); err != nil {
		return 0, err
	}
	switch {
	case purgedAt.Valid:
		return 0, &Error{Code: CodeConflict, Msg: fmt.Sprintf("%s:%s:%d.%d.%d was purged on %s by %s, and a version number is never reused; pick a new number",
			group, art, v.Major, v.Minor, v.Patch, purgedAt.String, purgedBy.String)}
	case used > 0:
		return 0, &Error{Code: CodeConflict, Msg: fmt.Sprintf("%s:%s already has version %d.%d.%d (as a SNAPSHOT or release); update it or pick a new number",
			group, art, v.Major, v.Minor, v.Patch)}
	}
	return pk, nil
}

// Update writes a new revision of a SNAPSHOT. baseRev is the revision the
// caller edited; if the SNAPSHOT has moved on since, the update is
// rejected.
func (s *Service) Update(ctx context.Context, p *Principal, coord string, baseRev int64, w Write) (*Written, error) {
	var out *Written
	err := s.st.Tx(ctx, func(tx *sql.Tx) error {
		r, err := exactRow(ctx, tx, p, coord)
		if err != nil {
			return err
		}
		if err := writable(r); err != nil {
			return err
		}
		for _, f := range []struct{ got, want string }{{w.GroupID, r.group}, {w.ArtifactID, r.art}, {w.Version, r.v.String()}} {
			if f.got != "" && f.got != f.want {
				return invalid(fmt.Sprintf("the body names %s; an update can't move an entry (it is %s)", f.got, coord), nil)
			}
		}
		if w.Kind != "" {
			kc, err := kindCoord(ctx, tx, w.Kind)
			if err != nil {
				return err
			}
			if kc != r.kind {
				return invalid(fmt.Sprintf("%s is a %s; an artifact's kind is fixed", coord, r.kind), nil)
			}
		}
		pin, _, err := kindRelease(ctx, tx, r.kind)
		if err != nil {
			return err
		}
		k, err := s.kindDef(ctx, tx, pin)
		if err != nil {
			return err
		}
		if err := mayWrite(ctx, tx, p, r.group, k); err != nil {
			return err
		}
		if baseRev != r.rev {
			return &Error{Code: CodeConflict, Msg: fmt.Sprintf("%s is at revision %d, not %d; fetch it and apply your change again", coord, r.rev, baseRev)}
		}
		w.GroupID, w.ArtifactID = r.group, r.art
		e, err := entry(w, r.v, r.kind, k)
		if err != nil {
			return err
		}
		// A generated file stays its generator's: neither the new nor
		// the stored revision may name a generator unless p is it.
		old, err := r.meta()
		if err != nil {
			return err
		}
		if err := mayWriteGenerated(p, r.group, k, e.Metadata); err != nil {
			return err
		}
		if err := mayWriteGenerated(p, r.group, k, old); err != nil {
			return err
		}
		res, err := s.check(ctx, tx, p, e, k, r.pk, validate.Write)
		if err != nil {
			return err
		}
		meta, sum, keyID, err := s.sums(e)
		if err != nil {
			return err
		}
		// The new revision re-pins the newest kind release: it is
		// validated against that kind.
		u, err := tx.ExecContext(ctx, `
			UPDATE version SET summary = ?, content_type = ?, metadata = ?, content = ?, content_mac = ?, mac_key_id = ?,
			                   kind_version_pk = ?, rev = rev + 1
			WHERE pk = ? AND rev = ? AND state = 'snapshot'`,
			nullString(e.Summary), e.ContentType, meta, body(e.Body), sum, keyID, pin, r.pk, baseRev)
		if err != nil {
			return err
		}
		if n, _ := u.RowsAffected(); n != 1 {
			return &Error{Code: CodeConflict, Msg: coord + " changed during the update; try again"}
		}
		rev := baseRev + 1
		if err := s.writeSnapshot(ctx, tx, p, r.artifactPK, r.pk, rev, e, k, res, meta, sum, keyID); err != nil {
			return err
		}
		if err := audit(ctx, tx, p.PK, p.actingFor(), "snapshot.update", coord, map[string]any{"rev": rev, "macKeyId": keyID}); err != nil {
			return err
		}
		out = &Written{Coord: coord, Rev: rev, MAC: sum, Warnings: res.Issues}
		return nil
	})
	return out, err
}

// writable refuses changes to anything but a live SNAPSHOT.
func writable(r *row) error {
	switch {
	case r.status == "purged":
		return notFound(r.coord())
	case r.state == "promoted":
		return &Error{Code: CodeConflict, Msg: fmt.Sprintf("%s was promoted to %s; released content is immutable, so start a new SNAPSHOT", r.coord(), r.v.Release())}
	case r.state != "snapshot":
		return &Error{Code: CodeConflict, Msg: r.coord() + " is a release; released content is immutable"}
	}
	return nil
}

// entry builds the validation entry for a write.
func entry(w Write, v version.V, kind string, k *validate.Kind) (*validate.Entry, error) {
	ct := w.ContentType
	if ct == "" {
		if len(k.ContentTypes) != 1 {
			return nil, invalid(fmt.Sprintf("%s takes %s; say which with contentType", kind, strings.Join(k.ContentTypes, " or ")), nil)
		}
		ct = k.ContentTypes[0]
	}
	return &validate.Entry{GroupID: w.GroupID, ArtifactID: w.ArtifactID, Version: v, Kind: kind,
		Summary: w.Summary, Tags: w.Tags, Related: w.Related, Metadata: w.Metadata,
		ContentType: ct, Body: w.Body}, nil
}

// entryOf rebuilds the validation entry of a stored version.
func entryOf(r *row) (*validate.Entry, error) {
	md, err := r.meta()
	if err != nil {
		return nil, err
	}
	return &validate.Entry{GroupID: r.group, ArtifactID: r.art, Version: r.v, Kind: r.kind,
		Summary: r.summary.String, Metadata: md, ContentType: r.contentType.String, Body: r.content}, nil
}

// generatedBy is the generator an entry's metadata names, if any: such an
// entry is a generated file (rule T1), whatever its kind's minRole.
func generatedBy(md map[string]any) string {
	g, _ := md["generator"].(string)
	return strings.TrimSpace(g)
}

// mayWriteGenerated is rule T1 for one entry: a generated file (its
// metadata names a generator) is written only by a system principal
// granted generate:<kind> in the group, so hand edits can't pass for
// generated output. Kinds whose minRole is generator already require it.
func mayWriteGenerated(p *Principal, group string, k *validate.Kind, md map[string]any) error {
	if k.MinRole == "generator" || generatedBy(md) == "" {
		return nil
	}
	covered, _ := p.writesIn(group)
	if p.Type != System || !p.has("generate:"+k.Name) || !covered {
		return &Error{Code: CodeForbidden, Msg: fmt.Sprintf("T1: this %s names a generator, so it is written only by a system principal granted generate:%s in %s; leave generator unset for a hand-written file", k.Name, k.Name, group)}
	}
	return nil
}

// mayWrite is the write half of rules R6 and T1.
func mayWrite(ctx context.Context, q querier, p *Principal, group string, k *validate.Kind) error {
	if k.MinRole == "generator" {
		// T1: generated kinds are written by their generator only.
		covered, _ := p.writesIn(group)
		if p.Type != System || !p.has("generate:"+k.Name) || !covered {
			return &Error{Code: CodeForbidden, Msg: fmt.Sprintf("T1: %s entries are written only by a system principal granted generate:%s in %s", k.Name, k.Name, group)}
		}
		return nil
	}
	if systemGroup(group) {
		if p.Type == Agent && p.User.Admin {
			return &Error{Code: CodeNeedsUser, Msg: "kinds and relations are written by an admin in person",
				NeedsUser: &NeedsUser{Action: "write in " + group, Confirmers: []string{p.User.Name}}}
		}
		if p.Type != User || !p.Admin {
			return &Error{Code: CodeForbidden, Msg: fmt.Sprintf("R6: %s is a system group; only an admin, in person, writes kinds and relations", group)}
		}
		return nil
	}
	r, err := writeRole(ctx, q, p, group)
	if err != nil {
		return err
	}
	if r < roleMember {
		return &Error{Code: CodeForbidden, Msg: fmt.Sprintf("R6: %s may not write in %s (not its owner or a member of the owning team)", p.Name, group)}
	}
	return nil
}

// check runs validation layers 1-3 for a write or promotion, removes
// scanner hits an admin approved for this version, and adds the audience
// rule (R5). A rejected result becomes an invalid error.
func (s *Service) check(ctx context.Context, tx *sql.Tx, p *Principal, e *validate.Entry, k *validate.Kind, versionPK int64, m validate.Mode) (*validate.Result, error) {
	res, err := s.v.With(&reg{q: tx, p: p, self: e.GroupID + ":" + e.ArtifactID}).Validate(ctx, e, k, m)
	if err != nil {
		return nil, err
	}
	if err := s.dropAllowed(ctx, tx, versionPK, res); err != nil {
		return nil, err
	}
	refs := make([]ref, 0, len(res.Edges)+len(e.Related))
	for _, d := range res.Edges {
		refs = append(refs, ref{path: "metadata." + d.SourceField, coord: d.ObjectCoord, target: d.Target})
	}
	view := &reg{q: tx, p: p}
	for i, rel := range e.Related {
		t, ok, err := view.Resolve(ctx, rel.Ref)
		if err != nil {
			return nil, err
		}
		if ok {
			refs = append(refs, ref{path: fmt.Sprintf("related[%d].ref", i), coord: rel.Ref, target: t})
		}
	}
	issues, err := audience(ctx, tx, e.GroupID, refs)
	if err != nil {
		return nil, err
	}
	res.Issues = append(res.Issues, issues...)
	if m == validate.Promote && strings.TrimSpace(e.Summary) == "" {
		res.Issues = append(res.Issues, validate.Issue{Layer: "4", Rule: "gate.summary", Path: "summary", Msg: "a release needs a summary"})
	}
	if !res.OK(m) {
		what := "the write"
		if m == validate.Promote {
			what = "promotion"
		}
		return nil, invalid(fmt.Sprintf("%s: %s is rejected", e.Coord(), what), res.Issues)
	}
	return res, nil
}

// dropAllowed removes R3 findings for spans an admin approved on this
// version (scan_allow). A marker matches a hit on the same field and rule
// whose span has the marker's MAC under the marker's own key.
func (s *Service) dropAllowed(ctx context.Context, tx querier, versionPK int64, res *validate.Result) error {
	if versionPK == 0 || len(res.Hits) == 0 {
		return nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT field_path, rule, span_mac, mac_key_id FROM scan_allow WHERE version_pk = ?`, versionPK)
	if err != nil {
		return err
	}
	type marker struct{ path, rule, sum, keyID string }
	var markers []marker
	for rows.Next() {
		var m marker
		if err := rows.Scan(&m.path, &m.rule, &m.sum, &m.keyID); err != nil {
			rows.Close()
			return err
		}
		markers = append(markers, m)
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(markers) == 0 {
		return err
	}
	type at struct {
		path, rule string
		offset     int
	}
	allowed := map[at]bool{}
	hits := res.Hits[:0]
	for _, h := range res.Hits {
		ok := slices.ContainsFunc(markers, func(m marker) bool {
			return m.path == h.Path && m.rule == h.Rule && h.MatchesMAC(s.keys, m.keyID, m.sum)
		})
		if ok {
			allowed[at{h.Path, h.Rule, h.Offset}] = true
		} else {
			hits = append(hits, h)
		}
	}
	res.Hits = hits
	res.Issues = slices.DeleteFunc(res.Issues, func(i validate.Issue) bool {
		return i.Rule == "R3" && allowed[at{i.Path, i.Scanner, i.Offset}]
	})
	return nil
}

// ref is one reference an entry makes, for rule R5: a reference field, a
// related item or a deprecation's replacement.
type ref struct {
	path, coord string
	target      *validate.Target
}

// audience is rule R5: everyone who can see the entry can see what it
// references. A personal entry may reference what its owner sees; a team
// entry, its own team's entries; a system entry, system entries. Shared
// releases and system entries are visible to everyone.
func audience(ctx context.Context, q querier, group string, refs []ref) ([]validate.Issue, error) {
	var issues []validate.Issue
	o, ok, err := ownerOf(ctx, q, group)
	if err != nil || !ok {
		return nil, err
	}
	for _, e := range refs {
		if e.target == nil {
			continue
		}
		tg, ta, tv, _ := splitCoord(e.target.Coord)
		if systemGroup(tg) {
			continue
		}
		v, _ := version.Parse(tv)
		var shared bool
		if err := q.QueryRowContext(ctx, `
			SELECT v.shared FROM version v JOIN artifact a ON a.pk = v.artifact_pk
			WHERE a.group_id = ? AND a.artifact_id = ? AND v.major = ? AND v.minor = ? AND v.patch = ? AND v.snapshot = ?`,
			tg, ta, v.Major, v.Minor, v.Patch, v.Snapshot).Scan(&shared); err != nil {
			return nil, err
		}
		if shared {
			continue
		}
		to, _, err := ownerOf(ctx, q, tg)
		if err != nil {
			return nil, err
		}
		var visible bool
		switch {
		case o.system:
			visible = false
		case o.team != 0:
			visible = to.team == o.team
		default:
			u := &Principal{PK: o.user, Type: User}
			r, err := role(ctx, q, u, tg)
			if err != nil {
				return nil, err
			}
			visible = r > roleNone
		}
		if !visible {
			issues = append(issues, validate.Issue{Layer: "3", Rule: "R5", Path: e.path,
				Msg: fmt.Sprintf("%s is not visible to everyone who can see %s", e.coord, group)})
		}
	}
	return issues, nil
}

// sums returns the entry's canonical metadata and content MAC.
func (s *Service) sums(e *validate.Entry) (meta, sum, keyID string, err error) {
	md := e.Metadata
	if md == nil {
		md = map[string]any{}
	}
	b, err := canon.JSON(md)
	if err != nil {
		return "", "", "", invalid(err.Error(), nil)
	}
	in, err := canon.MACInput(md, e.Summary, e.Body)
	if err != nil {
		return "", "", "", invalid(err.Error(), nil)
	}
	sum, keyID = s.keys.Sum(in)
	return string(b), sum, keyID, nil
}

// writeSnapshot writes what follows from a SNAPSHOT revision: the
// revision row, tags, derived edges, manual edges and search text.
func (s *Service) writeSnapshot(ctx context.Context, tx *sql.Tx, p *Principal, artPK, vpk, rev int64, e *validate.Entry,
	k *validate.Kind, res *validate.Result, meta, sum, keyID string) error {
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO revision (version_pk, rev, metadata, content, content_mac, mac_key_id, actor_pk, on_behalf_of_pk)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, vpk, rev, meta, body(e.Body), sum, keyID, p.PK, p.actingFor()); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM tag WHERE version_pk = ?`, vpk); err != nil {
		return err
	}
	for _, t := range e.Tags {
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO tag (version_pk, tag) VALUES (?, ?)`, vpk, t); err != nil {
			return err
		}
	}
	// Derived edges always match the fields: regenerated on every write.
	if _, err := tx.ExecContext(ctx, `DELETE FROM edge WHERE subject_version_pk = ? AND origin = 'derived'`, vpk); err != nil {
		return err
	}
	for _, d := range res.Edges {
		if err := insertEdge(ctx, tx, d.Relation, d.SourceField, artPK, vpk, d.ObjectCoord, d.Target, p.PK); err != nil {
			return err
		}
	}
	if err := s.manualEdges(ctx, tx, p, artPK, e); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM search_text WHERE version_pk = ?`, vpk); err != nil {
		return err
	}
	names, err := namesText(ctx, tx, artPK)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO search_text (version_pk, group_id, artifact_id, summary, fields, names) VALUES (?, ?, ?, ?, ?, ?)`,
		vpk, e.GroupID, e.ArtifactID, nullString(e.Summary), nullString(searchFields(e, k)), names)
	return err
}

// manualEdges adds the envelope's related items as manual, artifact-scoped
// edges. Existing ones are kept; removing one is unrelate's job. A
// supersedes edge needs what deprecating its object needs (maySupersede).
func (s *Service) manualEdges(ctx context.Context, tx *sql.Tx, p *Principal, artPK int64, e *validate.Entry) error {
	for _, rel := range e.Related {
		t, ok, err := (&reg{q: tx, p: p}).Resolve(ctx, rel.Ref)
		if err != nil {
			return err
		}
		if !ok {
			t = nil
		}
		if rel.Relation == "supersedes" {
			if err := s.maySupersede(ctx, tx, p, rel.Ref, false); err != nil {
				return err
			}
		}
		var n int
		if err := tx.QueryRowContext(ctx, `
			SELECT count(*) FROM edge WHERE origin = 'manual' AND removed_at IS NULL AND subject_pk = ? AND object_coord = ?
			  AND relation_pk = (SELECT pk FROM artifact WHERE group_id = 'registry.relation' AND artifact_id = ?)`,
			artPK, rel.Ref, rel.Relation).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			continue
		}
		if err := insertEdge(ctx, tx, rel.Relation, "", artPK, 0, rel.Ref, t, p.PK); err != nil {
			return err
		}
	}
	return nil
}

// insertEdge writes one edge. sourceField is empty for a manual edge, and
// subjectVersion 0 makes it artifact-scoped. The object is stored as the
// coordinate text; its rows are filled in when the target exists. A
// floating or artifact reference resolves to the artifact only.
func insertEdge(ctx context.Context, tx *sql.Tx, relation, sourceField string, subject, subjectVersion int64,
	objectCoord string, target *validate.Target, by int64) error {
	var objArt, objVer any
	if target != nil {
		g, a, _, _ := splitCoord(target.Coord)
		var pk int64
		if err := tx.QueryRowContext(ctx, `SELECT pk FROM artifact WHERE group_id = ? AND artifact_id = ?`, g, a).Scan(&pk); err != nil {
			return err
		}
		objArt = pk
		if subjectVersion != 0 && pinned(objectCoord) {
			if vpk, err := versionPK(ctx, tx, target.Coord); err != nil {
				return err
			} else {
				objVer = vpk
			}
		}
	}
	if target == nil {
		// Nothing resolved (say, only SNAPSHOTs so far), but the artifact
		// may exist: attach to it now, as resolveDangling would on its
		// next version, so reads resolve it the same way every time.
		// Reads check visibility themselves.
		if g, a, _, ok := splitCoord(objectCoord); ok {
			var pk int64
			err := tx.QueryRowContext(ctx, `SELECT pk FROM artifact WHERE group_id = ? AND artifact_id = ?`, g, a).Scan(&pk)
			switch {
			case err == nil:
				objArt = pk
			case !errors.Is(err, sql.ErrNoRows):
				return err
			}
		}
	}
	origin, field, subjVer := "derived", any(sourceField), any(subjectVersion)
	if sourceField == "" {
		origin, field = "manual", nil
	}
	if subjectVersion == 0 {
		subjVer = nil
	}
	_, err := tx.ExecContext(ctx, `
		INSERT INTO edge (relation_pk, origin, source_field, subject_pk, subject_version_pk, object_coord, object_pk, object_version_pk, added_by_pk)
		VALUES ((SELECT pk FROM artifact WHERE group_id = 'registry.relation' AND artifact_id = ?), ?, ?, ?, ?, ?, ?, ?, ?)`,
		relation, origin, field, subject, subjVer, objectCoord, objArt, objVer, by)
	return err
}

// pinned reports whether a reference names an exact version.
func pinned(coord string) bool {
	_, _, v, ok := splitCoord(coord)
	return ok && v != "" && !strings.HasSuffix(v, ".x")
}

func versionPK(ctx context.Context, q querier, coord string) (int64, error) {
	g, a, vs, _ := splitCoord(coord)
	v, err := version.Parse(vs)
	if err != nil {
		return 0, err
	}
	var pk int64
	err = q.QueryRowContext(ctx, `
		SELECT v.pk FROM version v JOIN artifact a ON a.pk = v.artifact_pk
		WHERE a.group_id = ? AND a.artifact_id = ? AND v.major = ? AND v.minor = ? AND v.patch = ? AND v.snapshot = ?`,
		g, a, v.Major, v.Minor, v.Patch, v.Snapshot).Scan(&pk)
	return pk, err
}

// resolveDangling fills in edges that were waiting for this artifact or
// version (SPEC section 5: a SNAPSHOT may reference something not yet
// written).
func resolveDangling(ctx context.Context, tx *sql.Tx, group, art string, v version.V, artPK, vpk int64) error {
	ga := group + ":" + art
	if _, err := tx.ExecContext(ctx, `UPDATE edge SET object_pk = ? WHERE object_pk IS NULL AND (object_coord = ? OR object_coord LIKE ?)`,
		artPK, ga, ga+":%"); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE edge SET object_version_pk = ? WHERE object_coord = ? AND object_version_pk IS NULL AND subject_version_pk IS NOT NULL`,
		vpk, ga+":"+v.String())
	return err
}

// AttachEdges attaches every edge still waiting for an artifact that now
// exists, the way insertEdge does when it is written. Edges written
// before insertEdge did that (to artifacts that had only SNAPSHOTs) stayed
// dangling until the target's next version; the server runs this at
// start. It returns how many edges it attached.
func (s *Service) AttachEdges(ctx context.Context) (int64, error) {
	var n int64
	err := s.st.Tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE edge SET object_pk = (
			  SELECT a.pk FROM artifact a
			  WHERE edge.object_coord = a.group_id || ':' || a.artifact_id
			     OR substr(edge.object_coord, 1, length(a.group_id) + length(a.artifact_id) + 2) = a.group_id || ':' || a.artifact_id || ':')
			WHERE object_pk IS NULL AND EXISTS (
			  SELECT 1 FROM artifact a
			  WHERE edge.object_coord = a.group_id || ':' || a.artifact_id
			     OR substr(edge.object_coord, 1, length(a.group_id) + length(a.artifact_id) + 2) = a.group_id || ':' || a.artifact_id || ':')`)
		if err != nil {
			return err
		}
		n, err = res.RowsAffected()
		return err
	})
	return n, err
}

// searchFields is the text search sees beyond coordinate and summary: the
// kind's searchable fields. "body" means the whole body, for text content
// (bodies are bounded by the kind's maxBodyBytes).
func searchFields(e *validate.Entry, k *validate.Kind) string {
	var parts []string
	for _, f := range k.Searchable {
		if f == "body" {
			if textual(e.ContentType) {
				parts = append(parts, string(e.Body))
			}
			continue
		}
		parts = append(parts, validate.FieldText(e.Metadata, f)...)
	}
	return strings.Join(parts, "\n")
}

func textual(ct string) bool {
	return strings.HasPrefix(ct, "text/") || ct == "application/json" || ct == "application/yaml" || ct == "application/toml"
}

// body stores an empty body as an empty BLOB: NULL content means purged.
func body(b []byte) []byte {
	if b == nil {
		return []byte{}
	}
	return b
}

func nullString(s string) any {
	if s == "" {
		return nil
	}
	return s
}
