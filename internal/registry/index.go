package registry

import (
	"context"
	"slices"
	"strings"

	"istando.dev/internal/version"
)

// IndexQuery asks for the index of what the caller can see. Every
// filter is optional; they combine with AND.
type IndexQuery struct {
	GroupID    string   // exact, or a subtree: finance.*
	ArtifactID string   // exact, or a glob with *
	Kind       []string // any of
	Text       string   // words that must all appear in the coordinate, summary or searchable fields
	Status     string   // active (default), deprecated, yanked, any; tombstones are separate
	All        bool     // every matching version, not just the current ones; with no Status, active and deprecated
	Tombstones bool     // add purged versions (tombstones)
	Limit      int      // default 500, at most 1000
	Cursor     string   // from a previous Index.Next
}

// IndexEntry is one line of the index.
type IndexEntry struct {
	Coord   string
	Name    string // the artifact's name, else metadata.name when the kind has one, else the artifactId
	Aliases []string
	Summary string
	Status  string // empty when active
}

// Index is a page of the index. Next is empty on the last page.
type Index struct {
	Entries []IndexEntry
	Next    string
}

const (
	defaultIndexLimit = 500
	maxIndexLimit     = 1000
)

// Index lists what p can see, one line per version, ordered by
// coordinate with each artifact's versions newest first. Deprecated and
// yanked versions are left out unless Status asks for them. By default
// each artifact contributes its newest matching release and, only when
// it is newer than that release, its newest SNAPSHOT. All lists every
// matching version; Tombstones adds the tombstones. Promoted SNAPSHOTs
// (the drafts a release was made from) are never listed. Text applies
// after the current versions are picked, so an old version whose text
// matches is never listed as if it were current.
func (s *Service) Index(ctx context.Context, p *Principal, q IndexQuery) (*Index, error) {
	limit := q.Limit
	switch {
	case limit == 0:
		limit = defaultIndexLimit
	case limit < 0 || limit > maxIndexLimit:
		return nil, invalid("limit must be between 1 and 1000", nil)
	}
	h := q
	h.Cursor = ""
	qh := hashOf(h)
	offset, err := decodeCursor(q.Cursor, qh)
	if err != nil {
		return nil, err
	}
	db := s.st.DB
	where, args, err := s.filters(ctx, db, Query{GroupID: q.GroupID, ArtifactID: q.ArtifactID, Kind: q.Kind,
		All: q.All, Status: q.Status}, version.Pattern{}, q.Tombstones)
	if err != nil {
		return nil, err
	}
	vw, vargs, err := visibleGroupsSQL(ctx, db, p)
	if err != nil {
		return nil, err
	}
	where, args = append(where, vw), append(args, vargs...)
	rows, err := db.QueryContext(ctx, `SELECT `+rowColsNoContent+` WHERE `+strings.Join(where, " AND ")+`
		ORDER BY a.group_id, a.artifact_id, v.major DESC, v.minor DESC, v.patch DESC, v.snapshot`, args...)
	if err != nil {
		return nil, err
	}
	var all []*row
	for rows.Next() {
		r, err := scanRow(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		all = append(all, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	v := newViewer(ctx, db, p)
	var picked []*row
	for i := 0; i < len(all); {
		j := i
		var seen []*row // visibility is per version: a release may be shared
		for ; j < len(all) && all[j].artifactPK == all[i].artifactPK; j++ {
			ok, err := v.sees(all[j].group, all[j].shared)
			if err != nil {
				return nil, err
			}
			if ok {
				seen = append(seen, all[j])
			}
		}
		picked = append(picked, pickIndex(seen, q.All)...)
		i = j
	}
	if strings.TrimSpace(q.Text) != "" {
		if picked, err = textMatches(ctx, db, ftsQuery(q.Text), picked); err != nil {
			return nil, err
		}
	}

	res := &Index{Entries: []IndexEntry{}}
	if offset > len(picked) {
		offset = len(picked)
	}
	end := min(offset+limit, len(picked))
	if end < len(picked) {
		res.Next = encodeCursor(end, qh)
	}
	type names struct {
		name    string
		aliases []string
	}
	byArt := map[int64]*names{}
	for _, r := range picked[offset:end] {
		n := byArt[r.artifactPK]
		if n == nil {
			n = &names{}
			if n.name, n.aliases, err = artifactNames(ctx, db, r.artifactPK); err != nil {
				return nil, err
			}
			byArt[r.artifactPK] = n
		}
		e, err := indexEntry(r, n.name, n.aliases)
		if err != nil {
			return nil, err
		}
		res.Entries = append(res.Entries, e)
	}
	return res, nil
}

// pickIndex chooses one artifact's index lines from its versions, which
// arrive newest first. Tombstones are listed whenever they were read.
func pickIndex(vs []*row, all bool) []*row {
	if all {
		return vs
	}
	var out []*row
	var rel, snap *row
	for _, r := range vs {
		switch {
		case r.status == "purged":
			out = append(out, r)
		case r.state == "release" && rel == nil:
			rel = r
		case r.state == "snapshot" && snap == nil:
			snap = r
		}
	}
	if snap != nil && (rel == nil || version.Compare(snap.v, rel.v) > 0) {
		out = append(out, snap)
	}
	if rel != nil {
		out = append(out, rel)
	}
	// Newest first, tombstones in their place.
	slices.SortFunc(out, func(a, b *row) int { return version.Compare(b.v, a.v) })
	return out
}

func indexEntry(r *row, name string, aliases []string) (IndexEntry, error) {
	e := IndexEntry{Coord: r.coord(), Name: r.art, Aliases: aliases, Summary: r.summary.String}
	if r.status != "active" {
		e.Status = r.status
	}
	if name != "" {
		e.Name = name
		return e, nil
	}
	m, err := r.meta()
	if err != nil {
		return e, err
	}
	if n, ok := m["name"].(string); ok && strings.TrimSpace(n) != "" {
		e.Name = n
	}
	return e, nil
}

// textMatches keeps the rows whose text matches. Tombstones have no
// text, so they never match.
func textMatches(ctx context.Context, q querier, match string, rs []*row) ([]*row, error) {
	if len(rs) == 0 {
		return rs, nil
	}
	ranks, err := textRanks(ctx, q, match, rs)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(rs, func(r *row) bool { _, ok := ranks[r.pk]; return !ok }), nil
}
