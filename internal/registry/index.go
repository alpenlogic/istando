package registry

import (
	"context"
	"slices"
	"strings"

	"istando.dev/internal/version"
)

// IndexQuery asks for the index of everything the caller can see.
type IndexQuery struct {
	All        bool   // every version that isn't a tombstone, not just the current ones
	Tombstones bool   // add purged versions (tombstones)
	Limit      int    // default 500, at most 1000
	Cursor     string // from a previous Index.Next
}

// IndexEntry is one line of the index.
type IndexEntry struct {
	Coord   string
	Name    string // metadata.name when the kind has one, else the artifactId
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
// coordinate with each artifact's versions newest first. By default each
// artifact contributes its newest release and, only when it is newer
// than that release, its newest SNAPSHOT. All lists every version that
// isn't a tombstone; Tombstones adds the tombstones. Promoted SNAPSHOTs
// (the drafts a release was made from) are never listed.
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
	vw, args, err := visibleGroupsSQL(ctx, db, p)
	if err != nil {
		return nil, err
	}
	where := []string{
		vw,
		// Unfinished releases (mid-promotion) are never seen.
		`(v.state = 'snapshot' OR (v.state = 'release' AND v.released_at IS NOT NULL))`,
	}
	if !q.Tombstones {
		where = append(where, `v.status <> 'purged'`)
	}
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

	res := &Index{Entries: []IndexEntry{}}
	if offset > len(picked) {
		offset = len(picked)
	}
	end := min(offset+limit, len(picked))
	if end < len(picked) {
		res.Next = encodeCursor(end, qh)
	}
	for _, r := range picked[offset:end] {
		e, err := indexEntry(r)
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

func indexEntry(r *row) (IndexEntry, error) {
	e := IndexEntry{Coord: r.coord(), Name: r.art, Summary: r.summary.String}
	if r.status != "active" {
		e.Status = r.status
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
