// Package seed loads the reserved kinds and relations into an empty or
// existing registry. Seed entries are SNAPSHOTs: they are created if
// missing, updated as a new revision if their summary or metadata changed,
// retagged if only their tags changed, and never touched once promoted.
// When the seed moves an entry to a new version, the new SNAPSHOT is
// created beside the existing versions.
//
// Kind and relation entries are metadata only (DESIGN section 6, entry
// storage): each seed document is split into envelope fields, stored in
// columns, and metadata, stored as canonical JSON. The body is empty.
package seed

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strings"

	"github.com/alpenlogic/htg/internal/canon"
	"github.com/alpenlogic/htg/internal/mac"
	"github.com/alpenlogic/htg/internal/store"
	"github.com/alpenlogic/htg/internal/syntax"
	"github.com/alpenlogic/htg/internal/version"
)

const (
	KindGroup     = "registry.kind"
	RelationGroup = "registry.relation"
	KindKind      = KindGroup + ":kind"
	RelationKind  = KindGroup + ":relation"

	// Principal recorded as author of seed entries.
	Principal = "htg-seed"

	contentType = "application/yaml"
)

// ReservedKinds and ReservedRelations are the entries the seed must contain
// (SPEC sections 3 and 5).
var (
	ReservedKinds = []string{
		"kind", "relation",
		"agent", "skill", "task", "workflow", "prompt", "policy",
		"schema", "json", "yaml", "toml", "openapi", "text", "csv",
		"model", "service", "dataset", "git",
	}
	ReservedRelations = []string{
		"uses", "requires", "has-part", "validated-by", "produces", "consumes",
		"prompted-by", "governed-by", "describes", "generated-from",
		"implemented-by", "supersedes", "related-to",
	}
)

// envelopeKeys are the seed document keys stored in columns rather than in
// metadata.
var envelopeKeys = map[string]bool{
	"groupId": true, "artifactId": true, "version": true, "kind": true,
	"summary": true, "tags": true,
}

// Entry is one seed document.
type Entry struct {
	File       string // source file, for error messages
	GroupID    string
	ArtifactID string
	Version    version.V
	Kind       string // full coordinate of the entry's kind
	Summary    string
	Tags       []string
	Metadata   map[string]any // every non-envelope key
}

// MetadataJSON is the canonical JSON stored in version.metadata.
func (e *Entry) MetadataJSON() ([]byte, error) { return canon.JSON(e.Metadata) }

// macInput is what the entry's content_mac covers. The body is empty.
func (e *Entry) macInput() ([]byte, error) { return canon.MACInput(e.Metadata, e.Summary, nil) }

func (e *Entry) Coord() string { return e.GroupID + ":" + e.ArtifactID }

// Seed is the parsed seed directory.
type Seed struct {
	Envelope  map[string]any
	Kinds     []*Entry // registry.kind:kind first
	Relations []*Entry
}

// Parse reads and checks the seed from fsys (rooted above "seed/").
func Parse(fsys fs.FS) (*Seed, error) {
	s := &Seed{}
	b, err := fs.ReadFile(fsys, "seed/envelope.yaml")
	if err != nil {
		return nil, err
	}
	_, env, err := syntax.ParseYAML(b)
	if err != nil {
		return nil, fmt.Errorf("seed/envelope.yaml: %w", err)
	}
	m, ok := env.(map[string]any)
	if !ok || m["$id"] != "registry:envelope:1.0.0" {
		return nil, errors.New("seed/envelope.yaml: want a schema with $id registry:envelope:1.0.0")
	}
	s.Envelope = m

	kinds, err := readDir(fsys, "seed/"+KindGroup, KindKind)
	if err != nil {
		return nil, err
	}
	rels, err := readDir(fsys, "seed/"+RelationGroup, RelationKind)
	if err != nil {
		return nil, err
	}
	// The kind that defines kinds goes first: everything else pins it.
	slices.SortStableFunc(kinds, func(a, b *Entry) int {
		return boolCmp(a.ArtifactID != "kind", b.ArtifactID != "kind")
	})
	s.Kinds, s.Relations = kinds, rels

	if err := expectExactly(KindGroup, kinds, ReservedKinds); err != nil {
		return nil, err
	}
	if err := expectExactly(RelationGroup, rels, ReservedRelations); err != nil {
		return nil, err
	}
	for _, k := range kinds {
		if k.ArtifactID != "kind" && k.ArtifactID != "relation" {
			continue
		}
		// Seed entries never derive edges; the loader relies on that.
		if refs, _ := k.Metadata["refFields"].([]any); len(refs) > 0 {
			return nil, fmt.Errorf("%s: kind %s declares refFields; the seed loader does not derive edges", k.File, k.Coord())
		}
	}
	return s, nil
}

func boolCmp(a, b bool) int {
	switch {
	case a == b:
		return 0
	case a:
		return 1
	}
	return -1
}

func readDir(fsys fs.FS, dir, kind string) ([]*Entry, error) {
	names, err := fs.Glob(fsys, dir+"/*.yaml")
	if err != nil {
		return nil, err
	}
	group := path.Base(dir)
	var out []*Entry
	for _, name := range names {
		b, err := fs.ReadFile(fsys, name)
		if err != nil {
			return nil, err
		}
		for i, doc := range syntax.SplitYAMLStream(b) {
			file := fmt.Sprintf("%s (document %d)", name, i+1)
			e, err := parseEntry(file, doc)
			if err != nil {
				return nil, err
			}
			if e.GroupID != group || e.Kind != kind {
				return nil, fmt.Errorf("%s: %s has kind %s; files in %s must be %s entries in group %s",
					file, e.Coord(), e.Kind, dir, kind, group)
			}
			out = append(out, e)
		}
	}
	return out, nil
}

func parseEntry(file string, doc []byte) (*Entry, error) {
	_, v, err := syntax.ParseYAML(doc)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s: want a mapping", file)
	}
	str := func(k string) (string, error) {
		s, ok := m[k].(string)
		if !ok || s == "" {
			return "", fmt.Errorf("%s: %s is required and must be a string", file, k)
		}
		return s, nil
	}
	if _, ok := m["related"]; ok {
		return nil, fmt.Errorf("%s: seed entries cannot declare related edges", file)
	}
	e := &Entry{File: file, Metadata: map[string]any{}}
	for k, v := range m {
		if !envelopeKeys[k] {
			e.Metadata[k] = v
		}
	}
	if _, err := e.MetadataJSON(); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	var vs string
	for _, f := range []struct {
		key string
		dst *string
	}{{"groupId", &e.GroupID}, {"artifactId", &e.ArtifactID}, {"version", &vs}, {"kind", &e.Kind}, {"summary", &e.Summary}} {
		if *f.dst, err = str(f.key); err != nil {
			return nil, err
		}
	}
	if e.Version, err = version.Parse(vs); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	if !e.Version.Snapshot {
		return nil, fmt.Errorf("%s: seed entries must be SNAPSHOTs, got %s", file, vs)
	}
	if raw, ok := m["tags"]; ok {
		list, ok := raw.([]any)
		if !ok {
			return nil, fmt.Errorf("%s: tags must be a list", file)
		}
		for _, t := range list {
			s, ok := t.(string)
			if !ok || s != strings.ToLower(s) || len(s) > 64 {
				return nil, fmt.Errorf("%s: tag %v must be a lowercase string of at most 64 characters", file, t)
			}
			e.Tags = append(e.Tags, s)
		}
	}
	return e, nil
}

func expectExactly(group string, got []*Entry, want []string) error {
	seen := map[string]bool{}
	for _, e := range got {
		if seen[e.ArtifactID] {
			return fmt.Errorf("seed: %s:%s defined twice", group, e.ArtifactID)
		}
		seen[e.ArtifactID] = true
	}
	var missing, extra []string
	for _, w := range want {
		if !seen[w] {
			missing = append(missing, w)
		}
		delete(seen, w)
	}
	for k := range seen {
		extra = append(extra, k)
	}
	slices.Sort(extra)
	if len(missing) > 0 || len(extra) > 0 {
		return fmt.Errorf("seed: %s: missing %v, unexpected %v", group, missing, extra)
	}
	return nil
}

// Result reports what Load did, by coordinate.
type Result struct {
	Created, Updated, Unchanged []string
	// Promoted lists seed entries already promoted whose seed differs.
	// They are left alone: released content is immutable.
	Promoted []string
}

// Load writes the seed in one transaction.
func Load(ctx context.Context, st *store.Store, keys *mac.Keyring, s *Seed) (*Result, error) {
	res := &Result{}
	err := st.Tx(ctx, func(tx *sql.Tx) error {
		l := &loader{ctx: ctx, tx: tx, keys: keys, res: res}
		if err := l.principal(); err != nil {
			return err
		}
		for _, e := range append(slices.Clone(s.Kinds), s.Relations...) {
			if err := l.entry(e); err != nil {
				return fmt.Errorf("seed %s: %w", e.Coord(), err)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

type loader struct {
	ctx      context.Context
	tx       *sql.Tx
	keys     *mac.Keyring
	res      *Result
	actor    int64
	kindPins map[string]int64 // kind coordinate -> its SNAPSHOT version pk
}

func (l *loader) exec(q string, args ...any) (sql.Result, error) {
	return l.tx.ExecContext(l.ctx, q, args...)
}

func (l *loader) principal() error {
	if _, err := l.exec(`INSERT INTO principal (name, type) VALUES (?, 'system') ON CONFLICT (name) DO NOTHING`, Principal); err != nil {
		return err
	}
	return l.tx.QueryRowContext(l.ctx, `SELECT pk FROM principal WHERE name = ? AND type = 'system'`, Principal).Scan(&l.actor)
}

func (l *loader) entry(e *Entry) error {
	var artifactPK int64
	err := l.tx.QueryRowContext(l.ctx, `SELECT pk FROM artifact WHERE group_id = ? AND artifact_id = ?`,
		e.GroupID, e.ArtifactID).Scan(&artifactPK)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if artifactPK, err = l.createArtifact(e); err != nil {
			return err
		}
		return l.createVersion(e, artifactPK)
	case err != nil:
		return err
	}

	var (
		versionPK, rev  int64
		state, macKeyID string
		contentMAC      string
	)
	err = l.tx.QueryRowContext(l.ctx, `
		SELECT pk, rev, state, content_mac, mac_key_id FROM version
		WHERE artifact_pk = ? AND major = ? AND minor = ? AND patch = ? AND snapshot = 1`,
		artifactPK, e.Version.Major, e.Version.Minor, e.Version.Patch,
	).Scan(&versionPK, &rev, &state, &contentMAC, &macKeyID)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		// The seed moved to a new version: add it beside the old ones.
		return l.createVersion(e, artifactPK)
	case err != nil:
		return err
	}
	in, err := e.macInput()
	if err != nil {
		return err
	}
	sameContent := l.keys.Verify(macKeyID, contentMAC, in)
	sameTags, err := l.sameTags(e, versionPK)
	if err != nil {
		return err
	}
	switch {
	case sameContent && sameTags:
		l.res.Unchanged = append(l.res.Unchanged, e.Coord())
	case state != "snapshot":
		l.res.Promoted = append(l.res.Promoted, e.Coord())
	case sameContent:
		// Tags are per version and not part of the content: no new revision.
		if err := l.writeTags(e, versionPK); err != nil {
			return err
		}
		l.res.Updated = append(l.res.Updated, e.Coord())
	default:
		return l.update(e, versionPK, rev)
	}
	return l.rememberPin(e, versionPK)
}

func (l *loader) sameTags(e *Entry, versionPK int64) (bool, error) {
	rows, err := l.tx.QueryContext(l.ctx, `SELECT tag FROM tag WHERE version_pk = ? ORDER BY tag`, versionPK)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	var have []string
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			return false, err
		}
		have = append(have, t)
	}
	want := slices.Sorted(slices.Values(e.Tags))
	return slices.Equal(have, want), rows.Err()
}

// writeTags replaces a version's tags with e's.
func (l *loader) writeTags(e *Entry, versionPK int64) error {
	if _, err := l.exec(`DELETE FROM tag WHERE version_pk = ?`, versionPK); err != nil {
		return err
	}
	for _, t := range e.Tags {
		if _, err := l.exec(`INSERT INTO tag (version_pk, tag) VALUES (?, ?)`, versionPK, t); err != nil {
			return err
		}
	}
	return nil
}

func (l *loader) rememberPin(e *Entry, versionPK int64) error {
	if e.GroupID == KindGroup {
		if l.kindPins == nil {
			l.kindPins = map[string]int64{}
		}
		l.kindPins[e.Coord()] = versionPK
	}
	return nil
}

// kindRefs returns the artifact pk of e's kind and the version it pins.
// registry.kind:kind is its own kind: its artifact row has kind_pk NULL.
func (l *loader) kindRefs(e *Entry) (kindPK sql.NullInt64, pin sql.NullInt64, err error) {
	if e.Coord() == KindKind {
		return
	}
	pinPK, ok := l.kindPins[e.Kind]
	if !ok {
		return kindPK, pin, fmt.Errorf("kind %s is not loaded yet", e.Kind)
	}
	if err = l.tx.QueryRowContext(l.ctx, `SELECT artifact_pk FROM version WHERE pk = ?`, pinPK).Scan(&kindPK); err != nil {
		return
	}
	return kindPK, sql.NullInt64{Int64: pinPK, Valid: true}, nil
}

func (l *loader) createArtifact(e *Entry) (int64, error) {
	kindPK, _, err := l.kindRefs(e)
	if err != nil {
		return 0, err
	}
	r, err := l.exec(`INSERT INTO artifact (group_id, artifact_id, kind_pk, created_by_pk) VALUES (?, ?, ?, ?)`,
		e.GroupID, e.ArtifactID, kindPK, l.actor)
	if err != nil {
		return 0, err
	}
	return r.LastInsertId()
}

func (l *loader) createVersion(e *Entry, artifactPK int64) error {
	_, pin, err := l.kindRefs(e)
	if err != nil {
		return err
	}
	meta, sum, keyID, err := l.sums(e)
	if err != nil {
		return err
	}
	// The pk is chosen here, not assigned by SQLite, because the kind of
	// kinds pins itself and the schema checks the pin on INSERT. This is
	// safe: the loader runs inside a BEGIN IMMEDIATE transaction.
	var versionPK int64
	if err := l.tx.QueryRowContext(l.ctx, `SELECT ifnull(max(pk), 0) + 1 FROM version`).Scan(&versionPK); err != nil {
		return err
	}
	if e.Coord() == KindKind {
		pin = sql.NullInt64{Int64: versionPK, Valid: true}
	}
	if _, err := l.exec(`
		INSERT INTO version (pk, artifact_pk, major, minor, patch, snapshot, state, kind_version_pk,
		                     summary, content_type, metadata, content, content_mac, mac_key_id, created_by_pk)
		VALUES (?, ?, ?, ?, ?, 1, 'snapshot', ?, ?, ?, ?, ?, ?, ?, ?)`,
		versionPK, artifactPK, e.Version.Major, e.Version.Minor, e.Version.Patch, pin,
		e.Summary, contentType, string(meta), emptyBody, sum, keyID, l.actor); err != nil {
		return err
	}
	if err := l.writeDerived(e, versionPK, 1, meta, sum, keyID); err != nil {
		return err
	}
	l.res.Created = append(l.res.Created, e.Coord())
	return l.rememberPin(e, versionPK)
}

func (l *loader) update(e *Entry, versionPK, baseRev int64) error {
	meta, sum, keyID, err := l.sums(e)
	if err != nil {
		return err
	}
	r, err := l.exec(`
		UPDATE version SET summary = ?, metadata = ?, content = ?, content_mac = ?, mac_key_id = ?, rev = rev + 1
		WHERE pk = ? AND rev = ? AND state = 'snapshot'`,
		e.Summary, string(meta), emptyBody, sum, keyID, versionPK, baseRev)
	if err != nil {
		return err
	}
	if n, _ := r.RowsAffected(); n != 1 {
		return errors.New("stale revision")
	}
	if _, err := l.exec(`DELETE FROM search_text WHERE version_pk = ?`, versionPK); err != nil {
		return err
	}
	if err := l.writeDerived(e, versionPK, baseRev+1, meta, sum, keyID); err != nil {
		return err
	}
	l.res.Updated = append(l.res.Updated, e.Coord())
	return l.rememberPin(e, versionPK)
}

// emptyBody is stored for metadata-only entries. It must be non-nil: a NULL
// content column means purged.
var emptyBody = []byte{}

// sums returns e's canonical metadata and its content MAC.
func (l *loader) sums(e *Entry) (meta []byte, sum, keyID string, err error) {
	if meta, err = e.MetadataJSON(); err != nil {
		return
	}
	in, err := e.macInput()
	if err != nil {
		return
	}
	sum, keyID = l.keys.Sum(in)
	return
}

// writeDerived writes the revision, tags, search text and audit row for a
// SNAPSHOT at revision rev.
func (l *loader) writeDerived(e *Entry, versionPK, rev int64, meta []byte, sum, keyID string) error {
	if _, err := l.exec(`
		INSERT INTO revision (version_pk, rev, metadata, content, content_mac, mac_key_id, actor_pk)
		VALUES (?, ?, ?, ?, ?, ?, ?)`, versionPK, rev, string(meta), emptyBody, sum, keyID, l.actor); err != nil {
		return err
	}
	if err := l.writeTags(e, versionPK); err != nil {
		return err
	}
	// Kind and relation entries declare no searchable fields; their
	// coordinate and summary are what text search sees.
	if _, err := l.exec(`INSERT INTO search_text (version_pk, group_id, artifact_id, summary) VALUES (?, ?, ?, ?)`,
		versionPK, e.GroupID, e.ArtifactID, e.Summary); err != nil {
		return err
	}
	action := "seed.create"
	if rev > 1 {
		action = "seed.update"
	}
	detail, _ := json.Marshal(map[string]any{"rev": rev, "macKeyId": keyID})
	_, err := l.exec(`INSERT INTO audit (actor_pk, action, target, detail) VALUES (?, ?, ?, ?)`,
		l.actor, action, e.Coord()+":"+e.Version.String(), string(detail))
	return err
}
