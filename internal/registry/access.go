package registry

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

// Roles in a group, weakest first (SPEC section 7).
const (
	roleNone       = 0
	roleMember     = 1
	roleMaintainer = 2
)

var roleNames = map[string]int{"member": roleMember, "maintainer": roleMaintainer}

// owner is who owns a groupId: a user, a team, or the system (registry.*).
type owner struct {
	user, team int64
	system     bool
}

func systemGroup(group string) bool {
	return group == "registry" || strings.HasPrefix(group, "registry.")
}

// ownerOf finds the most specific owner of group: an explicit group_owner
// row on the group or its nearest dotted ancestor, or the implicit owner
// of user.<name> and the groups beneath it. ok is false when nobody owns
// it (an admin assigns groups).
func ownerOf(ctx context.Context, q querier, group string) (o owner, ok bool, err error) {
	if systemGroup(group) {
		return owner{system: true}, true, nil
	}
	for g := group; g != ""; g = parentGroup(g) {
		var u, t sql.NullInt64
		err := q.QueryRowContext(ctx, `SELECT owner_user_pk, owner_team_pk FROM group_owner WHERE group_id = ?`, g).Scan(&u, &t)
		switch {
		case err == nil:
			return owner{user: u.Int64, team: t.Int64}, true, nil
		case !errors.Is(err, sql.ErrNoRows):
			return o, false, err
		}
		if name, found := strings.CutPrefix(g, "user."); found && !strings.Contains(name, ".") {
			err := q.QueryRowContext(ctx, `SELECT pk FROM principal WHERE name = ? AND type = 'user'`, name).Scan(&o.user)
			if errors.Is(err, sql.ErrNoRows) {
				return o, false, nil
			}
			return o, err == nil, err
		}
	}
	return o, false, nil
}

func parentGroup(g string) string {
	i := strings.LastIndexByte(g, '.')
	if i < 0 {
		return ""
	}
	return g[:i]
}

// role is p's role in group as its person (an agent has its user's role).
// Admins maintain the system groups. A system principal is a member of
// the groups its write: grants cover.
func role(ctx context.Context, q querier, p *Principal, group string) (int, error) {
	if p.Type == System {
		if covered, _ := p.writesIn(group); covered {
			return roleMember, nil
		}
		return roleNone, nil
	}
	u := p.person()
	o, ok, err := ownerOf(ctx, q, group)
	if err != nil || !ok {
		return roleNone, err
	}
	switch {
	case o.system:
		if u.Admin {
			return roleMaintainer, nil
		}
		return roleNone, nil
	case o.user != 0:
		if o.user == u.PK {
			return roleMaintainer, nil // a user maintains their own groups
		}
		return roleNone, nil
	}
	var r string
	err = q.QueryRowContext(ctx, `SELECT role FROM team_member WHERE team_pk = ? AND principal_pk = ?`, o.team, u.PK).Scan(&r)
	if errors.Is(err, sql.ErrNoRows) {
		return roleNone, nil
	}
	return roleNames[r], err
}

// writeRole is role, narrowed for an agent whose write: grants don't
// cover group (narrowing never adds anything).
func writeRole(ctx context.Context, q querier, p *Principal, group string) (int, error) {
	if p.Type == Agent {
		if covered, narrowed := p.writesIn(group); narrowed && !covered {
			return roleNone, nil
		}
	}
	return role(ctx, q, p, group)
}

// canSee reports whether p sees entries of group: system groups and shared
// releases are visible to everyone, the rest to those with a role there.
// Invisible means nonexistent (SPEC section 7).
func canSee(ctx context.Context, q querier, p *Principal, group string, shared bool) (bool, error) {
	if shared || systemGroup(group) {
		return true, nil
	}
	r, err := role(ctx, q, p, group)
	return r > roleNone, err
}

// confirmers lists the users who hold at least minRole in group, for a
// "needs user" result.
func confirmers(ctx context.Context, q querier, group string, minRole int) ([]string, error) {
	o, ok, err := ownerOf(ctx, q, group)
	if err != nil || !ok {
		return nil, err
	}
	var rows *sql.Rows
	switch {
	case o.system:
		rows, err = q.QueryContext(ctx, `SELECT name FROM principal WHERE is_admin = 1 AND disabled_at IS NULL ORDER BY name`)
	case o.user != 0:
		rows, err = q.QueryContext(ctx, `SELECT name FROM principal WHERE pk = ? AND disabled_at IS NULL`, o.user)
	default:
		roles := []string{"maintainer"}
		if minRole <= roleMember {
			roles = append(roles, "member")
		}
		rows, err = q.QueryContext(ctx, `
			SELECT p.name FROM team_member m JOIN principal p ON p.pk = m.principal_pk
			WHERE m.team_pk = ? AND m.role IN (`+placeholders(len(roles))+`) AND p.disabled_at IS NULL
			ORDER BY p.name`, append([]any{o.team}, anySlice(roles)...)...)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

func placeholders(n int) string { return strings.TrimSuffix(strings.Repeat("?,", n), ",") }

func anySlice[T any](xs []T) []any {
	out := make([]any, len(xs))
	for i, x := range xs {
		out[i] = x
	}
	return out
}

// visibleGroupsSQL is a SQL condition (over artifact a, version v) that
// keeps every row p may see, and little else: shared releases, system
// groups, and the subtrees of the groups p has a role in. It is a
// superset: a deeper group_owner row can give a subgroup to someone else,
// so callers still check canSee.
func visibleGroupsSQL(ctx context.Context, q querier, p *Principal) (string, []any, error) {
	roots, err := roleRoots(ctx, q, p)
	if err != nil {
		return "", nil, err
	}
	conds := []string{"v.shared = 1", "a.group_id = 'registry'", "substr(a.group_id, 1, 9) = 'registry.'"}
	var args []any
	for _, r := range roots {
		conds = append(conds, "a.group_id = ?", "substr(a.group_id, 1, ?) = ?")
		args = append(args, r, len(r)+1, r+".")
	}
	return "(" + strings.Join(conds, " OR ") + ")", args, nil
}

// roleRoots lists the groups where p's person has a role by ownership:
// user.<name>, groups owned by the user, and groups owned by their teams.
// A system principal's roots are its write: grants.
func roleRoots(ctx context.Context, q querier, p *Principal) ([]string, error) {
	if p.Type == System {
		var out []string
		for _, g := range p.Grants {
			if w, ok := strings.CutPrefix(g, "write:"); ok {
				out = append(out, w)
			}
		}
		return out, nil
	}
	u := p.person()
	out := []string{"user." + u.Name}
	rows, err := q.QueryContext(ctx, `
		SELECT group_id FROM group_owner WHERE owner_user_pk = ?
		UNION SELECT o.group_id FROM group_owner o JOIN team_member m ON m.team_pk = o.owner_team_pk WHERE m.principal_pk = ?`,
		u.PK, u.PK)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var g string
		if err := rows.Scan(&g); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}
