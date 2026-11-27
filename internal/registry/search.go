package registry

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"istando.dev/internal/version"
)

// Query is a search (DESIGN sections 2-5). Every filter is optional and
// they combine with AND. Visibility is applied before anything else.
type Query struct {
	GroupID          string   // exact, or a subtree: finance.*
	ArtifactID       string   // exact, or a glob with *
	Kind             []string // short names or full coordinates, any of
	Version          string   // a version pattern (version.ParsePattern)
	All              bool     // every matching version, not just the current ones; with no Status, active and deprecated
	IncludeSnapshots bool     // ignored: SNAPSHOTs are in the default when current (kept for old clients)
	Status           string   // active (default), deprecated, yanked, any
	TagsAll          []string // exact tags or namespace wildcards (source:*)
	TagsAny          []string
	TagsNone         []string
	Text             string   // full-text search over coordinates, summaries and searchable fields
	Audience         []string // personal, team, shared, system
	Latest           bool     // only the highest of the versions picked per artifact
	LatestMatching   bool     // tag filters pick the newest version that has the tags
	Limit            int      // default 50, at most 500
	Cursor           string   // from a previous Results.Next
}

// Hit is one search result.
type Hit struct {
	Coord      string
	Kind       string
	Version    string
	State      string
	Status     string
	Audience   string
	Summary    string
	Tags       []string
	Author     string
	Promoter   string
	ReleasedAt string
	Related    int // visible edges in or out of this version or its artifact
}

// Results is a page of hits. Next is empty on the last page.
type Results struct {
	Hits []Hit
	Next string
}

const (
	defaultLimit = 50
	maxLimit     = 500
)

var (
	groupQueryRE    = regexp.MustCompile(`^[a-z][a-z0-9.-]*(\.\*)?$`)
	artifactQueryRE = regexp.MustCompile(`^[a-z0-9*-]+$`)
)

// candidate is a matching version row before shaping.
type candidate struct {
	*row
	audience string
	rank     float64
	tags     []string
}

// Search runs a query as p sees the registry.
func (s *Service) Search(ctx context.Context, p *Principal, q Query) (*Results, error) {
	limit := q.Limit
	switch {
	case limit == 0:
		limit = defaultLimit
	case limit < 0 || limit > maxLimit:
		return nil, invalid(fmt.Sprintf("limit must be between 1 and %d", maxLimit), nil)
	}
	qh := queryHash(q)
	offset, err := decodeCursor(q.Cursor, qh)
	if err != nil {
		return nil, err
	}
	pat, err := version.ParsePattern(q.Version)
	if err != nil {
		return nil, invalid(err.Error(), nil)
	}
	db := s.st.DB
	where, args, err := s.filters(ctx, db, q, pat, false)
	if err != nil {
		return nil, err
	}
	// Narrow to groups the caller could see before reading rows; the
	// exact visibility check (most specific owner) follows in Go.
	vw, vargs, err := visibleGroupsSQL(ctx, db, p)
	if err != nil {
		return nil, err
	}
	where, args = append(where, vw), append(args, vargs...)
	match := ""
	if strings.TrimSpace(q.Text) != "" {
		match = ftsQuery(q.Text)
	}
	// Search never needs bodies: content is not read.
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
	var cands []*candidate
	for _, r := range all {
		if ok, err := v.sees(r.group, r.shared); err != nil {
			return nil, err
		} else if !ok {
			continue
		}
		aud, err := v.audience(r.group, r.shared)
		if err != nil {
			return nil, err
		}
		if len(q.Audience) > 0 && !slices.Contains(q.Audience, aud) {
			continue
		}
		cands = append(cands, &candidate{row: r, audience: aud})
	}
	if err := loadTags(ctx, db, cands); err != nil {
		return nil, err
	}
	// With latestMatching the tags choose among every version; otherwise
	// they apply to the versions picked, so an old, superseded version is
	// never the answer.
	if q.LatestMatching {
		cands = tagFilter(q, cands)
	}
	if !q.All {
		cands = currentPerArtifact(cands)
	}
	// Text applies after the pick too, for the same reason.
	if match != "" {
		if cands, err = textFilter(ctx, db, match, cands); err != nil {
			return nil, err
		}
	}
	if !q.LatestMatching {
		cands = tagFilter(q, cands)
	}
	if q.Latest {
		cands = latestPerArtifact(cands)
	}
	if match != "" {
		sortByRelevance(cands)
	}

	res := &Results{}
	if offset > len(cands) {
		offset = len(cands)
	}
	end := min(offset+limit, len(cands))
	if end < len(cands) {
		res.Next = encodeCursor(end, qh)
	}
	for _, c := range cands[offset:end] {
		h, err := v.hit(c)
		if err != nil {
			return nil, err
		}
		res.Hits = append(res.Hits, h)
	}
	return res, nil
}

// filters turns the level 1 filters into SQL. With tombstones, purged
// versions match whatever the status filter (Index only).
func (s *Service) filters(ctx context.Context, q querier, qu Query, pat version.Pattern, tombstones bool) (where []string, args []any, err error) {
	where = []string{"1=1"}
	if g := qu.GroupID; g != "" {
		if !groupQueryRE.MatchString(g) {
			return nil, nil, invalid(fmt.Sprintf("groupId %q: want a group or a subtree like finance.*", g), nil)
		}
		if base, sub := strings.CutSuffix(g, ".*"); sub {
			where = append(where, `(a.group_id = ? OR substr(a.group_id, 1, ?) = ?)`)
			args = append(args, base, len(base)+1, base+".")
		} else {
			where = append(where, `a.group_id = ?`)
			args = append(args, g)
		}
	}
	if a := qu.ArtifactID; a != "" {
		if !artifactQueryRE.MatchString(a) {
			return nil, nil, invalid(fmt.Sprintf("artifactId %q: letters, digits, '-' and the wildcard *", a), nil)
		}
		where = append(where, `a.artifact_id GLOB ?`)
		args = append(args, a)
	}
	if len(qu.Kind) > 0 {
		var coords []any
		for _, k := range qu.Kind {
			c, err := kindCoord(ctx, q, k)
			if err != nil {
				return nil, nil, err
			}
			coords = append(coords, c)
		}
		where = append(where, `(CASE WHEN a.kind_pk IS NULL THEN 'registry.kind:kind' ELSE ka.group_id || ':' || ka.artifact_id END) IN (`+placeholders(len(coords))+`)`)
		args = append(args, coords...)
	}
	// Unfinished releases (mid-promotion) are never seen.
	where = append(where, `(v.state <> 'release' OR v.released_at IS NOT NULL)`)
	if ev, exact := pat.Exact(); exact {
		// Exactly what it says, in any state and status; a purged version
		// returns as a tombstone.
		where = append(where, `v.major = ? AND v.minor = ? AND v.patch = ? AND v.snapshot = ?`)
		args = append(args, ev.Major, ev.Minor, ev.Patch, ev.Snapshot)
		if qu.Status != "" && qu.Status != "any" {
			where = append(where, `v.status = ?`)
			args = append(args, qu.Status)
		}
		return where, args, nil
	}
	major, minor, n := pat.Fixed()
	if n >= 1 {
		where = append(where, `v.major = ?`)
		args = append(args, major)
	}
	if n >= 2 {
		where = append(where, `v.minor = ?`)
		args = append(args, minor)
	}
	// Promoted SNAPSHOTs (the drafts a release was made from) never match.
	where = append(where, `v.state IN ('release','snapshot')`)
	purged := ""
	if tombstones {
		purged = ` OR v.status = 'purged'`
	}
	switch st := qu.Status; st {
	case "":
		if qu.All {
			// Everything still in use: not yanked, not purged.
			where = append(where, `(v.status IN ('active','deprecated')`+purged+`)`)
		} else {
			where = append(where, `(v.status = 'active'`+purged+`)`)
		}
	case "active":
		where = append(where, `(v.status = 'active'`+purged+`)`)
	case "deprecated", "yanked":
		where = append(where, `(v.status = ?`+purged+`)`)
		args = append(args, st)
	case "any":
		if !tombstones {
			where = append(where, `v.status <> 'purged'`)
		}
	default:
		return nil, nil, invalid(fmt.Sprintf("status %q: want active, deprecated, yanked or any", st), nil)
	}
	return where, args, nil
}

// ftsQuery quotes each word, so search text is never FTS syntax: words
// must all appear, in any order.
func ftsQuery(text string) string {
	var terms []string
	for _, w := range strings.Fields(text) {
		terms = append(terms, `"`+strings.ReplaceAll(w, `"`, `""`)+`"`)
	}
	return strings.Join(terms, " ")
}

// textRanks reads the FTS rank of the candidate rows only.
func textRanks(ctx context.Context, q querier, match string, cands []*row) (map[int64]float64, error) {
	pks := make([]int64, len(cands))
	for i, c := range cands {
		pks[i] = c.pk
	}
	list, _ := json.Marshal(pks)
	rows, err := q.QueryContext(ctx, `SELECT rowid, rank FROM search_fts WHERE search_fts MATCH ? AND rowid IN (SELECT value FROM json_each(?))`, match, string(list))
	if err != nil {
		return nil, invalid("text: "+err.Error(), nil)
	}
	defer rows.Close()
	out := map[int64]float64{}
	for rows.Next() {
		var pk int64
		var rank float64
		if err := rows.Scan(&pk, &rank); err != nil {
			return nil, err
		}
		out[pk] = rank
	}
	return out, rows.Err()
}

func loadTags(ctx context.Context, q querier, cands []*candidate) error {
	if len(cands) == 0 {
		return nil
	}
	byPK := map[int64]*candidate{}
	pks := make([]int64, 0, len(cands))
	for _, c := range cands {
		byPK[c.pk] = c
		pks = append(pks, c.pk)
	}
	list, _ := json.Marshal(pks)
	rows, err := q.QueryContext(ctx, `SELECT version_pk, tag FROM tag WHERE version_pk IN (SELECT value FROM json_each(?)) ORDER BY tag`, string(list))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var pk int64
		var t string
		if err := rows.Scan(&pk, &t); err != nil {
			return err
		}
		byPK[pk].tags = append(byPK[pk].tags, t)
	}
	return rows.Err()
}

// tagFilter is level 2 (DESIGN section 3): each candidate is matched on
// its own tags.
func tagFilter(q Query, cands []*candidate) []*candidate {
	all, anyOf, none := lower(q.TagsAll), lower(q.TagsAny), lower(q.TagsNone)
	if len(all)+len(anyOf)+len(none) == 0 {
		return cands
	}
	has := func(tags []string, want string) bool {
		if ns, wild := strings.CutSuffix(want, ":*"); wild {
			return slices.ContainsFunc(tags, func(t string) bool { return strings.HasPrefix(t, ns+":") })
		}
		return slices.Contains(tags, want)
	}
	return slices.DeleteFunc(cands, func(c *candidate) bool {
		for _, t := range all {
			if !has(c.tags, t) {
				return true
			}
		}
		if len(anyOf) > 0 && !slices.ContainsFunc(anyOf, func(t string) bool { return has(c.tags, t) }) {
			return true
		}
		return slices.ContainsFunc(none, func(t string) bool { return has(c.tags, t) })
	})
}

// currentPerArtifact keeps each artifact's current versions: its newest
// release and, only when it is newer than that release, its newest
// SNAPSHOT (the same pick as the index). Candidates arrive grouped by
// artifact, newest first.
func currentPerArtifact(cands []*candidate) []*candidate {
	keep := map[int64]bool{}
	for i := 0; i < len(cands); {
		j := i
		var rows []*row
		for ; j < len(cands) && cands[j].artifactPK == cands[i].artifactPK; j++ {
			rows = append(rows, cands[j].row)
		}
		for _, r := range pickIndex(rows, false) {
			keep[r.pk] = true
		}
		i = j
	}
	return slices.DeleteFunc(cands, func(c *candidate) bool { return !keep[c.pk] })
}

// textFilter keeps the candidates the text matches and records their rank.
func textFilter(ctx context.Context, q querier, match string, cands []*candidate) ([]*candidate, error) {
	if len(cands) == 0 {
		return cands, nil
	}
	rows := make([]*row, len(cands))
	for i, c := range cands {
		rows[i] = c.row
	}
	ranks, err := textRanks(ctx, q, match, rows)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(cands, func(c *candidate) bool {
		r, ok := ranks[c.pk]
		c.rank = r
		return !ok
	}), nil
}

func lower(tags []string) []string {
	out := make([]string, len(tags))
	for i, t := range tags {
		out[i] = strings.ToLower(t)
	}
	return out
}

// latestPerArtifact keeps the first (highest) version of each artifact;
// candidates arrive sorted semver-descending within each artifact.
func latestPerArtifact(cands []*candidate) []*candidate {
	seen := map[int64]bool{}
	return slices.DeleteFunc(cands, func(c *candidate) bool {
		if seen[c.artifactPK] {
			return true
		}
		seen[c.artifactPK] = true
		return false
	})
}

// sortByRelevance orders artifacts by their best text rank (FTS5 ranks
// are lower for better matches), keeping each artifact's versions
// together in semver order.
func sortByRelevance(cands []*candidate) {
	best := map[int64]float64{}
	for _, c := range cands {
		if r, ok := best[c.artifactPK]; !ok || c.rank < r {
			best[c.artifactPK] = c.rank
		}
	}
	slices.SortStableFunc(cands, func(a, b *candidate) int {
		ra, rb := best[a.artifactPK], best[b.artifactPK]
		switch {
		case a.artifactPK == b.artifactPK:
			return 0
		case ra < rb:
			return -1
		case ra > rb:
			return 1
		}
		return strings.Compare(a.group+":"+a.art, b.group+":"+b.art)
	})
}

// queryHash identifies a query for its cursors: a cursor only continues
// the query that issued it. Rows written between pages can still shift
// results by one; the cursor is an offset.
func queryHash(q Query) string {
	q.Cursor = ""
	return hashOf(q)
}

// hashOf is a short hash of a query's JSON, its cursor already cleared.
func hashOf(q any) string {
	b, _ := json.Marshal(q)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:6])
}

func encodeCursor(offset int, qh string) string {
	return base64.RawURLEncoding.EncodeToString([]byte("o:" + strconv.Itoa(offset) + ":" + qh))
}

func decodeCursor(c, qh string) (int, error) {
	if c == "" {
		return 0, nil
	}
	b, err := base64.RawURLEncoding.DecodeString(c)
	if err == nil {
		parts := strings.Split(string(b), ":")
		if len(parts) == 3 && parts[0] == "o" {
			if parts[2] != qh {
				return 0, invalid("cursor belongs to a different query", nil)
			}
			if off, err := strconv.Atoi(parts[1]); err == nil && off >= 0 {
				return off, nil
			}
		}
	}
	return 0, invalid("cursor is not one this server issued", nil)
}

// viewer caches what one caller sees during a search.
type viewer struct {
	ctx     context.Context
	q       querier
	p       *Principal
	seen    map[string]bool   // group -> visible (unshared)
	owners  map[string]string // group -> audience
	names   map[int64]string  // principal pk -> name
	targets map[string]*row   // floating or artifact coordinate -> what it resolves to
}

func (v *viewer) sees(group string, shared bool) (bool, error) {
	if shared {
		return true, nil
	}
	ok, done := v.seen[group]
	if !done {
		var err error
		if ok, err = canSee(v.ctx, v.q, v.p, group, false); err != nil {
			return false, err
		}
		v.seen[group] = ok
	}
	return ok, nil
}

// audience names who sees a version: personal, team, shared (all users)
// or system (registry.*, visible to all).
func (v *viewer) audience(group string, shared bool) (string, error) {
	if shared {
		return "shared", nil
	}
	if a, ok := v.owners[group]; ok {
		return a, nil
	}
	o, _, err := ownerOf(v.ctx, v.q, group)
	if err != nil {
		return "", err
	}
	a := "personal"
	switch {
	case o.system:
		a = "system"
	case o.team != 0:
		a = "team"
	}
	v.owners[group] = a
	return a, nil
}

// hit shapes a candidate as a result, with provenance names and the
// related count.
func (v *viewer) hit(c *candidate) (Hit, error) {
	name := v.name
	h := Hit{Coord: c.coord(), Kind: c.kind, Version: c.v.String(), State: c.state, Status: c.status,
		Audience: c.audience, Summary: c.summary.String, Tags: c.tags, ReleasedAt: c.releasedAt.String}
	var err error
	if h.Author, err = name(c.createdBy); err != nil {
		return h, err
	}
	if c.promotedBy.Valid {
		if h.Promoter, err = name(c.promotedBy.Int64); err != nil {
			return h, err
		}
	}
	if c.status == "purged" {
		// A tombstone shows no text: it exists to remove leaked text.
		h.Summary, h.Tags = "", nil
		return h, nil
	}
	h.Related, err = v.related(c.row)
	return h, err
}

// related counts the visible edges out of and into a version (and its
// artifact's manual edges), the same edges Get's neighborhood lists at
// depth 1: dangling edges, edges whose other end the caller can't see,
// promoted SNAPSHOT subjects, and floating references that resolve to
// another version are not counted.
func (v *viewer) related(r *row) (int, error) {
	rows, err := v.q.QueryContext(v.ctx, `
		SELECT oa.group_id, ifnull(ov.shared, 0) FROM edge e
		  JOIN artifact oa ON oa.pk = e.object_pk LEFT JOIN version ov ON ov.pk = e.object_version_pk
		WHERE e.removed_at IS NULL AND (e.subject_version_pk = ? OR (e.subject_version_pk IS NULL AND e.subject_pk = ?))`,
		r.pk, r.artifactPK)
	if err != nil {
		return 0, err
	}
	type end struct {
		group  string
		shared bool
	}
	var ends []end
	for rows.Next() {
		var e end
		if err := rows.Scan(&e.group, &e.shared); err != nil {
			rows.Close()
			return 0, err
		}
		ends = append(ends, e)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	n := 0
	for _, e := range ends {
		ok, err := v.sees(e.group, e.shared)
		if err != nil {
			return 0, err
		}
		if ok {
			n++
		}
	}
	ins, err := v.incoming(r)
	if err != nil {
		return 0, err
	}
	for _, e := range ins {
		var s *row
		if e.otherVersion.Valid {
			s, err = v.rowByPK(e.otherVersion.Int64)
		} else {
			s, err = v.newestVisible(e.other.Int64)
		}
		if err != nil {
			return 0, err
		}
		if s != nil && s.state != "promoted" && s.pk != r.pk {
			n++
		}
	}
	return n, nil
}
