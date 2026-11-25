package registry

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"istando.dev/internal/scan"
	"istando.dev/internal/validate"
)

// Bound names the exact SNAPSHOT content a person confirmed: its revision
// and content MAC, as a needs-user result reported them.
type Bound struct {
	Rev int64
	MAC string
	// Reason is an agent's own words for asking, shown on the Touch ID
	// sheet as theirs. A person's confirmation ignores it.
	Reason string
}

func (b Bound) check(r *row) error {
	if b.Rev != r.rev || b.MAC != r.mac {
		return &Error{Code: CodeConflict, Msg: fmt.Sprintf("%s is now at revision %d with a different MAC; review it again before confirming", r.coord(), r.rev)}
	}
	return nil
}

// needsUser builds the "needs user" error for an agent: its user (and the
// group's other confirmers) run the command.
func needsUser(ctx context.Context, q querier, r *row, action string, minRole int, cmd string) error {
	who, err := confirmers(ctx, q, r.group, minRole)
	if err != nil {
		return err
	}
	tags, err := versionTags(ctx, q, r.pk)
	if err != nil {
		return err
	}
	return &Error{Code: CodeNeedsUser, Msg: fmt.Sprintf("an agent can't %s on its own; a person confirms it", action),
		NeedsUser: &NeedsUser{Action: action, Coord: r.coord(), Rev: r.rev, MAC: r.mac, Tags: tags, Confirmers: who,
			Command: fmt.Sprintf("istando %s %s --rev %d --mac %s", cmd, r.coord(), r.rev, r.mac)}}
}

func versionTags(ctx context.Context, q querier, vpk int64) ([]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT tag FROM tag WHERE version_pk = ? ORDER BY tag`, vpk)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// mayPromote is the promotion half of rule R6 (SPEC section 7), also used
// for status changes. It returns nil when p may act directly. An agent
// never promotes on its own: for kinds agents may request, it gets "needs
// user"; for kinds agents execute or follow, a maintainer starts it.
// agentDirect lets an agent act directly where it may request (status
// changes, which are reversible).
func mayPromote(ctx context.Context, q querier, p *Principal, r *row, k *validate.Kind, action string, agentDirect bool) (needs int, err error) {
	md, err := r.meta()
	if err != nil {
		return 0, err
	}
	if k.MinRole == "generator" || generatedBy(md) != "" {
		if p.Type == System && p.has("generate:"+k.Name) {
			return 0, nil
		}
		return 0, &Error{Code: CodeForbidden, Msg: fmt.Sprintf("R6: only a system principal granted generate:%s can %s a %s", k.Name, action, k.Name)}
	}
	need, ok := roleNames[k.MinRole]
	if !ok {
		need = roleMaintainer
	}
	if p.Type == System {
		return 0, &Error{Code: CodeForbidden, Msg: fmt.Sprintf("R6: system principals can't %s a %s", action, k.Name)}
	}
	// writeRole: an agent's narrowing limits every change, not only writes.
	have, err := writeRole(ctx, q, p, r.group)
	if err != nil {
		return 0, err
	}
	if have < need {
		if covered, narrowed := p.writesIn(r.group); p.Type == Agent && narrowed && !covered {
			return 0, &Error{Code: CodeForbidden, Msg: fmt.Sprintf("R6: %s's write grants don't cover %s", p.Name, r.group)}
		}
		return 0, &Error{Code: CodeForbidden, Msg: fmt.Sprintf("R6: to %s a %s in %s, %s needs the %s role there", action, k.Name, r.group, p.person().Name, k.MinRole)}
	}
	if p.Type == Agent {
		if !k.AgentsPromote {
			return 0, &Error{Code: CodeForbidden, Msg: fmt.Sprintf("R6: agents can't %s a %s, or ask to: agents execute or follow this kind, so a person with the %s role starts it", action, k.Name, k.MinRole)}
		}
		if !agentDirect {
			return need, &Error{Code: CodeNeedsUser}
		}
	}
	return 0, nil
}

// Promoted is the outcome of a promotion.
type Promoted struct {
	Coord      string // the new release
	From       string // the SNAPSHOT it came from
	ApprovedBy string // the person who approved an agent's request with Touch ID
}

// Promote turns a SNAPSHOT into the release with the same number. The
// person confirming names the revision and MAC they reviewed; an agent
// gets "needs user" with the exact command instead (SPEC section 6).
// Closure (promoting SNAPSHOT dependencies too) is not in beta.1: every
// reference must already be a release.
func (s *Service) Promote(ctx context.Context, p *Principal, coord string, b Bound) (*Promoted, error) {
	out, err := s.promoteOnce(ctx, p, coord, b)
	user, aerr := s.viaApproval(ctx, p, err, "promote", b.Reason)
	if aerr != nil || user == nil {
		return out, cmp.Or(aerr, err)
	}
	nu := needsOf(err)
	if out, err = s.promoteOnce(ctx, user, coord, Bound{Rev: nu.Rev, MAC: nu.MAC}); err != nil {
		return nil, err
	}
	out.ApprovedBy = user.Name
	return out, nil
}

func (s *Service) promoteOnce(ctx context.Context, p *Principal, coord string, b Bound) (*Promoted, error) {
	var out *Promoted
	err := s.st.Tx(ctx, func(tx *sql.Tx) error {
		r, err := exactRow(ctx, tx, p, coord)
		if err != nil {
			return err
		}
		if err := writable(r); err != nil {
			return err
		}
		k, err := s.kindDef(ctx, tx, r.kindVersion.Int64)
		if err != nil {
			return err
		}
		need, err := mayPromote(ctx, tx, p, r, k, "promote", false)
		if e, ok := err.(*Error); ok && e.Code == CodeNeedsUser {
			// Check it would pass first, so nobody is asked to confirm
			// a promotion that can't happen.
			if _, _, err := releasePin(ctx, tx, r); err != nil {
				return err
			}
			e, err := entryOf(r)
			if err != nil {
				return err
			}
			if _, err := s.check(ctx, tx, p, e, k, r.pk, validate.Promote); err != nil {
				return err
			}
			return needsUser(ctx, tx, r, "promote", need, "promote")
		}
		if err != nil {
			return err
		}
		if err := b.check(r); err != nil {
			return err
		}
		out, err = s.promote(ctx, tx, p, r, k)
		return err
	})
	return out, err
}

// promote validates a SNAPSHOT as a release and writes the release
// (DESIGN section 6, promotion): the release row with released_at unset,
// its derived edges, the SNAPSHOT marked promoted, then released_at set,
// which freezes the edges.
func (s *Service) promote(ctx context.Context, tx *sql.Tx, p *Principal, r *row, k *validate.Kind) (*Promoted, error) {
	pin, selfPin, err := releasePin(ctx, tx, r)
	if err != nil {
		return nil, err
	}
	if !selfPin && pin != r.kindVersion.Int64 {
		// Validate against the kind the release will pin.
		if k, err = s.kindDef(ctx, tx, pin); err != nil {
			return nil, err
		}
	}
	var used int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM version WHERE artifact_pk = ? AND major = ? AND minor = ? AND patch = ? AND snapshot = 0`,
		r.artifactPK, r.v.Major, r.v.Minor, r.v.Patch).Scan(&used); err != nil {
		return nil, err
	}
	if used > 0 {
		return nil, &Error{Code: CodeConflict, Msg: fmt.Sprintf("%s:%s:%s exists already; a version number is never reused", r.group, r.art, r.v.Release())}
	}
	e, err := entryOf(r)
	if err != nil {
		return nil, err
	}
	res, err := s.check(ctx, tx, p, e, k, r.pk, validate.Promote)
	if err != nil {
		return nil, err
	}

	// The pk is chosen here because the kind of kinds pins itself and the
	// schema checks the pin on INSERT; safe inside BEGIN IMMEDIATE.
	var pk int64
	if err := tx.QueryRowContext(ctx, `SELECT ifnull(max(pk), 0) + 1 FROM version`).Scan(&pk); err != nil {
		return nil, err
	}
	if selfPin {
		pin = pk
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO version (pk, artifact_pk, major, minor, patch, snapshot, state, kind_version_pk,
		                     summary, content_type, metadata, content, content_mac, mac_key_id, created_by_pk, promoted_by_pk)
		VALUES (?, ?, ?, ?, ?, 0, 'release', ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		pk, r.artifactPK, r.v.Major, r.v.Minor, r.v.Patch, pin, r.summary, r.contentType, r.metadata, body(r.content),
		r.mac, r.macKeyID, r.createdBy, p.PK); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO tag (version_pk, tag) SELECT ?, tag FROM tag WHERE version_pk = ?`, pk, r.pk); err != nil {
		return nil, err
	}
	for _, d := range res.Edges {
		if err := insertEdge(ctx, tx, d.Relation, d.SourceField, r.artifactPK, pk, d.ObjectCoord, d.Target, p.PK); err != nil {
			return nil, err
		}
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO search_text (version_pk, group_id, artifact_id, summary, fields, names)
		SELECT ?, group_id, artifact_id, summary, fields, names FROM search_text WHERE version_pk = ?`, pk, r.pk); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE version SET state = 'promoted' WHERE pk = ?`, r.pk); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE version SET released_at = ? WHERE pk = ?`, time.Now().UTC().Format(timeFormat), pk); err != nil {
		return nil, err
	}
	if err := resolveDangling(ctx, tx, r.group, r.art, r.v.Release(), r.artifactPK, pk); err != nil {
		return nil, err
	}
	rel := fmt.Sprintf("%s:%s:%s", r.group, r.art, r.v.Release())
	if err := audit(ctx, tx, p.PK, p.actingFor(), "promote", rel, map[string]any{"from": r.coord(), "rev": r.rev, "macKeyId": r.macKeyID}); err != nil {
		return nil, err
	}
	return &Promoted{Coord: rel, From: r.coord()}, nil
}

// releasePin is the kind version a new release pins: a released kind.
// The kind of kinds' first release pins itself.
func releasePin(ctx context.Context, q querier, r *row) (pin int64, self bool, err error) {
	if r.group == validate.KindGroup && r.art == "kind" {
		var n int
		if err := q.QueryRowContext(ctx, `SELECT count(*) FROM version WHERE artifact_pk = ? AND state = 'release'`, r.artifactPK).Scan(&n); err != nil {
			return 0, false, err
		}
		if n == 0 {
			return 0, true, nil
		}
	}
	var state string
	if err := q.QueryRowContext(ctx, `SELECT state FROM version WHERE pk = ?`, r.kindVersion.Int64).Scan(&state); err != nil {
		return 0, false, err
	}
	if state == "release" {
		return r.kindVersion.Int64, false, nil
	}
	pin, _, err = kindRelease(ctx, q, r.kind)
	return pin, false, err
}

// Bootstrap releases the built-in kinds and relations the seed loaded as
// SNAPSHOTs (SPEC section 7): registry.kind:kind first (self-pinned), then
// the other kinds, then the relations. It is idempotent and admin only.
func (s *Service) Bootstrap(ctx context.Context, p *Principal) (released []string, err error) {
	if err := requireAdmin(p, "bootstrap"); err != nil {
		if e, ok := err.(*Error); ok && e.NeedsUser != nil {
			e.NeedsUser.Command = "istando bootstrap"
		}
		return nil, err
	}
	err = s.st.Tx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT `+rowCols+`
			WHERE a.group_id IN ('registry.kind','registry.relation') AND v.state = 'snapshot'
			ORDER BY a.group_id = 'registry.relation', a.artifact_id <> 'kind', a.artifact_id, v.major, v.minor, v.patch`)
		if err != nil {
			return err
		}
		var todo []*row
		for rows.Next() {
			r, err := scanRow(rows)
			if err != nil {
				rows.Close()
				return err
			}
			todo = append(todo, r)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, r := range todo {
			var k *validate.Kind
			if r.group == validate.KindGroup && r.art == "kind" {
				md, err := r.meta()
				if err != nil {
					return err
				}
				if k, err = validate.ParseKind(r.group, r.art, md); err != nil {
					return err
				}
			} else {
				pin, _, err := kindRelease(ctx, tx, r.kind)
				if err != nil {
					return err
				}
				if k, err = s.kindDef(ctx, tx, pin); err != nil {
					return err
				}
				r.kindVersion = sql.NullInt64{Int64: pin, Valid: true}
			}
			pr, err := s.promote(ctx, tx, p, r, k)
			if err != nil {
				return fmt.Errorf("bootstrap %s: %w", r.coord(), err)
			}
			released = append(released, pr.Coord)
			if r.group == validate.KindGroup && r.art != "kind" && r.art != "relation" {
				if err := s.reindexKind(ctx, tx, r.group+":"+r.art); err != nil {
					return fmt.Errorf("bootstrap %s: reindex: %w", r.coord(), err)
				}
			}
		}
		return audit(ctx, tx, p.PK, nil, "bootstrap", "registry", map[string]any{"released": len(released)})
	})
	return released, err
}

// Deleted is the outcome of a SNAPSHOT delete.
type Deleted struct {
	Coord string
	// Dependents are the visible entries whose references now dangle.
	Dependents []string
	ApprovedBy string // the person who approved an agent's request with Touch ID
}

// Delete removes a SNAPSHOT and its revisions; the audit row remains. It
// is a true delete, so an agent gets "needs user" (SPEC section 6), and
// the person confirming names the revision and MAC they reviewed.
func (s *Service) Delete(ctx context.Context, p *Principal, coord string, b Bound) (*Deleted, error) {
	out, err := s.deleteOnce(ctx, p, coord, b)
	user, aerr := s.viaApproval(ctx, p, err, "delete", b.Reason)
	if aerr != nil || user == nil {
		return out, cmp.Or(aerr, err)
	}
	nu := needsOf(err)
	if out, err = s.deleteOnce(ctx, user, coord, Bound{Rev: nu.Rev, MAC: nu.MAC}); err != nil {
		return nil, err
	}
	out.ApprovedBy = user.Name
	return out, nil
}

func (s *Service) deleteOnce(ctx context.Context, p *Principal, coord string, b Bound) (*Deleted, error) {
	var out *Deleted
	err := s.st.Tx(ctx, func(tx *sql.Tx) error {
		r, err := exactRow(ctx, tx, p, coord)
		if err != nil {
			return err
		}
		if err := writable(r); err != nil {
			return err
		}
		have, err := writeRole(ctx, tx, p, r.group)
		if err != nil {
			return err
		}
		if have < roleMaintainer || p.Type == System {
			return &Error{Code: CodeForbidden, Msg: fmt.Sprintf("deleting a SNAPSHOT in %s needs its maintainer", r.group)}
		}
		if p.Type == Agent {
			return needsUser(ctx, tx, r, "delete", roleMaintainer, "delete")
		}
		if err := b.check(r); err != nil {
			return err
		}
		deps, err := dependents(ctx, tx, p, r.pk)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM version WHERE pk = ?`, r.pk); err != nil {
			return err
		}
		if err := audit(ctx, tx, p.PK, nil, "snapshot.delete", coord, map[string]any{"rev": r.rev, "macKeyId": r.macKeyID}); err != nil {
			return err
		}
		out = &Deleted{Coord: coord, Dependents: deps}
		return nil
	})
	return out, err
}

// dependents lists the versions with a derived edge pinned to a version,
// as far as p can see them.
func dependents(ctx context.Context, q querier, p *Principal, vpk int64) ([]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT DISTINCT `+rowCols+`
		WHERE v.pk IN (SELECT subject_version_pk FROM edge WHERE object_version_pk = ?)`, vpk)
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
	var out []string
	for _, r := range list {
		if ok, err := canSee(ctx, q, p, r.group, r.shared); err != nil {
			return nil, err
		} else if ok {
			out = append(out, r.coord())
		}
	}
	slices.Sort(out)
	return out, rows.Err()
}

// Status changes (SPEC section 4).
const (
	Deprecate = "deprecate"
	Yank      = "yank"
	Unyank    = "unyank"
)

// SetStatus deprecates, yanks or un-yanks a release. It follows the
// promotion rule, except that an agent may act directly on kinds it may
// request promotion of: the change is reversible. Deprecate and yank need
// a reason; deprecate may name a replacement.
func (s *Service) SetStatus(ctx context.Context, p *Principal, coord, op, reason, replacement string) error {
	return s.st.Tx(ctx, func(tx *sql.Tx) error {
		r, err := exactRow(ctx, tx, p, coord)
		if err != nil {
			return err
		}
		if r.status == "purged" {
			return notFound(coord)
		}
		if !r.released() {
			return &Error{Code: CodeConflict, Msg: coord + " is not a release; only releases have a status"}
		}
		k, err := s.kindDef(ctx, tx, r.kindVersion.Int64)
		if err != nil {
			return err
		}
		if _, err := mayPromote(ctx, tx, p, r, k, op, true); err != nil {
			return err
		}
		var next string
		var preStatus, preReason any // set by a yank, restored and cleared by un-yank (proposal 006)
		detail := map[string]any{"from": r.status}
		switch op {
		case Deprecate:
			next = "deprecated"
		case Yank:
			if r.status == "yanked" {
				// A second yank would overwrite what un-yank restores.
				return &Error{Code: CodeConflict, Msg: coord + " is already yanked; un-yank it first"}
			}
			// A yank is reversible: it keeps the replacement, and the
			// row keeps the status and reason it replaced, so un-yank
			// can restore them.
			next, replacement = "yanked", r.replacedBy.String
			preStatus, preReason = r.status, nullString(r.statusReason.String)
		case Unyank:
			if r.status != "yanked" {
				return &Error{Code: CodeConflict, Msg: coord + " is not yanked"}
			}
			var prev, prevReason sql.NullString
			if err := tx.QueryRowContext(ctx, `SELECT pre_yank_status, pre_yank_reason FROM version WHERE pk = ?`, r.pk).Scan(&prev, &prevReason); err != nil {
				return err
			}
			next, reason, replacement = "active", "", ""
			if prev.String == "deprecated" {
				next, reason, replacement = prev.String, prevReason.String, r.replacedBy.String
			}
		default:
			return invalid(fmt.Sprintf("unknown status change %q", op), nil)
		}
		if op == Deprecate && r.status == "yanked" {
			return &Error{Code: CodeConflict, Msg: coord + " is yanked; un-yank it first"}
		}
		if op != Unyank && reason == "" {
			return invalid(op+" needs a reason", nil)
		}
		// The reason is stored, so it is scanned like every stored field.
		if hits := scan.Text("reason", reason); len(hits) > 0 {
			var issues []validate.Issue
			for _, h := range hits {
				issues = append(issues, validate.Issue{Layer: "3", Rule: "R3", Path: h.Path, Offset: h.Offset, Msg: h.Message()})
			}
			return invalid("the reason is rejected", issues)
		}
		if op == Deprecate && replacement != "" {
			// The replacement is shown to everyone who sees this
			// release, so it must be a release (not a SNAPSHOT that can
			// be deleted) that they can all see (R5).
			t, ok, err := (&reg{q: tx, p: p}).Resolve(ctx, replacement)
			if err != nil {
				return err
			}
			if !ok || !t.Release {
				return invalid(replacement+" is not a release; a replacement must be one", nil)
			}
			issues, err := audience(ctx, tx, r.group, []ref{{path: "replacedBy", coord: replacement, target: t}})
			if err != nil {
				return err
			}
			if len(issues) > 0 {
				return invalid("the replacement is rejected", issues)
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE version SET status = ?, status_reason = ?, replaced_by = ?, pre_yank_status = ?, pre_yank_reason = ? WHERE pk = ?`,
			next, nullString(reason), nullString(replacement), preStatus, preReason, r.pk); err != nil {
			return err
		}
		detail["to"] = next
		return audit(ctx, tx, p.PK, p.actingFor(), "status."+op, coord, detail)
	})
}

// AllowScan records an admin's approval of a scanner false positive on a
// version: the span that triggered rule at field path. The span is held
// in memory only; the marker stores its MAC with the key id (proposal
// 005). The span must actually trigger the rule.
func (s *Service) AllowScan(ctx context.Context, p *Principal, coord, path, rule, span string) error {
	if err := requireAdmin(p, "approve scanner false positives"); err != nil {
		return err
	}
	return s.st.Tx(ctx, func(tx *sql.Tx) error {
		vpk, err := versionPK(ctx, tx, coord)
		if err != nil {
			return notFound(coord)
		}
		var sum, keyID string
		hits := scan.Text(path, span)
		if i := strings.LastIndexByte(path, '.'); i > 0 {
			// secret.assignment comes from the field's name, as scan.Value
			// sees it.
			for _, h := range scan.Value(path[:i], map[string]any{path[i+1:]: span}) {
				if h.Path == path {
					hits = append(hits, h)
				}
			}
		}
		for _, h := range hits {
			if h.Rule == rule {
				sum, keyID = h.SpanMAC(s.keys)
				break
			}
		}
		if sum == "" {
			return invalid(fmt.Sprintf("that text doesn't trigger %s", rule), nil)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO scan_allow (version_pk, field_path, span_mac, mac_key_id, rule, approved_by_pk) VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT DO NOTHING`, vpk, path, sum, keyID, rule, p.PK); err != nil {
			return err
		}
		return audit(ctx, tx, p.PK, nil, "scan.allow", coord, map[string]any{"path": path, "rule": rule, "macKeyId": keyID})
	})
}

// Reindex brings every entry's search text up to date with its kind's
// newest release, rewriting only the rows that changed. The server runs it
// at start, so a change in what is indexed (whole bodies instead of the
// first 2 KB, say) reaches entries written before it.
func (s *Service) Reindex(ctx context.Context) (int, error) {
	n := 0
	err := s.st.Tx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT DISTINCT ka.group_id || ':' || ka.artifact_id FROM artifact a JOIN artifact ka ON ka.pk = a.kind_pk`)
		if err != nil {
			return err
		}
		var kinds []string
		for rows.Next() {
			var k string
			if err := rows.Scan(&k); err != nil {
				rows.Close()
				return err
			}
			kinds = append(kinds, k)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, k := range kinds {
			if _, _, err := kindRelease(ctx, tx, k); err != nil {
				continue // an unreleased or yanked kind: nothing newer to index with
			}
			m, err := s.reindexKindCount(ctx, tx, k)
			if err != nil {
				return fmt.Errorf("reindex %s: %w", k, err)
			}
			n += m
		}
		return nil
	})
	return n, err
}

func (s *Service) reindexKind(ctx context.Context, tx *sql.Tx, kindCoord string) error {
	_, err := s.reindexKindCount(ctx, tx, kindCoord)
	return err
}

// reindexKind rewrites the searchable fields of every entry of a kind
// with the kind's newest release, so a release that makes more fields
// searchable (json 1.1.0's body, say) reaches entries written before it.
// Searchable fields only steer text search; an entry's pinned kind
// version still decides how it is validated.
func (s *Service) reindexKindCount(ctx context.Context, tx *sql.Tx, kindCoord string) (int, error) {
	pin, _, err := kindRelease(ctx, tx, kindCoord)
	if err != nil {
		return 0, err
	}
	k, err := s.kindDef(ctx, tx, pin)
	if err != nil {
		return 0, err
	}
	g, a, _, _ := splitCoord(kindCoord)
	rows, err := tx.QueryContext(ctx, `SELECT `+rowCols+`
		WHERE ka.group_id = ? AND ka.artifact_id = ? AND v.status <> 'purged'
		  AND v.pk IN (SELECT version_pk FROM search_text)`, g, a)
	if err != nil {
		return 0, err
	}
	var todo []*row
	for rows.Next() {
		r, err := scanRow(rows)
		if err != nil {
			rows.Close()
			return 0, err
		}
		todo = append(todo, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	n := 0
	for _, r := range todo {
		e, err := entryOf(r)
		if err != nil {
			return 0, err
		}
		res, err := tx.ExecContext(ctx, `UPDATE search_text SET fields = ? WHERE version_pk = ? AND fields IS NOT ?`,
			nullString(searchFields(e, k)), r.pk, nullString(searchFields(e, k)))
		if err != nil {
			return 0, err
		}
		m, _ := res.RowsAffected()
		n += int(m)
	}
	return n, nil
}

// needsOf is the NeedsUser behind an error viaApproval accepted.
func needsOf(err error) *NeedsUser {
	var e *Error
	errors.As(err, &e)
	return e.NeedsUser
}
