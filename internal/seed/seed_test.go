package seed

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"istando.dev"
	"istando.dev/internal/mac"
	"istando.dev/internal/store"
)

func testKeys(t *testing.T) *mac.Keyring {
	t.Helper()
	k, err := mac.NewKeyring("test-1", bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func openStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "istando.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func TestParseEmbeddedSeed(t *testing.T) {
	s, err := Parse(istando.SeedFS)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Kinds) != 19 || len(s.Relations) != 13 {
		t.Fatalf("got %d kinds, %d relations; want 19, 13", len(s.Kinds), len(s.Relations))
	}
	if s.Kinds[0].Coord() != KindKind {
		t.Fatalf("first kind is %s", s.Kinds[0].Coord())
	}
	for _, e := range append(s.Kinds, s.Relations...) {
		for _, k := range []string{"groupId", "artifactId", "version", "kind", "summary", "tags"} {
			if _, ok := e.Metadata[k]; ok {
				t.Errorf("%s: envelope key %s left in metadata", e.Coord(), k)
			}
		}
	}
	if s.Kinds[0].Metadata["contentType"] != "application/yaml" {
		t.Errorf("kind metadata = %v", s.Kinds[0].Metadata)
	}
}

func TestLoad(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	keys := testKeys(t)
	s, err := Parse(istando.SeedFS)
	if err != nil {
		t.Fatal(err)
	}
	res, err := Load(ctx, st, keys, s)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Created) != 32 {
		t.Fatalf("created %d entries, want 32", len(res.Created))
	}

	q := func(query string, args ...any) int {
		t.Helper()
		var n int
		if err := st.DB.QueryRow(query, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	checks := []struct {
		name  string
		query string
		want  int
	}{
		{"artifacts", `SELECT count(*) FROM artifact`, 32},
		{"all SNAPSHOTs", `SELECT count(*) FROM version WHERE state = 'snapshot' AND snapshot = 1`, 32},
		{"kind of kinds has no kind_pk", `SELECT count(*) FROM artifact WHERE kind_pk IS NULL`, 1},
		{"kind of kinds pins itself", `SELECT count(*) FROM version v JOIN artifact a ON a.pk = v.artifact_pk
			WHERE a.group_id = 'registry.kind' AND a.artifact_id = 'kind' AND v.kind_version_pk = v.pk`, 1},
		{"kinds are kind entries", `SELECT count(*) FROM artifact a JOIN artifact k ON k.pk = a.kind_pk
			WHERE a.group_id = 'registry.kind' AND k.group_id || ':' || k.artifact_id = 'registry.kind:kind'`, 18},
		{"relations are relation entries", `SELECT count(*) FROM artifact a JOIN artifact k ON k.pk = a.kind_pk
			WHERE a.group_id = 'registry.relation' AND k.group_id || ':' || k.artifact_id = 'registry.kind:relation'`, 13},
		{"every version pins its kind's version", `SELECT count(*) FROM version v JOIN artifact a ON a.pk = v.artifact_pk
			JOIN version kv ON kv.pk = v.kind_version_pk
			WHERE kv.artifact_pk = ifnull(a.kind_pk, a.pk)`, 32},
		{"revision 1 each", `SELECT count(*) FROM revision WHERE rev = 1`, 32},
		{"reserved tags", `SELECT count(*) FROM tag WHERE tag = 'registry:reserved' AND namespace = 'registry'`, 19},
		{"search rows", `SELECT count(*) FROM search_text`, 32},
		{"text search by coordinate", `SELECT count(*) FROM search_fts WHERE search_fts MATCH 'artifact_id : openapi'`, 1},
		{"text search by summary", `SELECT count(*) FROM search_fts WHERE search_fts MATCH 'summary : predicate'`, 1},
		{"audit rows", `SELECT count(*) FROM audit WHERE action = 'seed.create'`, 32},
		{"MAC key id", `SELECT count(*) FROM version WHERE mac_key_id = 'test-1' AND length(content_mac) = 64`, 32},
		{"content type", `SELECT count(*) FROM version WHERE content_type = 'application/yaml'`, 32},
	}
	for _, c := range checks {
		if got := q(c.query); got != c.want {
			t.Errorf("%s: got %d, want %d", c.name, got, c.want)
		}
	}

	// Metadata only: canonical JSON metadata, empty (not NULL) body.
	var meta string
	var content []byte
	var contentNull bool
	st.DB.QueryRow(`SELECT v.metadata, v.content, v.content IS NULL FROM version v JOIN artifact a ON a.pk = v.artifact_pk
		WHERE a.group_id = 'registry.relation' AND a.artifact_id = 'uses'`).Scan(&meta, &content, &contentNull)
	if want := `{"allowCycles":false,"inverse":"used-by","scope":"either"}`; meta != want {
		t.Errorf("relation metadata = %s, want %s", meta, want)
	}
	if contentNull || len(content) != 0 {
		t.Errorf("relation body = %q (null %v), want empty", content, contentNull)
	}

	// The MAC covers {metadata, summary} and the empty body.
	for _, e := range s.Relations {
		if e.ArtifactID != "uses" {
			continue
		}
		in, _ := e.macInput()
		var sum, keyID string
		st.DB.QueryRow(`SELECT v.content_mac, v.mac_key_id FROM version v JOIN artifact a ON a.pk = v.artifact_pk
			WHERE a.group_id = 'registry.relation' AND a.artifact_id = 'uses'`).Scan(&sum, &keyID)
		if !keys.Verify(keyID, sum, in) {
			t.Error("stored MAC does not cover metadata and summary")
		}
	}

	// Loading again changes nothing.
	res, err = Load(ctx, st, keys, s)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Unchanged) != 32 || len(res.Created)+len(res.Updated) != 0 {
		t.Fatalf("second load: %+v", res)
	}
	if got := q(`SELECT count(*) FROM revision`); got != 32 {
		t.Errorf("second load wrote revisions: %d", got)
	}
}

func TestLoadUpdatesChangedSnapshot(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	keys := testKeys(t)
	s, _ := Parse(istando.SeedFS)
	if _, err := Load(ctx, st, keys, s); err != nil {
		t.Fatal(err)
	}
	for _, r := range s.Relations {
		if r.ArtifactID == "uses" {
			r.Metadata["inverse"] = "used-by-edited"
			r.Summary = "Zanzibar summary."
		}
	}
	res, err := Load(ctx, st, keys, s)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Updated) != 1 || res.Updated[0] != "registry.relation:uses" {
		t.Fatalf("updated = %v", res.Updated)
	}
	var rev, revisions, fts int
	st.DB.QueryRow(`SELECT v.rev FROM version v JOIN artifact a ON a.pk = v.artifact_pk WHERE a.artifact_id = 'uses'`).Scan(&rev)
	st.DB.QueryRow(`SELECT count(*) FROM revision r JOIN version v ON v.pk = r.version_pk JOIN artifact a ON a.pk = v.artifact_pk WHERE a.artifact_id = 'uses'`).Scan(&revisions)
	st.DB.QueryRow(`SELECT count(*) FROM search_fts WHERE search_fts MATCH 'zanzibar'`).Scan(&fts)
	if rev != 2 || revisions != 2 || fts != 1 {
		t.Fatalf("rev %d, revisions %d, fts hits %d; want 2, 2, 1", rev, revisions, fts)
	}
}

func TestLoadLeavesPromotedAlone(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	keys := testKeys(t)
	s, _ := Parse(istando.SeedFS)
	if _, err := Load(ctx, st, keys, s); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB.Exec(`UPDATE version SET state = 'promoted' WHERE artifact_pk =
		(SELECT pk FROM artifact WHERE group_id = 'registry.relation' AND artifact_id = 'uses')`); err != nil {
		t.Fatal(err)
	}
	for _, r := range s.Relations {
		if r.ArtifactID == "uses" {
			r.Metadata["allowCycles"] = true
		}
	}
	res, err := Load(ctx, st, keys, s)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Promoted) != 1 || len(res.Updated) != 0 {
		t.Fatalf("result = %+v", res)
	}
}

func TestLoadTagOnlyChange(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	keys := testKeys(t)
	s, _ := Parse(istando.SeedFS)
	if _, err := Load(ctx, st, keys, s); err != nil {
		t.Fatal(err)
	}
	s.Kinds[1].Tags = append(s.Kinds[1].Tags, "stable")
	res, err := Load(ctx, st, keys, s)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Updated) != 1 || res.Updated[0] != s.Kinds[1].Coord() {
		t.Fatalf("updated = %v", res.Updated)
	}
	var tags, revs int
	st.DB.QueryRow(`SELECT count(*) FROM tag WHERE tag = 'stable'`).Scan(&tags)
	st.DB.QueryRow(`SELECT count(*) FROM revision`).Scan(&revs)
	if tags != 1 || revs != 32 {
		t.Fatalf("stable tags %d, revisions %d; want 1, 32", tags, revs)
	}
}

func TestLoadVersionBump(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	keys := testKeys(t)
	s, _ := Parse(istando.SeedFS)
	if _, err := Load(ctx, st, keys, s); err != nil {
		t.Fatal(err)
	}
	// Bump registry.kind:kind itself and one relation.
	s.Kinds[0].Version.Minor = 1
	s.Relations[0].Version.Minor = 1
	res, err := Load(ctx, st, keys, s)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Created) != 2 {
		t.Fatalf("created = %v", res.Created)
	}
	var versions, selfPinned, pinnedToNew int
	st.DB.QueryRow(`SELECT count(*) FROM version`).Scan(&versions)
	st.DB.QueryRow(`SELECT count(*) FROM version WHERE kind_version_pk = pk`).Scan(&selfPinned)
	// Entries written in this load pin the new kind:kind SNAPSHOT.
	st.DB.QueryRow(`SELECT count(*) FROM version v JOIN version k ON k.pk = v.kind_version_pk
		WHERE k.minor = 1 AND k.artifact_pk = (SELECT pk FROM artifact WHERE group_id = 'registry.kind' AND artifact_id = 'kind')`).Scan(&pinnedToNew)
	if versions != 34 || selfPinned != 2 || pinnedToNew != 1 {
		t.Fatalf("versions %d, self-pinned %d, pinned to new kind %d; want 34, 2, 1", versions, selfPinned, pinnedToNew)
	}
}

func TestLoadAfterKeyRotation(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	old := testKeys(t)
	s, _ := Parse(istando.SeedFS)
	if _, err := Load(ctx, st, old, s); err != nil {
		t.Fatal(err)
	}
	rotated, err := mac.NewKeyring("test-2", bytes.Repeat([]byte{8}, 32))
	if err != nil {
		t.Fatal(err)
	}
	if err := rotated.AddVerifyOnly("test-1", bytes.Repeat([]byte{7}, 32)); err != nil {
		t.Fatal(err)
	}
	res, err := Load(ctx, st, rotated, s)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Unchanged) != 32 {
		t.Fatalf("after rotation: %+v", res)
	}
}

func TestParseRejects(t *testing.T) {
	base := map[string]string{}
	for _, name := range []string{"seed/envelope.yaml"} {
		b, _ := istando.SeedFS.ReadFile(name)
		base[name] = string(b)
	}
	entries, _ := istando.SeedFS.ReadDir("seed/registry.kind")
	for _, e := range entries {
		b, _ := istando.SeedFS.ReadFile("seed/registry.kind/" + e.Name())
		base["seed/registry.kind/"+e.Name()] = string(b)
	}
	rel, _ := istando.SeedFS.ReadFile("seed/registry.relation/relations.yaml")
	base["seed/registry.relation/relations.yaml"] = string(rel)

	tests := []struct {
		name   string
		file   string
		mutate func(string) string
		want   string
	}{
		{"missing kind", "seed/registry.kind/git.yaml", func(string) string { return "" }, "missing [git]"},
		{"release version", "seed/registry.kind/git.yaml",
			func(s string) string { return strings.Replace(s, "1.0.0-SNAPSHOT", "1.0.0", 1) }, "must be SNAPSHOTs"},
		{"anchor", "seed/registry.kind/git.yaml",
			func(s string) string { return strings.Replace(s, "summary:", "summary: &a", 1) }, "anchors"},
		{"duplicate key", "seed/registry.kind/git.yaml",
			func(s string) string { return s + "summary: again\n" }, "duplicate key"},
		{"wrong group", "seed/registry.kind/git.yaml",
			func(s string) string {
				return strings.Replace(s, "groupId: registry.kind", "groupId: registry.relation", 1)
			}, "must be"},
		{"trailing comment parses", "seed/registry.kind/git.yaml",
			func(s string) string { return s + "# trailing comment\n" }, ""},
		{"related edges", "seed/registry.kind/git.yaml",
			func(s string) string { return s + "related: [{ref: registry.kind:kind, relation: uses}]\n" }, "cannot declare related"},
		{"duplicate relation", "seed/registry.relation/relations.yaml",
			func(s string) string {
				return s + "---\ngroupId: registry.relation\nartifactId: uses\nversion: 1.0.0-SNAPSHOT\nkind: registry.kind:relation\nsummary: x\nscope: either\n"
			},
			"defined twice"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fsys := fstest.MapFS{}
			for name, body := range base {
				if name == tt.file {
					body = tt.mutate(body)
					if body == "" {
						continue
					}
				}
				fsys[name] = &fstest.MapFile{Data: []byte(body)}
			}
			_, err := Parse(fsys)
			if tt.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error %v, want %q", err, tt.want)
			}
		})
	}
}
