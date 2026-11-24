package registry

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"istando.dev/internal/validate"
)

// kindCoord turns a kind name as written (short, or a full coordinate)
// into the full coordinate. Short names are unique across both kind
// groups (rule K1).
func kindCoord(ctx context.Context, q querier, name string) (string, error) {
	if g, a, found := strings.Cut(name, ":"); found {
		if g != validate.KindGroup && g != validate.AddedKindGroup {
			return "", &Error{Code: CodeInvalid, Msg: fmt.Sprintf("kind %q: kinds live in %s or %s", name, validate.KindGroup, validate.AddedKindGroup)}
		}
		name = a
		var n int
		if err := q.QueryRowContext(ctx, `SELECT count(*) FROM artifact WHERE group_id = ? AND artifact_id = ?`, g, a).Scan(&n); err != nil {
			return "", err
		}
		if n == 0 {
			return "", &Error{Code: CodeInvalid, Msg: fmt.Sprintf("no kind %s", g+":"+a)}
		}
		return g + ":" + a, nil
	}
	var g string
	err := q.QueryRowContext(ctx, `
		SELECT group_id FROM artifact WHERE artifact_id = ? AND group_id IN ('registry.kind','registry.kind.added')
		ORDER BY group_id LIMIT 1`, name).Scan(&g)
	if errors.Is(err, sql.ErrNoRows) {
		return "", &Error{Code: CodeInvalid, Msg: fmt.Sprintf("no kind named %q", name)}
	}
	if err != nil {
		return "", err
	}
	return g + ":" + name, nil
}

// kindRelease returns the release of a kind that a new SNAPSHOT pins (SPEC
// section 3: the newest active one), and the kind's artifact pk. When
// every release is deprecated, the newest deprecated one still serves:
// deprecated means usable, with a warning. Yanked releases never do.
func kindRelease(ctx context.Context, q querier, coord string) (pin, artifact int64, err error) {
	g, a, _, _ := splitCoord(coord)
	err = q.QueryRowContext(ctx, `
		SELECT v.pk, a.pk FROM version v JOIN artifact a ON a.pk = v.artifact_pk
		WHERE a.group_id = ? AND a.artifact_id = ? AND v.state = 'release' AND v.released_at IS NOT NULL
		  AND v.status IN ('active','deprecated')
		ORDER BY v.status = 'active' DESC, v.major DESC, v.minor DESC, v.patch DESC LIMIT 1`, g, a).Scan(&pin, &artifact)
	if errors.Is(err, sql.ErrNoRows) {
		var released int
		if err := q.QueryRowContext(ctx, `
			SELECT count(*) FROM version v JOIN artifact a ON a.pk = v.artifact_pk
			WHERE a.group_id = ? AND a.artifact_id = ? AND v.state = 'release'`, g, a).Scan(&released); err != nil {
			return 0, 0, err
		}
		if released > 0 {
			return 0, 0, &Error{Code: CodeConflict, Msg: fmt.Sprintf("every release of kind %s is yanked; an admin un-yanks one or releases a new one", coord)}
		}
		return 0, 0, &Error{Code: CodeConflict, Msg: fmt.Sprintf("kind %s has no release yet; an admin runs istando bootstrap first", coord)}
	}
	return pin, artifact, err
}

// kindDef reads the kind definition a version pins. Released and promoted
// kind versions are immutable, so their parsed (and compiled) definitions
// are cached.
func (s *Service) kindDef(ctx context.Context, q querier, pin int64) (*validate.Kind, error) {
	s.mu.Lock()
	k, ok := s.kinds[pin]
	s.mu.Unlock()
	if ok {
		return k, nil
	}
	r, err := scanRow(q.QueryRowContext(ctx, `SELECT `+rowCols+` WHERE v.pk = ?`, pin))
	if err != nil {
		return nil, err
	}
	md, err := r.meta()
	if err != nil {
		return nil, err
	}
	if k, err = validate.ParseKind(r.group, r.art, md); err != nil {
		return nil, err
	}
	if r.state != "snapshot" {
		s.mu.Lock()
		s.kinds[pin] = k
		s.mu.Unlock()
	}
	return k, nil
}

// executable reports whether entries of a kind are executed or followed
// by agents, or point at code: the kinds agents may not even request
// promotion of (SPEC section 7).
func (s *Service) executable(ctx context.Context, q querier, kind string) (bool, error) {
	pin, _, err := kindRelease(ctx, q, kind)
	if err != nil {
		return true, err
	}
	k, err := s.kindDef(ctx, q, pin)
	if err != nil {
		return true, err
	}
	return !k.AgentsPromote, nil
}
