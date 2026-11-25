package registry

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"istando.dev/internal/scan"
	"istando.dev/internal/validate"
)

// An artifact's name and aliases are what people and agents call it, for
// search only: they are never an address, so they need not be unique and
// change nothing about resolution. They belong to the artifact, not a
// version, so they hold across releases and change without a new one.
const (
	MaxNameChars  = 100
	MaxAliasChars = 64
	MaxAliases    = 32
)

// SetName sets an artifact's display name; an empty name clears it.
// subject is groupId:artifactId. It needs write access to the group.
func (s *Service) SetName(ctx context.Context, p *Principal, subject, name string) error {
	name = normName(name)
	if name != "" {
		if err := checkName("name", name, MaxNameChars); err != nil {
			return err
		}
	}
	return s.st.Tx(ctx, func(tx *sql.Tx) error {
		sub, err := s.writableArtifact(ctx, tx, p, subject)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE artifact SET name = ? WHERE pk = ?`, nullString(name), sub.pk); err != nil {
			return err
		}
		if err := refreshNames(ctx, tx, sub.pk); err != nil {
			return err
		}
		return audit(ctx, tx, p.PK, p.actingFor(), "set-name", sub.group+":"+sub.art, map[string]any{"name": name})
	})
}

// Alias adds aliases to an artifact; ones it already has (ignoring case)
// are left as they are.
func (s *Service) Alias(ctx context.Context, p *Principal, subject string, aliases []string) error {
	return s.realias(ctx, p, subject, aliases, true)
}

// Unalias removes aliases from an artifact, ignoring case.
func (s *Service) Unalias(ctx context.Context, p *Principal, subject string, aliases []string) error {
	return s.realias(ctx, p, subject, aliases, false)
}

func (s *Service) realias(ctx context.Context, p *Principal, subject string, aliases []string, add bool) error {
	if len(aliases) == 0 {
		return invalid("name at least one alias", nil)
	}
	norm := make([]string, len(aliases))
	for i, a := range aliases {
		norm[i] = normName(a)
		if add {
			if err := checkName(fmt.Sprintf("aliases[%d]", i), norm[i], MaxAliasChars); err != nil {
				return err
			}
		}
	}
	return s.st.Tx(ctx, func(tx *sql.Tx) error {
		sub, err := s.writableArtifact(ctx, tx, p, subject)
		if err != nil {
			return err
		}
		for _, a := range norm {
			q := `DELETE FROM artifact_alias WHERE artifact_pk = ? AND alias = ?`
			if add {
				q = `INSERT OR IGNORE INTO artifact_alias (artifact_pk, alias) VALUES (?, ?)`
			}
			if _, err := tx.ExecContext(ctx, q, sub.pk, a); err != nil {
				return err
			}
		}
		if add {
			var n int
			if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM artifact_alias WHERE artifact_pk = ?`, sub.pk).Scan(&n); err != nil {
				return err
			}
			if n > MaxAliases {
				return invalid(fmt.Sprintf("%s would have %d aliases; the limit is %d", sub.group+":"+sub.art, n, MaxAliases), nil)
			}
		}
		if err := refreshNames(ctx, tx, sub.pk); err != nil {
			return err
		}
		op := "unalias"
		if add {
			op = "alias"
		}
		return audit(ctx, tx, p.PK, p.actingFor(), op, sub.group+":"+sub.art, map[string]any{"aliases": norm})
	})
}

// writableArtifact finds the artifact named by groupId:artifactId, if p
// may write to its group.
func (s *Service) writableArtifact(ctx context.Context, tx *sql.Tx, p *Principal, coord string) (*subject, error) {
	g, a, v, ok := splitCoord(coord)
	if !ok || v != "" {
		return nil, invalid(fmt.Sprintf("subject %q: name the artifact (groupId:artifactId); names belong to the artifact, not a version", coord), nil)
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
	if ok, err := canSee(ctx, tx, p, g, false); err != nil {
		return nil, err
	} else if !ok {
		return nil, notFound(g + ":" + a)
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

// normName trims a name and collapses runs of white space to one space.
func normName(s string) string { return strings.Join(strings.Fields(s), " ") }

// checkName applies the rules for a name or alias: not empty, not too
// long, no control characters, and nothing the secret scanners flag
// (names are shown to everyone who sees the artifact).
func checkName(path, s string, max int) error {
	switch n := utf8.RuneCountInString(s); {
	case n == 0:
		return invalid(path+" is empty", nil)
	case n > max:
		return invalid(fmt.Sprintf("%s is %d characters; the limit is %d", path, n, max), nil)
	}
	if strings.ContainsFunc(s, unicode.IsControl) {
		return invalid(path+" has a control character", nil)
	}
	if hits := scan.Text(path, s); len(hits) > 0 {
		var issues []validate.Issue
		for _, h := range hits {
			issues = append(issues, validate.Issue{Layer: "3", Rule: "R3", Path: path, Offset: h.Offset, Scanner: h.Rule,
				Msg: "looks like a secret or personal data; names are shown to everyone who sees the artifact"})
		}
		return invalid(path+" is rejected", issues)
	}
	return nil
}

// artifactNames reads an artifact's name (empty if none) and aliases.
func artifactNames(ctx context.Context, q querier, artPK int64) (string, []string, error) {
	var name sql.NullString
	if err := q.QueryRowContext(ctx, `SELECT name FROM artifact WHERE pk = ?`, artPK).Scan(&name); err != nil {
		return "", nil, err
	}
	rows, err := q.QueryContext(ctx, `SELECT alias FROM artifact_alias WHERE artifact_pk = ? ORDER BY alias`, artPK)
	if err != nil {
		return "", nil, err
	}
	defer rows.Close()
	var aliases []string
	for rows.Next() {
		var a string
		if err := rows.Scan(&a); err != nil {
			return "", nil, err
		}
		aliases = append(aliases, a)
	}
	return name.String, aliases, rows.Err()
}

// namesText is what search indexes for an artifact's names.
func namesText(ctx context.Context, q querier, artPK int64) (any, error) {
	name, aliases, err := artifactNames(ctx, q, artPK)
	if err != nil {
		return nil, err
	}
	return nullString(strings.TrimSpace(strings.Join(append([]string{name}, aliases...), "\n"))), nil
}

// refreshNames rewrites the names every indexed version of an artifact
// is searched by.
func refreshNames(ctx context.Context, tx *sql.Tx, artPK int64) error {
	t, err := namesText(ctx, tx, artPK)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE search_text SET names = ? WHERE version_pk IN (SELECT pk FROM version WHERE artifact_pk = ?)`, t, artPK)
	return err
}
