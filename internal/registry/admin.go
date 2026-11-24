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

// Administration (SPEC section 7): teams, group ownership, sharing and
// disabling principals. All of it is an admin's, in person; an admin's
// agent gets "needs user".

var (
	teamNameRE = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
	groupIDRE  = regexp.MustCompile(`^[a-z][a-z0-9-]*(\.[a-z][a-z0-9-]*)*$`)
)

// errDryRun rolls back a transaction that only computed a report.
var errDryRun = errors.New("dry run")

// CreateTeam creates a team with no members.
func (s *Service) CreateTeam(ctx context.Context, p *Principal, name string) error {
	if err := requireAdmin(p, "create teams"); err != nil {
		return err
	}
	if !teamNameRE.MatchString(name) {
		return invalid(fmt.Sprintf("team name %q: lowercase letters, digits and hyphens, starting with a letter", name), nil)
	}
	return s.st.Tx(ctx, func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM team WHERE name = ?`, name).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return &Error{Code: CodeConflict, Msg: "team " + name + " already exists"}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO team (name) VALUES (?)`, name); err != nil {
			return err
		}
		return audit(ctx, tx, p.PK, nil, "team.create", name, nil)
	})
}

// SetMember adds a user to a team or changes their role. An admin or the
// team's maintainer does it, in person.
func (s *Service) SetMember(ctx context.Context, p *Principal, team, user, role string) error {
	if _, ok := roleNames[role]; !ok {
		return invalid(fmt.Sprintf("role %q: member or maintainer", role), nil)
	}
	return s.st.Tx(ctx, func(tx *sql.Tx) error {
		tpk, upk, err := teamAdmin(ctx, tx, p, team, user)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO team_member (team_pk, principal_pk, role) VALUES (?, ?, ?)
			ON CONFLICT (team_pk, principal_pk) DO UPDATE SET role = excluded.role`, tpk, upk, role); err != nil {
			return err
		}
		return audit(ctx, tx, p.PK, nil, "team.member", team, map[string]any{"user": user, "role": role})
	})
}

// RemoveMember takes a user off a team, under the same rule as SetMember.
// A team keeps at least one maintainer.
func (s *Service) RemoveMember(ctx context.Context, p *Principal, team, user string) error {
	return s.st.Tx(ctx, func(tx *sql.Tx) error {
		tpk, upk, err := teamAdmin(ctx, tx, p, team, user)
		if err != nil {
			return err
		}
		r, err := tx.ExecContext(ctx, `DELETE FROM team_member WHERE team_pk = ? AND principal_pk = ?`, tpk, upk)
		if err != nil {
			return err
		}
		if n, _ := r.RowsAffected(); n == 0 {
			return &Error{Code: CodeNotFound, Msg: fmt.Sprintf("%s is not on team %s", user, team)}
		}
		var left, members int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE role = 'maintainer'), count(*) FROM team_member WHERE team_pk = ?`, tpk).Scan(&left, &members); err != nil {
			return err
		}
		if left == 0 && members > 0 {
			return &Error{Code: CodeConflict, Msg: fmt.Sprintf("team %s would have members but no maintainer; make someone maintainer first", team)}
		}
		return audit(ctx, tx, p.PK, nil, "team.remove", team, map[string]any{"user": user})
	})
}

// teamAdmin checks p may manage team's members and finds the team and user.
func teamAdmin(ctx context.Context, tx *sql.Tx, p *Principal, team, user string) (tpk, upk int64, err error) {
	err = tx.QueryRowContext(ctx, `SELECT pk FROM team WHERE name = ?`, team).Scan(&tpk)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, &Error{Code: CodeNotFound, Msg: "no team " + team}
	}
	if err != nil {
		return 0, 0, err
	}
	what := "manage team " + team
	if p.Type == Agent {
		return 0, 0, &Error{Code: CodeNeedsUser, Msg: "only a person can " + what, NeedsUser: &NeedsUser{Action: what, Confirmers: []string{p.User.Name}}}
	}
	if !(p.Type == User && p.Admin) {
		var r string
		err := tx.QueryRowContext(ctx, `SELECT role FROM team_member WHERE team_pk = ? AND principal_pk = ?`, tpk, p.PK).Scan(&r)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return 0, 0, err
		}
		if r != "maintainer" {
			return 0, 0, &Error{Code: CodeForbidden, Msg: "only an admin or the team's maintainer can " + what}
		}
	}
	err = tx.QueryRowContext(ctx, `SELECT pk FROM principal WHERE name = ? AND type = 'user' AND disabled_at IS NULL`, user).Scan(&upk)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, &Error{Code: CodeInvalid, Msg: fmt.Sprintf("no enabled user %q; teams have users only", user)}
	}
	return tpk, upk, err
}

// GroupOwner names a group's owner: a user or a team.
type GroupOwner struct {
	User string
	Team string
}

func (o GroupOwner) String() string {
	if o.User != "" {
		return "user " + o.User
	}
	return "team " + o.Team
}

// ownerPKs looks the owner up as group_owner columns.
func ownerPKs(ctx context.Context, q querier, o GroupOwner) (user, team any, err error) {
	if (o.User == "") == (o.Team == "") {
		return nil, nil, invalid("name exactly one owner: a user or a team", nil)
	}
	var pk int64
	if o.User != "" {
		err = q.QueryRowContext(ctx, `SELECT pk FROM principal WHERE name = ? AND type = 'user' AND disabled_at IS NULL`, o.User).Scan(&pk)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil, invalid(fmt.Sprintf("no enabled user %q", o.User), nil)
		}
		return pk, nil, err
	}
	err = q.QueryRowContext(ctx, `SELECT pk FROM team WHERE name = ?`, o.Team).Scan(&pk)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, invalid(fmt.Sprintf("no team %q", o.Team), nil)
	}
	return nil, pk, err
}

func checkAssignable(group string) error {
	switch {
	case !groupIDRE.MatchString(group) || len(group) > 128:
		return invalid(fmt.Sprintf("%q is not a groupId", group), nil)
	case systemGroup(group):
		return invalid(group+" is a system group; admins maintain it", nil)
	case group == "user" || strings.HasPrefix(group, "user."):
		return invalid(group+" is under user.*, which each user owns", nil)
	}
	return nil
}

// AssignGroup gives a new groupId (and the groups beneath it) an owner.
// A group that already has one is moved with ReassignGroup.
func (s *Service) AssignGroup(ctx context.Context, p *Principal, group string, to GroupOwner) error {
	if err := requireAdmin(p, "assign groups"); err != nil {
		return err
	}
	if err := checkAssignable(group); err != nil {
		return err
	}
	return s.st.Tx(ctx, func(tx *sql.Tx) error {
		user, team, err := ownerPKs(ctx, tx, to)
		if err != nil {
			return err
		}
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM group_owner WHERE group_id = ?`, group).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return &Error{Code: CodeConflict, Msg: group + " already has an owner; reassign it instead"}
		}
		// Carving a subgroup with entries out of its parent's owner moves
		// them: that's a reassignment, with its report.
		decided, err := ownerRow(ctx, tx, group)
		if err != nil {
			return err
		}
		if decided != "" {
			moving, err := groupVersions(ctx, tx, group, decided)
			if err != nil {
				return err
			}
			if len(moving) > 0 {
				return &Error{Code: CodeConflict, Msg: fmt.Sprintf("%d version(s) under %s are owned through %s; reassign %s to see what changes", len(moving), group, decided, group)}
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO group_owner (group_id, owner_user_pk, owner_team_pk) VALUES (?, ?, ?)`, group, user, team); err != nil {
			return err
		}
		return audit(ctx, tx, p.PK, nil, "group.assign", group, map[string]any{"owner": to.String()})
	})
}

// Reassignment reports what a group reassignment changes.
type Reassignment struct {
	Group    string
	From, To string
	// Affected are the versions whose audience changes (not purged, not
	// shared: shared releases stay visible to everyone).
	Affected []string
	// Breaks are references rule R5 would no longer allow, in or out of
	// the group. Confirming accepts them.
	Breaks []validate.Issue
	// Existing counts the R5 breaks among the same entries already there
	// before the move.
	Existing int
	Digest   string // binds a confirm to this report
	Applied  bool
}

// ReassignGroup moves a group (and the groups beneath it without an
// owner of their own) to a new owner. A group that inherits its owner
// gets one of its own, carving it out. With an empty confirm it changes
// nothing and reports what would change or break; confirm carries that
// report's Digest, and a report that has changed since is refused (SPEC
// section 7).
func (s *Service) ReassignGroup(ctx context.Context, p *Principal, group string, to GroupOwner, confirm string) (*Reassignment, error) {
	if err := requireAdmin(p, "reassign groups"); err != nil {
		return nil, err
	}
	if err := checkAssignable(group); err != nil {
		return nil, err
	}
	out := &Reassignment{Group: group, To: to.String()}
	err := s.st.Tx(ctx, func(tx *sql.Tx) error {
		user, team, err := ownerPKs(ctx, tx, to)
		if err != nil {
			return err
		}
		decided, err := ownerRow(ctx, tx, group)
		if err != nil {
			return err
		}
		if decided == "" {
			return &Error{Code: CodeNotFound, Msg: "nobody owns " + group + "; assign it instead"}
		}
		var u, t sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT owner_user_pk, owner_team_pk FROM group_owner WHERE group_id = ?`, decided).Scan(&u, &t); err != nil {
			return err
		}
		if out.From, err = ownerName(ctx, tx, u, t); err != nil {
			return err
		}
		if decided != group {
			out.From += " (through " + decided + ")"
		}
		affected, err := groupVersions(ctx, tx, group, decided)
		if err != nil {
			return err
		}
		for _, r := range affected {
			if !r.shared && r.state != "promoted" {
				out.Affected = append(out.Affected, r.coord())
			}
		}
		subjects, err := referrers(ctx, tx, affected)
		if err != nil {
			return err
		}
		subjects = append(subjects, affected...)
		before, err := r5Breaks(ctx, tx, subjects)
		if err != nil {
			return err
		}
		out.Existing = len(before)
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO group_owner (group_id, owner_user_pk, owner_team_pk) VALUES (?, ?, ?)
			ON CONFLICT (group_id) DO UPDATE SET owner_user_pk = excluded.owner_user_pk, owner_team_pk = excluded.owner_team_pk`,
			group, user, team); err != nil {
			return err
		}
		after, err := r5Breaks(ctx, tx, subjects)
		if err != nil {
			return err
		}
		for _, b := range after {
			if !slices.Contains(before, b) {
				out.Breaks = append(out.Breaks, b)
			}
		}
		var lines []string
		for _, b := range out.Breaks {
			lines = append(lines, b.Path+" "+b.Msg)
		}
		out.Digest = digest([]string{out.From, out.To}, out.Affected, lines)
		if confirm == "" {
			return errDryRun
		}
		if confirm != out.Digest {
			return &Error{Code: CodeConflict, Msg: "the reassignment report changed since it was reviewed; review it again"}
		}
		out.Applied = true
		return audit(ctx, tx, p.PK, nil, "group.reassign", group,
			map[string]any{"from": out.From, "to": out.To, "affected": len(out.Affected), "breaks": len(out.Breaks)})
	})
	if errors.Is(err, errDryRun) {
		err = nil
	}
	if err != nil {
		return nil, err
	}
	return out, nil
}

func ownerName(ctx context.Context, q querier, u, t sql.NullInt64) (string, error) {
	var name string
	if u.Valid {
		err := q.QueryRowContext(ctx, `SELECT name FROM principal WHERE pk = ?`, u.Int64).Scan(&name)
		return "user " + name, err
	}
	err := q.QueryRowContext(ctx, `SELECT name FROM team WHERE pk = ?`, t.Int64).Scan(&name)
	return "team " + name, err
}

// groupVersions are the unpurged versions in group and beneath it whose
// owner is decided by the group_owner row of decided: the ones a new
// owner for group would move.
func groupVersions(ctx context.Context, q querier, group, decided string) ([]*row, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+rowColsNoContent+`
		WHERE (a.group_id = ? OR a.group_id LIKE ? ESCAPE '\') AND v.status <> 'purged'
		ORDER BY a.group_id, a.artifact_id, v.major, v.minor, v.patch, v.snapshot`, group, likePrefix(group+"."))
	if err != nil {
		return nil, err
	}
	all, err := scanRows(rows)
	if err != nil {
		return nil, err
	}
	var out []*row
	for _, r := range all {
		if g, err := ownerRow(ctx, q, r.group); err != nil {
			return nil, err
		} else if g == decided {
			out = append(out, r)
		}
	}
	return out, nil
}

// ownerRow is the group_id of the group_owner row that decides group's
// owner, or "" when none does.
func ownerRow(ctx context.Context, q querier, group string) (string, error) {
	for g := group; g != ""; g = parentGroup(g) {
		var n int
		if err := q.QueryRowContext(ctx, `SELECT count(*) FROM group_owner WHERE group_id = ?`, g).Scan(&n); err != nil {
			return "", err
		}
		if n > 0 {
			return g, nil
		}
	}
	return "", nil
}

func likePrefix(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s) + "%"
}

func scanRows(rows *sql.Rows) ([]*row, error) {
	defer rows.Close()
	var out []*row
	for rows.Next() {
		r, err := scanRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// referrers are the unpurged versions outside targets whose edges point
// at one of targets' artifacts.
func referrers(ctx context.Context, q querier, targets []*row) ([]*row, error) {
	in := map[int64]bool{}
	arts := map[int64]bool{}
	for _, r := range targets {
		in[r.pk] = true
		arts[r.artifactPK] = true
	}
	seen := map[int64]bool{}
	var out []*row
	for art := range arts {
		rows, err := q.QueryContext(ctx, `SELECT `+rowColsNoContent+`
			WHERE v.status <> 'purged' AND v.pk IN (
			  SELECT e.subject_version_pk FROM edge e WHERE e.removed_at IS NULL AND e.object_pk = ? AND e.subject_version_pk IS NOT NULL
			  UNION
			  SELECT v2.pk FROM edge e JOIN version v2 ON v2.artifact_pk = e.subject_pk
			  WHERE e.removed_at IS NULL AND e.object_pk = ? AND e.subject_version_pk IS NULL)`, art, art)
		if err != nil {
			return nil, err
		}
		rs, err := scanRows(rows)
		if err != nil {
			return nil, err
		}
		for _, r := range rs {
			if !in[r.pk] && !seen[r.pk] {
				seen[r.pk] = true
				out = append(out, r)
			}
		}
	}
	return out, nil
}

// r5Breaks runs rule R5 over the references of each version: its derived
// edges and its artifact's manual edges. Shared versions are checked
// against the shared rule (shared or system targets only).
func r5Breaks(ctx context.Context, q querier, versions []*row) ([]validate.Issue, error) {
	var out []validate.Issue
	for _, r := range versions {
		if r.state == "promoted" {
			continue // its release stands for it
		}
		refs, err := edgeRefs(ctx, q, r)
		if err != nil {
			return nil, err
		}
		var issues []validate.Issue
		if r.shared {
			// Manual edges annotate; what everyone must see is what the
			// entry needs (Share refuses unshared manual targets).
			issues, err = sharedAudience(ctx, q, derivedOnly(refs))
		} else {
			issues, err = audience(ctx, q, r.group, refs)
		}
		if err != nil {
			return nil, err
		}
		for _, i := range issues {
			i.Msg = r.coord() + ": " + i.Msg
			out = append(out, i)
		}
	}
	return out, nil
}

// edgeRefs lists a version's references with their current targets, as
// the registry stands rather than as any caller sees it. A floating
// reference targets the newest usable release in its major, or for a
// shared entry the newest shared one; dangling references are left out.
func edgeRefs(ctx context.Context, q querier, r *row) ([]ref, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT e.object_coord, ifnull(e.source_field, ''), e.object_pk, e.object_version_pk FROM edge e
		WHERE e.removed_at IS NULL AND e.object_pk IS NOT NULL
		  AND (e.subject_version_pk = ? OR (e.subject_version_pk IS NULL AND e.subject_pk = ?))
		ORDER BY e.pk`, r.pk, r.artifactPK)
	if err != nil {
		return nil, err
	}
	type edge struct {
		coord, field string
		art          int64
		ver          sql.NullInt64
	}
	var edges []edge
	for rows.Next() {
		var e edge
		if err := rows.Scan(&e.coord, &e.field, &e.art, &e.ver); err != nil {
			rows.Close()
			return nil, err
		}
		edges = append(edges, e)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var out []ref
	for _, e := range edges {
		var t *row
		switch {
		case e.ver.Valid:
			t, err = scanRow(q.QueryRowContext(ctx, `SELECT `+rowColsNoContent+` WHERE v.pk = ?`, e.ver.Int64))
		case r.shared:
			t, err = newestShared(ctx, q, e.art, e.coord)
		default:
			t, err = newestUsable(ctx, q, e.art, e.coord)
		}
		if errors.Is(err, sql.ErrNoRows) || (err == nil && t == nil) {
			continue
		}
		if err != nil {
			return nil, err
		}
		path := "related"
		if e.field != "" {
			path = "metadata." + e.field
		}
		out = append(out, ref{path: path, coord: e.coord, target: &validate.Target{Coord: t.coord(), Kind: t.kind, Release: t.state == "release"}})
	}
	return out, nil
}

// newestUsable is the newest active or deprecated release of an artifact,
// within the major a floating coordinate names.
func newestUsable(ctx context.Context, q querier, art int64, coord string) (*row, error) {
	where, args := "", []any{art}
	if _, _, vs, _ := splitCoord(coord); strings.HasSuffix(vs, ".x") {
		where = ` AND v.major = ?`
		args = append(args, strings.TrimSuffix(vs, ".x"))
	}
	return scanRow(q.QueryRowContext(ctx, `SELECT `+rowColsNoContent+`
		WHERE v.artifact_pk = ? AND v.state = 'release' AND v.released_at IS NOT NULL AND v.status IN ('active','deprecated')`+where+`
		ORDER BY v.major DESC, v.minor DESC, v.patch DESC LIMIT 1`, args...))
}

func derivedOnly(refs []ref) []ref {
	var out []ref
	for _, e := range refs {
		if e.path != "related" {
			out = append(out, e)
		}
	}
	return out
}

// sharedAudience is rule R5 for a shared entry: everyone sees it, so it
// references shared or system entries only.
func sharedAudience(ctx context.Context, q querier, refs []ref) ([]validate.Issue, error) {
	var out []validate.Issue
	for _, e := range refs {
		ok, err := sharedOrSystem(ctx, q, e.target.Coord)
		if err != nil {
			return nil, err
		}
		if !ok {
			out = append(out, validate.Issue{Layer: "3", Rule: "R5", Path: e.path,
				Msg: e.target.Coord + " is not shared, but everyone can see this entry"})
		}
	}
	return out, nil
}

func sharedOrSystem(ctx context.Context, q querier, coord string) (bool, error) {
	g, _, _, _ := splitCoord(coord)
	if systemGroup(g) {
		return true, nil
	}
	pk, err := versionPK(ctx, q, coord)
	if err != nil {
		return false, err
	}
	var shared bool
	err = q.QueryRowContext(ctx, `SELECT shared FROM version WHERE pk = ?`, pk).Scan(&shared)
	return shared, err
}

// Share makes a release visible to every user (an admin's call). Rule R5:
// a shared entry references shared or system entries only. With closure,
// the releases it depends on (derived edges, as resolve walks them) are
// shared too, recursively; without it, an unshared one refuses the share
// and is named. Manual edges never widen a share: an unshared manual
// target refuses it.
func (s *Service) Share(ctx context.Context, p *Principal, coord string, closure bool) ([]string, error) {
	if err := requireAdmin(p, "share entries"); err != nil {
		return nil, err
	}
	var out []string
	err := s.st.Tx(ctx, func(tx *sql.Tx) error {
		root, err := anyRow(ctx, tx, coord)
		if err != nil {
			return err
		}
		if root.status == "purged" || !root.released() {
			return &Error{Code: CodeConflict, Msg: coord + " is not a release; only releases are shared"}
		}
		if root.shared {
			return &Error{Code: CodeConflict, Msg: coord + " is already shared"}
		}
		queue, seen := []*row{root}, map[int64]bool{root.pk: true}
		var blocked []validate.Issue
		for len(queue) > 0 {
			r := queue[0]
			queue = queue[1:]
			out = append(out, r.coord())
			refs, err := edgeRefs(ctx, tx, r)
			if err != nil {
				return err
			}
			for _, e := range refs {
				ok, err := sharedOrSystem(ctx, tx, e.target.Coord)
				if err != nil {
					return err
				}
				if ok {
					continue
				}
				t, err := anyRow(ctx, tx, e.target.Coord)
				if err != nil {
					return err
				}
				if !pinned(e.coord) && e.path != "related" {
					// Once shared, a floating reference resolves among
					// shared releases: one already there will do.
					if ns, err := newestShared(ctx, tx, t.artifactPK, e.coord); err != nil {
						return err
					} else if ns != nil {
						continue
					}
				}
				switch {
				case seen[t.pk]:
				case e.path == "related":
					blocked = append(blocked, validate.Issue{Layer: "3", Rule: "R5", Path: e.path,
						Msg: fmt.Sprintf("%s is related to %s, which is not shared; unrelate it or share it first", r.coord(), t.coord())})
				case !closure:
					blocked = append(blocked, validate.Issue{Layer: "3", Rule: "R5", Path: e.path,
						Msg: fmt.Sprintf("%s references %s, which is not shared; share with closure, or share it first", r.coord(), t.coord())})
				case !t.released():
					blocked = append(blocked, validate.Issue{Layer: "3", Rule: "R5", Path: e.path,
						Msg: fmt.Sprintf("%s references %s, a SNAPSHOT, which can't be shared", r.coord(), t.coord())})
				default:
					seen[t.pk] = true
					queue = append(queue, t)
				}
			}
		}
		if len(blocked) > 0 {
			return invalid("sharing "+coord+" would show everyone references they can't see", blocked)
		}
		for pk := range seen {
			if _, err := tx.ExecContext(ctx, `UPDATE version SET shared = 1, shared_at = strftime('%Y-%m-%dT%H:%M:%fZ','now') WHERE pk = ?`, pk); err != nil {
				return err
			}
		}
		return audit(ctx, tx, p.PK, nil, "share", coord, map[string]any{"closure": closure, "shared": out})
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// DisablePrincipal disables a principal; a user's agents go with them.
// Its tokens stop working at once. The last enabled admin can't be
// disabled.
func (s *Service) DisablePrincipal(ctx context.Context, p *Principal, name string) error {
	if err := requireAdmin(p, "disable principals"); err != nil {
		return err
	}
	return s.st.Tx(ctx, func(tx *sql.Tx) error {
		var pk int64
		var admin bool
		err := tx.QueryRowContext(ctx, `SELECT pk, is_admin FROM principal WHERE name = ? AND disabled_at IS NULL`, name).Scan(&pk, &admin)
		if errors.Is(err, sql.ErrNoRows) {
			return &Error{Code: CodeNotFound, Msg: "no enabled principal " + name}
		}
		if err != nil {
			return err
		}
		if admin {
			var n int
			if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM principal WHERE is_admin = 1 AND disabled_at IS NULL`).Scan(&n); err != nil {
				return err
			}
			if n == 1 {
				return &Error{Code: CodeConflict, Msg: name + " is the last enabled admin"}
			}
		}
		// As with RemoveMember, a team with members keeps a maintainer.
		var team string
		err = tx.QueryRowContext(ctx, `
			SELECT t.name FROM team_member m JOIN team t ON t.pk = m.team_pk
			WHERE m.principal_pk = ? AND m.role = 'maintainer'
			  AND NOT EXISTS (SELECT 1 FROM team_member o JOIN principal op ON op.pk = o.principal_pk
			                  WHERE o.team_pk = m.team_pk AND o.role = 'maintainer' AND o.principal_pk <> m.principal_pk AND op.disabled_at IS NULL)
			  AND EXISTS (SELECT 1 FROM team_member o JOIN principal op ON op.pk = o.principal_pk
			              WHERE o.team_pk = m.team_pk AND o.principal_pk <> m.principal_pk AND op.disabled_at IS NULL)
			ORDER BY t.name LIMIT 1`, pk).Scan(&team)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if team != "" {
			return &Error{Code: CodeConflict, Msg: fmt.Sprintf("%s is the only maintainer of team %s; make someone else maintainer first", name, team)}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE principal SET disabled_at = strftime('%Y-%m-%dT%H:%M:%fZ','now') WHERE pk = ?`, pk); err != nil {
			return err
		}
		return audit(ctx, tx, p.PK, nil, "principal.disable", name, nil)
	})
}
