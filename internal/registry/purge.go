package registry

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"istando.dev/internal/scan"
	"istando.dev/internal/version"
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
}

// PurgePlan is what a purge removes. Without confirm it is only the plan.
type PurgePlan struct {
	Purged     []string // releases and the promoted SNAPSHOTs they came from: tombstoned
	Deleted    []string // SNAPSHOTs: deleted outright
	Dependents []string // entries whose pinned references now fail or dangle
	Applied    bool
}

// Purge removes released content for good (SPEC section 8): an admin's
// call, in person, with a reason. It runs in one transaction over the
// named release, its promoted SNAPSHOT, and whatever else the scope
// reaches. Releases become tombstones that keep the coordinate, the
// content MAC and who purged them, when and why; SNAPSHOTs are deleted.
// Kinds and relations in use, and the reserved ones, are refused.
func (s *Service) Purge(ctx context.Context, p *Principal, req PurgeRequest, confirm bool) (*PurgePlan, error) {
	if err := requireAdmin(p, "purge"); err != nil {
		return nil, err
	}
	if req.Scope == "" {
		req.Scope = PurgeVersion
		if req.Leaked != "" {
			req.Scope = PurgeArtifact
		}
	}
	leaked := []byte(req.Leaked)
	switch {
	case !slices.Contains([]string{PurgeVersion, PurgeLater, PurgeArtifact, PurgeAll}, req.Scope):
		return nil, invalid(fmt.Sprintf("scope %q: version, later, artifact or all", req.Scope), nil)
	case (req.Scope == PurgeArtifact || req.Scope == PurgeAll) && len(leaked) == 0:
		return nil, invalid("scope "+req.Scope+" searches for the leaked text; supply it", nil)
	case len(leaked) > 0 && len(leaked) < minLeaked:
		return nil, invalid(fmt.Sprintf("leaked text under %d bytes would match by accident", minLeaked), nil)
	case strings.TrimSpace(req.Reason) == "":
		return nil, invalid("purge needs a reason", nil)
	case len(leaked) > 0 && strings.Contains(req.Reason, req.Leaked):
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
		if !confirm {
			return errDryRun
		}
		for _, r := range targets {
			if err := s.purgeOne(ctx, tx, p, r, req.Reason); err != nil {
				return err
			}
		}
		// Audit details never hold content by design; drop any that hold
		// the leaked text anyway, and those about the purged versions.
		if len(leaked) > 0 {
			if _, err := tx.ExecContext(ctx, `UPDATE audit SET detail = NULL WHERE instr(detail, ?) > 0`, req.Leaked); err != nil {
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

// purgeTargets lists the versions a purge reaches, sorted by coordinate.
// A release brings the promoted SNAPSHOT it came from, and a promoted
// SNAPSHOT its release: they go together.
func purgeTargets(ctx context.Context, tx *sql.Tx, root *row, scope string, leaked []byte) ([]*row, error) {
	where, args := `v.artifact_pk = ?`, []any{root.artifactPK}
	if scope == PurgeAll {
		where, args = `1`, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT `+rowCols+` WHERE v.status <> 'purged' AND `+where, args...)
	if err != nil {
		return nil, err
	}
	all, err := scanRows(rows)
	if err != nil {
		return nil, err
	}
	pick := map[int64]*row{}
	for _, r := range all {
		hit := r.pk == root.pk || (r.artifactPK == root.artifactPK && r.v.Major == root.v.Major &&
			r.v.Minor == root.v.Minor && r.v.Patch == root.v.Patch) // the promoted SNAPSHOT
		if !hit && scope == PurgeLater && r.artifactPK == root.artifactPK {
			hit = version.Compare(r.v, root.v) > 0
		}
		if !hit && len(leaked) > 0 && scope != PurgeVersion && scope != PurgeLater {
			if hit, err = contains(ctx, tx, r, leaked); err != nil {
				return nil, err
			}
		}
		if hit {
			pick[r.pk] = r
		}
	}
	// Bring each release's promoted SNAPSHOT, and each promoted
	// SNAPSHOT's release.
	for _, r := range all {
		if _, ok := pick[r.pk]; ok || r.state == "snapshot" {
			continue
		}
		for _, q := range pick {
			if q.artifactPK == r.artifactPK && q.state != "snapshot" &&
				q.v.Major == r.v.Major && q.v.Minor == r.v.Minor && q.v.Patch == r.v.Patch {
				pick[r.pk] = r
				break
			}
		}
	}
	out := make([]*row, 0, len(pick))
	for _, r := range pick {
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b *row) int { return strings.Compare(a.coord(), b.coord()) })
	return out, nil
}

// contains reports whether leaked appears in a version's content,
// summary, metadata or status text, or in any of its revisions.
func contains(ctx context.Context, tx *sql.Tx, r *row, leaked []byte) (bool, error) {
	for _, f := range [][]byte{r.content, []byte(r.summary.String), []byte(r.metadata.String),
		[]byte(r.statusReason.String), []byte(r.replacedBy.String)} {
		if bytes.Contains(f, leaked) {
			return true, nil
		}
	}
	rows, err := tx.QueryContext(ctx, `SELECT content, ifnull(metadata, '') FROM revision WHERE version_pk = ?`, r.pk)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var content []byte
		var md string
		if err := rows.Scan(&content, &md); err != nil {
			return false, err
		}
		if bytes.Contains(content, leaked) || strings.Contains(md, string(leaked)) {
			return true, nil
		}
	}
	return false, rows.Err()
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

// purgeDependents lists the versions outside the purge whose pinned
// references point into it.
func purgeDependents(ctx context.Context, tx *sql.Tx, purged map[int64]bool) ([]string, error) {
	var out []string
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
			if !purged[r.pk] && !slices.Contains(out, r.coord()) {
				out = append(out, r.coord())
			}
		}
	}
	slices.Sort(out)
	return out, nil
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
