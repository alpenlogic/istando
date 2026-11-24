package registry

import (
	"context"
)

// Entry is a stored version as a caller sees it.
type Entry struct {
	Coord        string
	Kind         string
	State        string // snapshot, promoted or release
	Status       string // active, deprecated, yanked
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
	ReleasedAt   string
}

// Get returns one version by exact coordinate. Invisible and purged
// versions are not found. (Milestone 5 adds neighborhoods, floating
// coordinates and provenance names.)
func (s *Service) Get(ctx context.Context, p *Principal, coord string) (*Entry, error) {
	r, err := exactRow(ctx, s.st.DB, p, coord)
	if err != nil {
		return nil, err
	}
	if r.status == "purged" || (r.state == "release" && !r.releasedAt.Valid) {
		return nil, notFound(coord)
	}
	md, err := r.meta()
	if err != nil {
		return nil, err
	}
	e := &Entry{Coord: r.coord(), Kind: r.kind, State: r.state, Status: r.status, StatusReason: r.statusReason.String,
		ReplacedBy: r.replacedBy.String, Shared: r.shared, Summary: r.summary.String, Metadata: md,
		ContentType: r.contentType.String, Body: r.content, Rev: r.rev, MAC: r.mac, ReleasedAt: r.releasedAt.String}
	rows, err := s.st.DB.QueryContext(ctx, `SELECT tag FROM tag WHERE version_pk = ? ORDER BY tag`, r.pk)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			return nil, err
		}
		e.Tags = append(e.Tags, t)
	}
	return e, rows.Err()
}
