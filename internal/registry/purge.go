package registry

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"istando.dev/internal/canon"
	"istando.dev/internal/scan"
)

// Purge scopes: how far a purge reaches beyond the named release (SPEC
// section 8). Leaked text usually survives into later versions and gets
// copied between entries.
const (
	PurgeVersion  = "version"  // the release and the SNAPSHOT it came from
	PurgeLater    = "later"    // and every later version of the artifact
	PurgeArtifact = "artifact" // and every version of the artifact containing the leaked text
	PurgeAll      = "all"      // and every version anywhere containing it
)

// minLeaked is the shortest leaked text purge will search for: anything
// shorter matches by accident.
const minLeaked = 8

// PurgeRequest names a release to purge. Leaked is the text that leaked:
// it is matched in memory and never stored, logged or returned, and is
// required for the artifact and all scopes.
type PurgeRequest struct {
	Coord  string
	Reason string
	Scope  string // default PurgeArtifact when Leaked is given, else PurgeVersion
	Leaked string
	// Confirm is the Digest of the plan the person reviewed. Empty means
	// a dry run; a plan that has changed since is refused.
	Confirm string
}

// PurgePlan is what a purge removes. Without confirm it is only the plan.
type PurgePlan struct {
	Purged     []string // releases and the promoted SNAPSHOTs they came from: tombstoned
	Deleted    []string // SNAPSHOTs: deleted outright
	Dependents []string // entries whose references now fail, dangle or resolve elsewhere
	Unnamed    []string // artifacts whose name or aliases hold the leaked text: those are cleared
	Digest     string   // binds a confirm to this plan
	Applied    bool
}

// Purge removes released content for good (SPEC section 8): an admin's
// call, in person, with a reason. It runs in one transaction over the
// named release, its promoted SNAPSHOT, and whatever else the scope
// reaches. Releases become tombstones that keep the coordinate, the
// content MAC and who purged them, when and why; SNAPSHOTs are deleted.
// Kinds and relations in use, and the reserved ones, are refused.
func (s *Service) Purge(ctx context.Context, p *Principal, req PurgeRequest) (*PurgePlan, error) {
	if err := requireAdmin(p, "purge"); err != nil {
		return nil, err
	}
	if req.Scope == "" {
		req.Scope = PurgeVersion
		if req.Leaked != "" {
			req.Scope = PurgeArtifact
		}
	}
	leaked := req.Leaked
	switch {
	case !slices.Contains([]string{PurgeVersion, PurgeLater, PurgeArtifact, PurgeAll}, req.Scope):
		return nil, invalid(fmt.Sprintf("scope %q: version, later, artifact or all", req.Scope), nil)
	case (req.Scope == PurgeArtifact || req.Scope == PurgeAll) && len(leaked) == 0:
		return nil, invalid("scope "+req.Scope+" searches for the leaked text; supply it", nil)
	case len(leaked) > 0 && len(leaked) < minLeaked:
		return nil, invalid(fmt.Sprintf("leaked text under %d bytes would match by accident", minLeaked), nil)
	case strings.TrimSpace(req.Reason) == "":
		return nil, invalid("purge needs a reason", nil)
	case len(leaked) > 0 && strings.Contains(strings.ToLower(req.Reason), strings.ToLower(leaked)):
		return nil, invalid("the reason contains the leaked text", nil)
	}
	// The reason outlives the content in the tombstone, so it is scanned.
	if hits := scan.Text("reason", req.Reason); len(hits) > 0 {
		return nil, invalid("the reason looks like it holds a secret: "+hits[0].Error(), nil)
	}

	plan := &PurgePlan{}
	err := s.st.Tx(ctx, func(tx *sql.Tx) error {
		root, err := anyRow(ctx, tx, req.Coord)
		if err != nil {
			return err
		}
		switch {
		case root.status == "purged":
			return &Error{Code: CodeConflict, Msg: req.Coord + " is already purged"}
		case !root.released():
			return &Error{Code: CodeConflict, Msg: req.Coord + " is not a release; delete a SNAPSHOT instead"}
		}
		targets, err := purgeTargets(ctx, tx, root, req.Scope, leaked)
		if err != nil {
			return err
		}
		purged := map[int64]bool{}
		for _, r := range targets {
			purged[r.pk] = true
		}
		for _, r := range targets {
			if err := purgeable(ctx, tx, r, purged); err != nil {
				return err
			}
			if r.state == "snapshot" {
				plan.Deleted = append(plan.Deleted, r.coord())
			} else {
				plan.Purged = append(plan.Purged, r.coord())
			}
		}
		if plan.Dependents, err = purgeDependents(ctx, tx, purged); err != nil {
			return err
		}
		named, err := leakedNames(ctx, tx, leaked)
		if err != nil {
			return err
		}
		for _, n := range named {
			plan.Unnamed = append(plan.Unnamed, n.coord)
		}
		plan.Digest = digest(plan.Purged, plan.Deleted, plan.Dependents, plan.Unnamed)
		if req.Confirm == "" {
			return errDryRun
		}
		if req.Confirm != plan.Digest {
			return &Error{Code: CodeConflict, Msg: "the purge plan changed since it was reviewed; review it again"}
		}
		for _, r := range targets {
			if err := s.purgeOne(ctx, tx, p, r, req.Reason); err != nil {
				return err
			}
		}
		if err := clearLeakedNames(ctx, tx, leaked, named); err != nil {
			return err
		}
		// Audit details never hold content by design; drop any that hold
		// the leaked text anyway, and those about the purged versions.
		for _, n := range needles(leaked) {
			if _, err := tx.ExecContext(ctx, `UPDATE audit SET detail = NULL WHERE instr(detail, ?) > 0`, n); err != nil {
				return err
			}
		}
		for _, c := range append(slices.Clone(plan.Purged), plan.Deleted...) {
			if _, err := tx.ExecContext(ctx, `UPDATE audit SET detail = NULL WHERE target = ?`, c); err != nil {
				return err
			}
		}
		plan.Applied = true
		return audit(ctx, tx, p.PK, nil, "purge", req.Coord, map[string]any{
			"scope": req.Scope, "purged": plan.Purged, "deleted": plan.Deleted})
	})
	if errors.Is(err, errDryRun) {
		return plan, nil
	}
	if err != nil {
		return nil, err
	}
	return plan, s.scrub(ctx)
}

// needles are the forms leaked text takes in storage: as written, as
// canonical JSON escapes it inside metadata and audit details, and
// lowercased, as tags are.
func needles(leaked string) []string {
	if leaked == "" {
		return nil
	}
	out := []string{leaked}
	if b, err := canon.JSON(leaked); err == nil {
		out = append(out, string(b[1:len(b)-1]))
	}
	for _, n := range slices.Clone(out) {
		out = append(out, strings.ToLower(n))
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// purgeTargets lists the versions a purge reaches, sorted by coordinate.
// A release brings the promoted SNAPSHOT it came from, and a promoted
// SNAPSHOT its release: they go together. The leaked-text match runs in
// SQL, over every field that can hold it, so only matching rows load.
func purgeTargets(ctx context.Context, tx *sql.Tx, root *row, scope, leaked string) ([]*row, error) {
	where, args := `v.artifact_pk = ?`, []any{root.artifactPK}
	if scope == PurgeAll {
		where, args = `1`, nil
	}
	cond := `(v.artifact_pk = ? AND v.major = ? AND v.minor = ? AND v.patch = ?)`
	args = append(args, root.artifactPK, root.v.Major, root.v.Minor, root.v.Patch)
	switch scope {
	case PurgeLater:
		cond += ` OR (v.artifact_pk = ? AND (v.major, v.minor, v.patch) > (?, ?, ?))`
		args = append(args, root.artifactPK, root.v.Major, root.v.Minor, root.v.Patch)
	case PurgeArtifact, PurgeAll:
		var or []string
		for _, n := range needles(leaked) {
			or = append(or,
				`instr(v.content, ?) > 0`, `instr(v.summary, ?) > 0`, `instr(v.metadata, ?) > 0`,
				`instr(v.status_reason, ?) > 0`, `instr(v.pre_yank_reason, ?) > 0`, `instr(v.replaced_by, ?) > 0`,
				`EXISTS (SELECT 1 FROM revision r WHERE r.version_pk = v.pk AND (instr(r.content, ?) > 0 OR instr(r.metadata, ?) > 0))`,
				`EXISTS (SELECT 1 FROM tag t WHERE t.version_pk = v.pk AND instr(t.tag, ?) > 0)`)
			args = append(args, []byte(n), n, n, n, n, n, []byte(n), n, n)
		}
		cond += ` OR ` + strings.Join(or, ` OR `)
	}
	rows, err := tx.QueryContext(ctx, `SELECT `+rowColsNoContent+` WHERE v.status <> 'purged' AND (`+where+`) AND (`+cond+`)`, args...)
	if err != nil {
		return nil, err
	}
	picked, err := scanRows(rows)
	if err != nil {
		return nil, err
	}
	pick := map[int64]*row{}
	for _, r := range picked {
		pick[r.pk] = r
	}
	// Each release's promoted SNAPSHOT, and each promoted SNAPSHOT's
	// release.
	for _, r := range picked {
		if r.state == "snapshot" {
			continue
		}
		rows, err := tx.QueryContext(ctx, `SELECT `+rowColsNoContent+`
			WHERE v.artifact_pk = ? AND v.major = ? AND v.minor = ? AND v.patch = ? AND v.state IN ('release','promoted') AND v.status <> 'purged'`,
			r.artifactPK, r.v.Major, r.v.Minor, r.v.Patch)
		if err != nil {
			return nil, err
		}
		pair, err := scanRows(rows)
		if err != nil {
			return nil, err
		}
		for _, q := range pair {
			pick[q.pk] = q
		}
	}
	out := make([]*row, 0, len(pick))
	for _, r := range pick {
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b *row) int { return strings.Compare(a.coord(), b.coord()) })
	return out, nil
}

// digest binds a confirm to a plan: the sorted lines of each list.
func digest(lists ...[]string) string {
	h := sha256.New()
	for _, l := range lists {
		l = slices.Clone(l)
		slices.Sort(l)
		for _, x := range l {
			h.Write([]byte(x))
			h.Write([]byte{'\n'})
		}
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// purgeable refuses reserved kinds and relations, and kind versions that
// entries outside the purge still pin or reference.
func purgeable(ctx context.Context, tx *sql.Tx, r *row, purged map[int64]bool) error {
	if r.group == "registry.kind" || r.group == "registry.relation" {
		return &Error{Code: CodeForbidden, Msg: r.coord() + " is a reserved kind or relation; it can't be purged"}
	}
	if !systemGroup(r.group) {
		return nil
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT pk FROM version WHERE kind_version_pk = ? AND pk <> ?
		UNION SELECT subject_version_pk FROM edge WHERE object_version_pk = ? AND subject_version_pk IS NOT NULL`, r.pk, r.pk, r.pk)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var pk int64
		if err := rows.Scan(&pk); err != nil {
			return err
		}
		if !purged[pk] {
			return &Error{Code: CodeConflict, Msg: r.coord() + " is in use: entries are validated against it"}
		}
	}
	return rows.Err()
}

// purgeDependents lists the versions outside the purge whose references
// point into it: pinned ones, which then fail or dangle, and floating
// ones whose resolution moves, which may fall back to an older release
// that holds the same text.
func purgeDependents(ctx context.Context, tx *sql.Tx, purged map[int64]bool) ([]string, error) {
	var out []string
	add := func(s string) {
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	arts := map[int64]bool{}
	for pk := range purged {
		rows, err := tx.QueryContext(ctx, `SELECT DISTINCT `+rowColsNoContent+`
			WHERE v.pk IN (SELECT subject_version_pk FROM edge WHERE object_version_pk = ? AND removed_at IS NULL)`, pk)
		if err != nil {
			return nil, err
		}
		rs, err := scanRows(rows)
		if err != nil {
			return nil, err
		}
		for _, r := range rs {
			if !purged[r.pk] {
				add(r.coord())
			}
		}
		var art int64
		if err := tx.QueryRowContext(ctx, `SELECT artifact_pk FROM version WHERE pk = ?`, pk).Scan(&art); err != nil {
			return nil, err
		}
		arts[art] = true
	}
	for art := range arts {
		rows, err := tx.QueryContext(ctx, `
			SELECT e.object_coord, e.subject_pk, e.subject_version_pk FROM edge e
			WHERE e.object_pk = ? AND e.object_version_pk IS NULL AND e.removed_at IS NULL`, art)
		if err != nil {
			return nil, err
		}
		type loose struct {
			coord string
			subj  int64
			ver   sql.NullInt64
		}
		var ls []loose
		for rows.Next() {
			var l loose
			if err := rows.Scan(&l.coord, &l.subj, &l.ver); err != nil {
				rows.Close()
				return nil, err
			}
			if !pinned(l.coord) {
				ls = append(ls, l)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		for _, l := range ls {
			now, err := newestUsableExcept(ctx, tx, art, l.coord, nil)
			if err != nil {
				return nil, err
			}
			if now == nil || !purged[now.pk] || (l.ver.Valid && purged[l.ver.Int64]) {
				continue
			}
			subject := ""
			if l.ver.Valid {
				r, err := scanRow(tx.QueryRowContext(ctx, `SELECT `+rowColsNoContent+` WHERE v.pk = ?`, l.ver.Int64))
				if err != nil {
					return nil, err
				}
				subject = r.coord()
			} else if err := tx.QueryRowContext(ctx, `SELECT group_id || ':' || artifact_id FROM artifact WHERE pk = ?`, l.subj).Scan(&subject); err != nil {
				return nil, err
			}
			next, err := newestUsableExcept(ctx, tx, art, l.coord, purged)
			if err != nil {
				return nil, err
			}
			if next == nil {
				add(fmt.Sprintf("%s: %s will no longer resolve", subject, l.coord))
			} else {
				add(fmt.Sprintf("%s: %s will resolve to %s", subject, l.coord, next.coord()))
			}
		}
	}
	slices.Sort(out)
	return out, nil
}

// newestUsableExcept is newestUsable skipping the versions in except.
func newestUsableExcept(ctx context.Context, q querier, art int64, coord string, except map[int64]bool) (*row, error) {
	where, args := "", []any{art}
	if _, _, vs, _ := splitCoord(coord); strings.HasSuffix(vs, ".x") {
		where = ` AND v.major = ?`
		args = append(args, strings.TrimSuffix(vs, ".x"))
	}
	rows, err := q.QueryContext(ctx, `SELECT `+rowColsNoContent+`
		WHERE v.artifact_pk = ? AND v.state = 'release' AND v.released_at IS NOT NULL AND v.status IN ('active','deprecated')`+where+`
		ORDER BY v.major DESC, v.minor DESC, v.patch DESC`, args...)
	if err != nil {
		return nil, err
	}
	rs, err := scanRows(rows)
	if err != nil {
		return nil, err
	}
	for _, r := range rs {
		if !except[r.pk] {
			return r, nil
		}
	}
	return nil, nil
}

// purgeOne tombstones a release or promoted SNAPSHOT (DESIGN section 6:
// the trigger allows exactly this) and removes what hangs off it, or
// deletes a SNAPSHOT.
func (s *Service) purgeOne(ctx context.Context, tx *sql.Tx, p *Principal, r *row, reason string) error {
	if r.state == "snapshot" {
		_, err := tx.ExecContext(ctx, `DELETE FROM version WHERE pk = ?`, r.pk)
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE version SET status = 'purged', status_reason = ?, content = NULL, summary = NULL, metadata = NULL,
		  replaced_by = NULL, pre_yank_status = NULL, pre_yank_reason = NULL,
		  purged_by_pk = ?, purged_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		WHERE pk = ?`, reason, p.PK, r.pk); err != nil {
		return err
	}
	for _, q := range []string{
		`DELETE FROM revision WHERE version_pk = ?`,
		`DELETE FROM tag WHERE version_pk = ?`,
		`DELETE FROM edge WHERE subject_version_pk = ?`,
		`DELETE FROM search_text WHERE version_pk = ?`,
		`DELETE FROM scan_allow WHERE version_pk = ?`,
	} {
		if _, err := tx.ExecContext(ctx, q, r.pk); err != nil {
			return err
		}
	}
	return nil
}

// scrub makes the removed bytes really go after a purge commits: an FTS
// optimize, then a WAL checkpoint retried until no reader holds it.
func (s *Service) scrub(ctx context.Context) error {
	if _, err := s.st.DB.ExecContext(ctx, `INSERT INTO search_fts (search_fts) VALUES ('optimize')`); err != nil {
		return fmt.Errorf("purge committed, but the index optimize failed: %w", err)
	}
	wait := 50 * time.Millisecond
	for {
		var busy, logFrames, done int
		if err := s.st.DB.QueryRowContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &logFrames, &done); err != nil {
			return fmt.Errorf("purge committed, but the WAL checkpoint failed: %w", err)
		}
		if busy == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("purge committed, but the WAL checkpoint stayed busy: %w", ctx.Err())
		case <-time.After(wait):
		}
		wait = min(wait*2, 2*time.Second)
	}
}

// namedArtifact is an artifact whose name or aliases hold leaked text.
type namedArtifact struct {
	pk    int64
	coord string
}

// leakedNames finds every artifact whose name or an alias contains the
// leaked text, whatever the scope: a name is shown wherever the artifact
// is, so it can't keep leaked text that its versions lose.
func leakedNames(ctx context.Context, tx *sql.Tx, leaked string) ([]namedArtifact, error) {
	if leaked == "" {
		return nil, nil
	}
	l := strings.ToLower(leaked)
	rows, err := tx.QueryContext(ctx, `
		SELECT pk, group_id || ':' || artifact_id FROM artifact
		WHERE instr(lower(ifnull(name, '')), ?) > 0
		   OR pk IN (SELECT artifact_pk FROM artifact_alias WHERE instr(lower(alias), ?) > 0)
		ORDER BY group_id, artifact_id`, l, l)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []namedArtifact
	for rows.Next() {
		var n namedArtifact
		if err := rows.Scan(&n.pk, &n.coord); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// clearLeakedNames drops the names and aliases that hold the leaked text
// and reindexes those artifacts' versions.
func clearLeakedNames(ctx context.Context, tx *sql.Tx, leaked string, named []namedArtifact) error {
	l := strings.ToLower(leaked)
	for _, n := range named {
		if _, err := tx.ExecContext(ctx, `UPDATE artifact SET name = NULL WHERE pk = ? AND instr(lower(name), ?) > 0`, n.pk, l); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM artifact_alias WHERE artifact_pk = ? AND instr(lower(alias), ?) > 0`, n.pk, l); err != nil {
			return err
		}
		if err := refreshNames(ctx, tx, n.pk); err != nil {
			return err
		}
	}
	return nil
}
