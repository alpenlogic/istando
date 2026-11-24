package registry

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"istando.dev/internal/validate"
)

// tagRE is the envelope's tag pattern (seed/envelope.yaml, $defs.tag).
var tagRE = regexp.MustCompile(`^([a-z][a-z0-9-]*:)?[a-z0-9][a-z0-9._-]*$`)

const (
	maxTags   = 32 // rule R7
	maxTagLen = 64
)

// normTags lowercases and checks tags as the envelope would.
func normTags(tags []string) ([]string, error) {
	if len(tags) == 0 {
		return nil, invalid("name at least one tag", nil)
	}
	var out []string
	for _, t := range tags {
		t = strings.ToLower(t)
		if len(t) > maxTagLen || !tagRE.MatchString(t) {
			return nil, invalid(fmt.Sprintf("%q is not a tag: lowercase, at most %d characters, optional namespace (source:yahoo)", t, maxTagLen), nil)
		}
		if !slices.Contains(out, t) {
			out = append(out, t)
		}
	}
	return out, nil
}

// Tag adds tags to a version. Tags are not content (the content MAC
// doesn't cover them), so a release can be tagged after the fact, e.g.
// stable. But the default tag rule picks the newest release carrying the
// tags, so moving a tag on a release steers consumers like a status
// change does: an agent is held to the same gate (DESIGN rule R6). On a
// SNAPSHOT a tag change is a new revision. A promoted SNAPSHOT is frozen.
func (s *Service) Tag(ctx context.Context, p *Principal, coord string, tags []string) error {
	return s.retag(ctx, p, coord, tags, true)
}

// Untag removes tags from a version, under the same rule as Tag.
func (s *Service) Untag(ctx context.Context, p *Principal, coord string, tags []string) error {
	return s.retag(ctx, p, coord, tags, false)
}

func (s *Service) retag(ctx context.Context, p *Principal, coord string, tags []string, add bool) error {
	tags, err := normTags(tags)
	if err != nil {
		return err
	}
	return s.st.Tx(ctx, func(tx *sql.Tx) error {
		r, err := exactRow(ctx, tx, p, coord)
		if err != nil {
			return err
		}
		switch {
		case r.status == "purged" || (r.state == "release" && !r.released()):
			return notFound(coord)
		case r.state == "promoted":
			return &Error{Code: CodeConflict, Msg: fmt.Sprintf("%s was promoted to %s; tag the release instead", coord, r.v.Release())}
		}
		k, err := s.kindDef(ctx, tx, r.kindVersion.Int64)
		if err != nil {
			return err
		}
		if err := mayWrite(ctx, tx, p, r.group, k); err != nil {
			return err
		}
		if r.state == "release" && p.Type == Agent && !k.AgentsPromote {
			return &Error{Code: CodeForbidden, Msg: fmt.Sprintf("R6: agents can't change a %s release's tags: they steer which release consumers get, so a person does it", k.Name)}
		}
		for _, t := range tags {
			q := `DELETE FROM tag WHERE version_pk = ? AND tag = ?`
			if add {
				q = `INSERT OR IGNORE INTO tag (version_pk, tag) VALUES (?, ?)`
			}
			if _, err := tx.ExecContext(ctx, q, r.pk, t); err != nil {
				return err
			}
		}
		// A SNAPSHOT's tags become the release's at promotion, so a tag
		// change is a new revision: a person's bound promote then covers
		// the tags they saw.
		if r.state == "snapshot" {
			if _, err := tx.ExecContext(ctx, `UPDATE version SET rev = rev + 1 WHERE pk = ?`, r.pk); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO revision (version_pk, rev, metadata, content, content_mac, mac_key_id, actor_pk, on_behalf_of_pk)
				SELECT version_pk, rev + 1, metadata, content, content_mac, mac_key_id, ?, ? FROM revision WHERE version_pk = ? AND rev = ?`,
				p.PK, p.actingFor(), r.pk, r.rev); err != nil {
				return err
			}
		}
		if add {
			var n int
			if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM tag WHERE version_pk = ?`, r.pk).Scan(&n); err != nil {
				return err
			}
			if n > maxTags {
				return invalid(fmt.Sprintf("R7: %s would have %d tags; at most %d", coord, n, maxTags), nil)
			}
		}
		action := "tag.remove"
		if add {
			action = "tag.add"
		}
		return audit(ctx, tx, p.PK, p.actingFor(), action, coord, map[string]any{"tags": tags})
	})
}

// manualRelations are the relations a manual edge may use (SPEC section 5).
var manualRelations = []string{"related-to", "supersedes", "governed-by"}

// Relate adds a manual edge from an artifact (g:a) to object. Manual edges are artifact-scoped and never affect
// resolve or promotion. The writer needs the write role on the subject's
// group; the edge must obey its relation (R4), the subject's audience
// must be able to see the target (R5), and a supersedes edge needs what
// deprecating its object needs (maySupersede).
func (s *Service) Relate(ctx context.Context, p *Principal, subject, relation, object string) error {
	return s.st.Tx(ctx, func(tx *sql.Tx) error {
		sub, err := s.subjectArtifact(ctx, tx, p, subject, relation)
		if err != nil {
			return err
		}
		if g, a, _, _ := splitCoord(object); g == sub.group && a == sub.art {
			return invalid(fmt.Sprintf("%s can't be related to itself", g+":"+a), nil)
		}
		e := &validate.Entry{GroupID: sub.group, ArtifactID: sub.art, Kind: sub.kind}
		res, err := s.v.With(&reg{q: tx, p: p, self: sub.group + ":" + sub.art}).Relate(ctx, e, validate.Related{Ref: object, Relation: relation})
		if err != nil {
			return err
		}
		if len(res.Issues) == 0 {
			issues, err := audience(ctx, tx, sub.group, []ref{{path: "ref", coord: object, target: res.Edges[0].Target}})
			if err != nil {
				return err
			}
			res.Issues = issues
		}
		if len(res.Issues) > 0 {
			return invalid(fmt.Sprintf("%s %s %s is rejected", sub.group+":"+sub.art, relation, object), res.Issues)
		}
		if relation == "supersedes" {
			if err := s.maySupersede(ctx, tx, p, object, false); err != nil {
				return err
			}
		}
		if pk, err := manualEdge(ctx, tx, sub.pk, relation, object); err != nil {
			return err
		} else if pk != 0 {
			return &Error{Code: CodeConflict, Msg: fmt.Sprintf("%s already %s %s", sub.group+":"+sub.art, relation, object)}
		}
		if err := insertEdge(ctx, tx, relation, "", sub.pk, 0, object, res.Edges[0].Target, p.PK); err != nil {
			return err
		}
		return audit(ctx, tx, p.PK, p.actingFor(), "relate", sub.group+":"+sub.art, map[string]any{"relation": relation, "ref": object})
	})
}

// Unrelate removes a manual edge, written as it was added. The edge row
// stays, marked removed, as the log.
func (s *Service) Unrelate(ctx context.Context, p *Principal, subject, relation, object string) error {
	return s.st.Tx(ctx, func(tx *sql.Tx) error {
		sub, err := s.subjectArtifact(ctx, tx, p, subject, relation)
		if err != nil {
			return err
		}
		pk, err := manualEdge(ctx, tx, sub.pk, relation, object)
		if err != nil {
			return err
		}
		if pk == 0 {
			return &Error{Code: CodeNotFound, Msg: fmt.Sprintf("%s has no %s edge to %s", sub.group+":"+sub.art, relation, object)}
		}
		if relation == "supersedes" {
			if err := s.maySupersede(ctx, tx, p, object, true); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE edge SET removed_at = strftime('%Y-%m-%dT%H:%M:%fZ','now') WHERE pk = ?`, pk); err != nil {
			return err
		}
		return audit(ctx, tx, p.PK, p.actingFor(), "unrelate", sub.group+":"+sub.art, map[string]any{"relation": relation, "ref": object})
	})
}

// subject is the artifact a manual edge hangs off.
type subject struct {
	pk         int64
	group, art string
	kind       string // full kind coordinate
}

// subjectArtifact finds the artifact named by coord (g:a: manual edges
// are artifact-scoped) and checks that p may edit its manual edges.
func (s *Service) subjectArtifact(ctx context.Context, tx *sql.Tx, p *Principal, coord, relation string) (*subject, error) {
	if !slices.Contains(manualRelations, relation) {
		return nil, invalid(fmt.Sprintf("manual edges use %s; %q is not one", strings.Join(manualRelations, ", "), relation), nil)
	}
	g, a, v, ok := splitCoord(coord)
	if !ok || v != "" {
		return nil, invalid(fmt.Sprintf("subject %q: name the artifact (groupId:artifactId); manual edges hang off the artifact, not a version", coord), nil)
	}
	sub := &subject{group: g, art: a}
	err := tx.QueryRowContext(ctx, `
		SELECT a.pk, CASE WHEN a.kind_pk IS NULL THEN 'registry.kind:kind' ELSE ka.group_id || ':' || ka.artifact_id END
		FROM artifact a LEFT JOIN artifact ka ON ka.pk = a.kind_pk WHERE a.group_id = ? AND a.artifact_id = ?`, g, a).Scan(&sub.pk, &sub.kind)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, notFound(g + ":" + a)
	}
	if err != nil {
		return nil, err
	}
	visible, err := canSee(ctx, tx, p, g, false)
	if err != nil {
		return nil, err
	}
	if !visible {
		// Seen only through shared releases, if at all.
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM version WHERE artifact_pk = ? AND shared = 1 AND status <> 'purged'`, sub.pk).Scan(&n); err != nil {
			return nil, err
		}
		if n == 0 {
			return nil, notFound(g + ":" + a)
		}
	}
	pin, _, err := kindRelease(ctx, tx, sub.kind)
	if err != nil {
		return nil, err
	}
	k, err := s.kindDef(ctx, tx, pin)
	if err != nil {
		return nil, err
	}
	if err := mayWrite(ctx, tx, p, g, k); err != nil {
		return nil, err
	}
	return sub, nil
}

// maySupersede is the supersedes rule (DESIGN R6): "X supersedes Y" tells
// agents to prefer X over Y, a deprecation of Y in all but name, so it
// needs what deprecating Y needs: the promotion role for Y's kind in Y's
// group, and for an agent a kind it may request promotion of. The edge is
// artifact-scoped, so Y's group and kind come from its artifact, whatever
// state its versions are in. An object that doesn't exist or that p can't
// see is refused, since its rule can't be checked; with gone set (removing
// an edge), a missing object needs nothing.
func (s *Service) maySupersede(ctx context.Context, tx *sql.Tx, p *Principal, object string, gone bool) error {
	g, a, _, ok := splitCoord(object)
	var kind string
	if ok {
		err := tx.QueryRowContext(ctx, `
			SELECT CASE WHEN a.kind_pk IS NULL THEN 'registry.kind:kind' ELSE ka.group_id || ':' || ka.artifact_id END
			FROM artifact a LEFT JOIN artifact ka ON ka.pk = a.kind_pk
			WHERE a.group_id = ? AND a.artifact_id = ? AND EXISTS (SELECT 1 FROM version v WHERE v.artifact_pk = a.pk AND v.status <> 'purged')`,
			g, a).Scan(&kind)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	if kind != "" {
		visible, err := canSee(ctx, tx, p, g, false)
		if err != nil {
			return err
		}
		if !visible {
			var n int
			if err := tx.QueryRowContext(ctx, `
				SELECT count(*) FROM version v JOIN artifact a ON a.pk = v.artifact_pk
				WHERE a.group_id = ? AND a.artifact_id = ? AND v.shared = 1 AND v.status <> 'purged'`, g, a).Scan(&n); err != nil {
				return err
			}
			if n == 0 {
				kind = ""
			}
		}
	}
	if kind == "" {
		if gone {
			return nil
		}
		return &Error{Code: CodeForbidden, Msg: fmt.Sprintf("a supersedes edge needs an existing entry you can see, to check who may supersede it; %s isn't one", object)}
	}
	pin, _, err := kindRelease(ctx, tx, kind)
	if err != nil {
		return err
	}
	k, err := s.kindDef(ctx, tx, pin)
	if err != nil {
		return err
	}
	_, err = mayPromote(ctx, tx, p, &row{group: g}, k, "supersede", true)
	return err
}

// manualEdge returns the live manual edge's pk, or 0.
func manualEdge(ctx context.Context, tx *sql.Tx, subjectPK int64, relation, ref string) (int64, error) {
	var pk int64
	err := tx.QueryRowContext(ctx, `
		SELECT pk FROM edge WHERE origin = 'manual' AND removed_at IS NULL AND subject_pk = ? AND object_coord = ?
		  AND relation_pk = (SELECT pk FROM artifact WHERE group_id = 'registry.relation' AND artifact_id = ?)`,
		subjectPK, ref, relation).Scan(&pk)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return pk, err
}

// KindInfo is a kind as list_kinds reports it: what an agent needs to
// write one.
type KindInfo struct {
	Name             string // short name, used in writes
	Coord            string // the release new SNAPSHOTs pin
	Summary          string
	ContentTypes     []string
	MinRole          string // member, maintainer or generator
	AgentsMayPromote bool
}

// ListKinds returns every kind with a usable release, by name. Kinds live
// in system groups, so everyone sees them.
func (s *Service) ListKinds(ctx context.Context, p *Principal) ([]KindInfo, error) {
	rows, err := s.st.DB.QueryContext(ctx, `
		SELECT group_id || ':' || artifact_id FROM artifact
		WHERE group_id IN ('registry.kind','registry.kind.added') ORDER BY artifact_id, group_id`)
	if err != nil {
		return nil, err
	}
	var coords []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			rows.Close()
			return nil, err
		}
		coords = append(coords, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var out []KindInfo
	for _, c := range coords {
		pin, _, err := kindRelease(ctx, s.st.DB, c)
		var e *Error
		if errors.As(err, &e) && e.Code == CodeConflict {
			continue // not released yet, or every release yanked
		}
		if err != nil {
			return nil, err
		}
		k, err := s.kindDef(ctx, s.st.DB, pin)
		if err != nil {
			return nil, err
		}
		r, err := scanRow(s.st.DB.QueryRowContext(ctx, `SELECT `+rowCols+` WHERE v.pk = ?`, pin))
		if err != nil {
			return nil, err
		}
		out = append(out, KindInfo{Name: k.Name, Coord: r.coord(), Summary: r.summary.String,
			ContentTypes: k.ContentTypes, MinRole: k.MinRole, AgentsMayPromote: k.AgentsPromote})
	}
	return out, nil
}
