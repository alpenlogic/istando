package registry

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Principal types (SPEC section 6).
const (
	User   = "user"
	Agent  = "agent"
	System = "system"
)

// Principal is an authenticated caller. A request never declares who it
// is: principals come from Authenticate or, for offline administration,
// from PrincipalByName.
type Principal struct {
	PK    int64
	Name  string
	Type  string
	Admin bool
	// adminWithheld: the principal is an admin, but this request's token
	// carries no admin rights (token.admin = 0), so Admin is false.
	adminWithheld bool
	// User is the user an agent acts for; nil for users and systems. An
	// agent is an extension of its user: it sees what the user sees and,
	// unless narrowed, may do what the user may.
	User *Principal
	// Grants are a system principal's permissions ("generate:toml",
	// "write:<group>"). For an agent they narrow it: when any write:
	// grant is present, the agent writes only in those groups.
	Grants []string
}

// person is the user whose permissions apply: the agent's user, or the
// principal itself.
func (p *Principal) person() *Principal {
	if p.User != nil {
		return p.User
	}
	return p
}

func (p *Principal) has(perm string) bool { return slices.Contains(p.Grants, perm) }

// writesIn reports whether p's write: grants cover group (a grant covers
// its subtree). ok is false when p has no write: grants at all.
func (p *Principal) writesIn(group string) (covered, ok bool) {
	for _, g := range p.Grants {
		if w, found := strings.CutPrefix(g, "write:"); found {
			ok = true
			if group == w || strings.HasPrefix(group, w+".") {
				return true, true
			}
		}
	}
	return false, ok
}

// actingFor is the audit's on_behalf_of column: an agent's user.
func (p *Principal) actingFor() any {
	if p.User != nil {
		return p.User.PK
	}
	return nil
}

// ErrUnauthenticated is the only answer to a bad, expired or revoked
// token, or a disabled principal; it never says which.
var ErrUnauthenticated = errors.New("unauthenticated")

// tokenPrefix marks Istando tokens, so scanners and people can recognise
// one that leaks.
const tokenPrefix = "ist_"

func tokenHash(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}

// Authenticate returns the principal a bearer token belongs to.
func (s *Service) Authenticate(ctx context.Context, token string) (*Principal, error) {
	if !strings.HasPrefix(token, tokenPrefix) {
		return nil, ErrUnauthenticated
	}
	now := time.Now().UTC().Format(timeFormat)
	var pk int64
	var tokenAdmin bool
	err := s.st.DB.QueryRowContext(ctx, `
		SELECT t.principal_pk, t.admin FROM token t JOIN principal p ON p.pk = t.principal_pk
		WHERE t.token_sha256 = ? AND t.revoked_at IS NULL
		  AND (t.expires_at IS NULL OR t.expires_at > ?) AND p.disabled_at IS NULL`,
		tokenHash(token), now).Scan(&pk, &tokenAdmin)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrUnauthenticated
	}
	if err != nil {
		return nil, err
	}
	p, err := loadPrincipal(ctx, s.st.DB, `pk = ?`, pk)
	if errors.Is(err, errDisabled) {
		return nil, ErrUnauthenticated
	}
	if err == nil && p.Admin && !tokenAdmin {
		p.Admin, p.adminWithheld = false, true
	}
	return p, err
}

// PrincipalByName loads an enabled principal for offline administration
// (istando-server commands run by whoever holds the database file).
func (s *Service) PrincipalByName(ctx context.Context, name string) (*Principal, error) {
	p, err := loadPrincipal(ctx, s.st.DB, `name = ?`, name)
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, errDisabled) {
		return nil, fmt.Errorf("no enabled principal named %q", name)
	}
	return p, err
}

var errDisabled = errors.New("principal disabled")

func loadPrincipal(ctx context.Context, q querier, where string, arg any) (*Principal, error) {
	p := &Principal{}
	var actsFor sql.NullInt64
	var disabled sql.NullString
	err := q.QueryRowContext(ctx, `SELECT pk, name, type, is_admin, acts_for_pk, disabled_at FROM principal WHERE `+where, arg).
		Scan(&p.PK, &p.Name, &p.Type, &p.Admin, &actsFor, &disabled)
	if err != nil {
		return nil, err
	}
	if disabled.Valid {
		return nil, errDisabled
	}
	if actsFor.Valid {
		// Disabling a user disables all of their agents.
		if p.User, err = loadPrincipal(ctx, q, `pk = ?`, actsFor.Int64); err != nil {
			return nil, err
		}
	}
	rows, err := q.QueryContext(ctx, `SELECT permission FROM grant WHERE principal_pk = ? ORDER BY permission`, p.PK)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var g string
		if err := rows.Scan(&g); err != nil {
			return nil, err
		}
		p.Grants = append(p.Grants, g)
	}
	return p, rows.Err()
}

var usernameRE = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)

// NewPrincipal describes a principal to create.
type NewPrincipal struct {
	Name   string
	Type   string
	Admin  bool   // users only
	User   string // agents: the user it belongs to, fixed for life
	Grants []string
}

// InitAdmin creates the first admin user and returns its token. It works
// only while no admin exists, so it can't be used to mint a second one.
func (s *Service) InitAdmin(ctx context.Context, name string) (token string, err error) {
	err = s.st.Tx(ctx, func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM principal WHERE is_admin = 1`).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return &Error{Code: CodeConflict, Msg: "an admin already exists; admins create users and tokens"}
		}
		pk, err := insertPrincipal(ctx, tx, NewPrincipal{Name: name, Type: User, Admin: true}, nil)
		if err != nil {
			return err
		}
		if token, err = issueToken(ctx, tx, pk, nil, true); err != nil {
			return err
		}
		return audit(ctx, tx, pk, nil, "principal.init-admin", name, nil)
	})
	return token, err
}

// CreatePrincipal creates a user, agent or system principal. Admin only.
func (s *Service) CreatePrincipal(ctx context.Context, actor *Principal, np NewPrincipal) error {
	if err := requireAdmin(actor, "create principals"); err != nil {
		return err
	}
	return s.st.Tx(ctx, func(tx *sql.Tx) error {
		var user *int64
		if np.Type == Agent {
			u, err := loadPrincipal(ctx, tx, `name = ?`, np.User)
			if err != nil || u.Type != User {
				return &Error{Code: CodeInvalid, Msg: fmt.Sprintf("an agent belongs to a user; no enabled user %q", np.User)}
			}
			user = &u.PK
		} else if np.User != "" {
			return &Error{Code: CodeInvalid, Msg: "only agents belong to a user"}
		}
		pk, err := insertPrincipal(ctx, tx, np, user)
		if err != nil {
			return err
		}
		for _, g := range np.Grants {
			if err := checkGrant(np.Type, g); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO grant (principal_pk, permission, granted_by_pk) VALUES (?, ?, ?)`, pk, g, actor.PK); err != nil {
				return err
			}
		}
		return audit(ctx, tx, actor.PK, nil, "principal.create", np.Name, map[string]any{"type": np.Type, "admin": np.Admin, "grants": np.Grants})
	})
}

func insertPrincipal(ctx context.Context, tx *sql.Tx, np NewPrincipal, user *int64) (int64, error) {
	if !usernameRE.MatchString(np.Name) {
		return 0, &Error{Code: CodeInvalid, Msg: fmt.Sprintf("principal name %q must match %s", np.Name, usernameRE)}
	}
	switch np.Type {
	case User, Agent, System:
	default:
		return 0, &Error{Code: CodeInvalid, Msg: fmt.Sprintf("principal type %q is not user, agent or system", np.Type)}
	}
	if np.Admin && np.Type != User {
		return 0, &Error{Code: CodeInvalid, Msg: "only users can be admins"}
	}
	r, err := tx.ExecContext(ctx, `INSERT INTO principal (name, type, is_admin, acts_for_pk) VALUES (?, ?, ?, ?)`,
		np.Name, np.Type, np.Admin, user)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return 0, &Error{Code: CodeConflict, Msg: fmt.Sprintf("a principal named %q exists", np.Name)}
		}
		return 0, err
	}
	return r.LastInsertId()
}

// checkGrant accepts the permissions Go understands: generate:<kind> for
// system principals, write:<group> for systems and (as narrowing) agents.
func checkGrant(typ, g string) error {
	verb, arg, _ := strings.Cut(g, ":")
	switch {
	case arg == "":
	case verb == "generate" && typ == System:
		return nil
	case verb == "write" && (typ == System || typ == Agent):
		return nil
	}
	return &Error{Code: CodeInvalid, Msg: fmt.Sprintf("grant %q is not valid for a %s", g, typ)}
}

// TokenOptions shape a new token.
type TokenOptions struct {
	Expires *time.Time // nil: no expiry
	// NoAdmin issues a token without its principal's admin rights: an
	// admin's everyday token, so the admin token can be kept locked away.
	NoAdmin bool
}

// IssueToken issues a bearer token for a principal and returns it. Only
// its hash is stored; the token is shown once. Admin only.
func (s *Service) IssueToken(ctx context.Context, actor *Principal, name string, opt TokenOptions) (token string, err error) {
	if err := requireAdmin(actor, "issue tokens"); err != nil {
		return "", err
	}
	err = s.st.Tx(ctx, func(tx *sql.Tx) error {
		p, err := loadPrincipal(ctx, tx, `name = ?`, name)
		if err != nil {
			return &Error{Code: CodeNotFound, Msg: fmt.Sprintf("no enabled principal named %q", name)}
		}
		if token, err = issueToken(ctx, tx, p.PK, opt.Expires, !opt.NoAdmin); err != nil {
			return err
		}
		return audit(ctx, tx, actor.PK, nil, "token.issue", name, map[string]any{"admin": !opt.NoAdmin})
	})
	return token, err
}

func issueToken(ctx context.Context, tx *sql.Tx, principal int64, expires *time.Time, admin bool) (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	token := tokenPrefix + base64.RawURLEncoding.EncodeToString(b)
	var exp any
	if expires != nil {
		exp = expires.UTC().Format(timeFormat)
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO token (principal_pk, token_sha256, expires_at, admin) VALUES (?, ?, ?, ?)`,
		principal, tokenHash(token), exp, admin)
	return token, err
}

// RevokeTokens revokes every live token of a principal. Admin only.
func (s *Service) RevokeTokens(ctx context.Context, actor *Principal, name string) (int64, error) {
	if err := requireAdmin(actor, "revoke tokens"); err != nil {
		return 0, err
	}
	var n int64
	err := s.st.Tx(ctx, func(tx *sql.Tx) error {
		r, err := tx.ExecContext(ctx, `
			UPDATE token SET revoked_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
			WHERE revoked_at IS NULL AND principal_pk = (SELECT pk FROM principal WHERE name = ?)`, name)
		if err != nil {
			return err
		}
		n, _ = r.RowsAffected()
		return audit(ctx, tx, actor.PK, nil, "token.revoke", name, map[string]any{"revoked": n})
	})
	return n, err
}

// requireAdmin admits admin users only. Administration is for people: an
// admin's agent gets "needs user".
func requireAdmin(p *Principal, what string) error {
	if p.Type == Agent && p.User.Admin {
		return &Error{Code: CodeNeedsUser, Msg: "only a person can " + what, NeedsUser: &NeedsUser{Action: what, Confirmers: []string{p.User.Name}}}
	}
	if p.adminWithheld {
		return &Error{Code: CodeForbidden, Msg: "only an admin can " + what + "; this token has no admin rights, so use your admin token (istando -admin)"}
	}
	if p.Type != User || !p.Admin {
		return &Error{Code: CodeForbidden, Msg: "only an admin can " + what}
	}
	return nil
}
