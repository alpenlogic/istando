package registry

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"istando.dev"
	"istando.dev/internal/mac"
	"istando.dev/internal/seed"
	"istando.dev/internal/store"
	"istando.dev/internal/validate"
)

type env struct {
	t   *testing.T
	ctx context.Context
	st  *store.Store
	svc *Service
}

// newEnv opens a seeded registry with an admin (heather), her agent
// (helper), a second user (carol) and the team "finance": heather
// maintains it and carol is a member. With bootstrap set, the built-in
// kinds are released.
func newEnv(t *testing.T, bootstrap bool) *env {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "istando.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	keys, err := mac.NewKeyring("k1", bytes.Repeat([]byte("k"), 32))
	if err != nil {
		t.Fatal(err)
	}
	sd, err := seed.Parse(istando.SeedFS)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := seed.Load(ctx, st, keys, sd); err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, ctx: ctx, st: st, svc: New(st, keys, sd.Envelope, seed.ReservedKinds)}
	if _, err := e.svc.InitAdmin(ctx, "heather"); err != nil {
		t.Fatal(err)
	}
	admin := e.as("heather")
	for _, np := range []NewPrincipal{
		{Name: "helper", Type: Agent, User: "heather"},
		{Name: "carol", Type: User},
		{Name: "carols-agent", Type: Agent, User: "carol"},
		{Name: "notes-agent", Type: Agent, User: "heather", Grants: []string{"write:user.heather.notes"}},
		{Name: "gen", Type: System, Grants: []string{"generate:toml", "write:gen"}},
	} {
		if err := e.svc.CreatePrincipal(ctx, admin, np); err != nil {
			t.Fatal(err)
		}
	}
	for _, q := range []string{
		`INSERT INTO team (name) VALUES ('finance')`,
		`INSERT INTO team_member (team_pk, principal_pk, role) SELECT t.pk, p.pk, 'maintainer' FROM team t, principal p WHERE t.name = 'finance' AND p.name = 'heather'`,
		`INSERT INTO team_member (team_pk, principal_pk, role) SELECT t.pk, p.pk, 'member' FROM team t, principal p WHERE t.name = 'finance' AND p.name = 'carol'`,
		`INSERT INTO group_owner (group_id, owner_team_pk) SELECT 'finance', pk FROM team WHERE name = 'finance'`,
	} {
		if _, err := st.DB.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if bootstrap {
		if _, err := e.svc.Bootstrap(ctx, admin); err != nil {
			t.Fatal(err)
		}
	}
	return e
}

func (e *env) as(name string) *Principal {
	e.t.Helper()
	p, err := e.svc.PrincipalByName(e.ctx, name)
	if err != nil {
		e.t.Fatal(err)
	}
	return p
}

func text(group, art, ver, body string) Write {
	return Write{GroupID: group, ArtifactID: art, Version: ver, Kind: "text", Summary: "A note.", Body: []byte(body)}
}

func (e *env) create(who string, w Write) *Written {
	e.t.Helper()
	out, err := e.svc.Create(e.ctx, e.as(who), w)
	if err != nil {
		e.t.Fatalf("create %s:%s:%s as %s: %v", w.GroupID, w.ArtifactID, w.Version, who, err)
	}
	return out
}

func wantCode(t *testing.T, err error, code Code) *Error {
	t.Helper()
	var e *Error
	if !errors.As(err, &e) || e.Code != code {
		t.Fatalf("got %v, want %s", err, code)
	}
	return e
}

func hasRule(issues []validate.Issue, rule string) bool {
	for _, i := range issues {
		if i.Rule == rule {
			return true
		}
	}
	return false
}

func TestBootstrap(t *testing.T) {
	e := newEnv(t, false)
	_, err := e.svc.Create(e.ctx, e.as("heather"), text("user.heather", "a", "1.0.0-SNAPSHOT", "x"))
	if err := wantCode(t, err, CodeConflict); !strings.Contains(err.Msg, "bootstrap") {
		t.Fatalf("before bootstrap: %v", err)
	}
	ne := wantCode(t, func() error { _, err := e.svc.Bootstrap(e.ctx, e.as("helper")); return err }(), CodeNeedsUser)
	if ne.NeedsUser.Command != "istando bootstrap" {
		t.Fatalf("agent bootstrap: %+v", ne.NeedsUser)
	}
	wantCode(t, func() error { _, err := e.svc.Bootstrap(e.ctx, e.as("carol")); return err }(), CodeForbidden)

	got, err := e.svc.Bootstrap(e.ctx, e.as("heather"))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(seed.ReservedKinds)+len(seed.ReservedRelations) || got[0] != "registry.kind:kind:1.0.0" {
		t.Fatalf("released %d, first %v", len(got), got)
	}
	again, err := e.svc.Bootstrap(e.ctx, e.as("heather"))
	if err != nil || len(again) != 0 {
		t.Fatalf("second bootstrap: %v %v", again, err)
	}
	var selfPinned bool
	e.st.DB.QueryRow(`SELECT v.kind_version_pk = v.pk FROM version v JOIN artifact a ON a.pk = v.artifact_pk
		WHERE a.group_id = 'registry.kind' AND a.artifact_id = 'kind' AND v.state = 'release'`).Scan(&selfPinned)
	if !selfPinned {
		t.Fatal("registry.kind:kind's release does not pin itself")
	}
}

func TestSnapshotLifecycle(t *testing.T) {
	e := newEnv(t, true)
	w := text("user.heather", "notes", "1.0.0-SNAPSHOT", "first")
	out := e.create("helper", w)
	if out.Rev != 1 || out.MAC == "" {
		t.Fatalf("create: %+v", out)
	}
	_, err := e.svc.Create(e.ctx, e.as("helper"), w)
	wantCode(t, err, CodeConflict)

	// Updates name their base revision.
	w.Body = []byte("second")
	_, err = e.svc.Update(e.ctx, e.as("helper"), out.Coord, 0, w)
	wantCode(t, err, CodeConflict)
	up, err := e.svc.Update(e.ctx, e.as("helper"), out.Coord, 1, w)
	if err != nil || up.Rev != 2 || up.MAC == out.MAC {
		t.Fatalf("update: %+v %v", up, err)
	}
	got, err := e.svc.Get(e.ctx, e.as("heather"), out.Coord, GetOptions{})
	if err != nil || string(got.Body) != "second" || got.Rev != 2 || got.ContentType != "text/plain" {
		t.Fatalf("get: %+v %v", got, err)
	}
	revs := func() (n int) {
		e.st.DB.QueryRow(`SELECT count(*) FROM revision r JOIN version v ON v.pk = r.version_pk JOIN artifact a ON a.pk = v.artifact_pk
			WHERE a.group_id = 'user.heather'`).Scan(&n)
		return
	}
	if revs() != 2 {
		t.Fatalf("revisions %d", revs())
	}
	var audits int
	e.st.DB.QueryRow(`SELECT count(*) FROM audit WHERE action LIKE 'snapshot.%' AND on_behalf_of_pk IS NOT NULL`).Scan(&audits)
	if audits != 2 {
		t.Fatalf("agent writes audited on behalf of the user: %d", audits)
	}

	// Invisible means nonexistent.
	_, err = e.svc.Get(e.ctx, e.as("carol"), out.Coord, GetOptions{})
	wantCode(t, err, CodeNotFound)
	_, err = e.svc.Update(e.ctx, e.as("carols-agent"), out.Coord, 2, w)
	wantCode(t, err, CodeNotFound)

	// A true delete needs the user.
	ne := wantCode(t, func() error { _, err := e.svc.Delete(e.ctx, e.as("helper"), out.Coord, Bound{}); return err }(), CodeNeedsUser)
	if ne.NeedsUser.Rev != 2 || ne.NeedsUser.MAC != up.MAC || !strings.HasPrefix(ne.NeedsUser.Command, "istando delete user.heather:notes:1.0.0-SNAPSHOT --rev 2 --mac ") {
		t.Fatalf("needs user: %+v", ne.NeedsUser)
	}
	_, err = e.svc.Delete(e.ctx, e.as("heather"), out.Coord, Bound{Rev: 1, MAC: out.MAC})
	wantCode(t, err, CodeConflict)
	if _, err := e.svc.Delete(e.ctx, e.as("heather"), out.Coord, Bound{Rev: 2, MAC: up.MAC}); err != nil {
		t.Fatal(err)
	}
	_, err = e.svc.Get(e.ctx, e.as("heather"), out.Coord, GetOptions{})
	wantCode(t, err, CodeNotFound)
	var left int
	e.st.DB.QueryRow(`SELECT count(*) FROM revision WHERE version_pk NOT IN (SELECT pk FROM version)`).Scan(&left)
	if revs() != 0 || left != 0 {
		t.Fatalf("revisions left after delete: %d, orphans %d", revs(), left)
	}
}

func TestWritePermissions(t *testing.T) {
	e := newEnv(t, true)
	tests := []struct {
		name, who, group string
		code             Code // "" = allowed
	}{
		{"owner", "heather", "user.heather", ""},
		{"owner's agent", "helper", "user.heather.sub", ""},
		{"someone else's group", "carol", "user.heather", CodeForbidden},
		{"team member", "carol", "finance", ""},
		{"team member's agent", "carols-agent", "finance.research", ""},
		{"unowned group", "heather", "nobody", CodeForbidden},
		{"narrowed agent outside its groups", "notes-agent", "user.heather", CodeForbidden},
		{"narrowed agent inside", "notes-agent", "user.heather.notes", ""},
		{"system group", "carol", "registry.kind.added", CodeForbidden},
		{"system principal without grant", "gen", "finance", CodeForbidden},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := text(tt.group, "n"+string(rune('a'+i)), "1.0.0-SNAPSHOT", "x")
			_, err := e.svc.Create(e.ctx, e.as(tt.who), w)
			if tt.code == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			wantCode(t, err, tt.code)
		})
	}
}

// T1: toml is written only by its generator.
func TestGeneratedKind(t *testing.T) {
	e := newEnv(t, true)
	src := e.create("heather", text("user.heather", "src", "1.0.0-SNAPSHOT", "x"))
	w := Write{GroupID: "gen", ArtifactID: "conf", Version: "1.0.0-SNAPSHOT", Kind: "toml", Summary: "Generated config.",
		Metadata: map[string]any{"generatedFrom": src.Coord, "generator": "gen@0.1.0"}, Body: []byte("a = 1\n")}
	_, err := e.svc.Create(e.ctx, e.as("heather"), w)
	wantCode(t, err, CodeForbidden)
	// The generator's own grants decide; heather's source is invisible to it, so
	// the reference is a warning on a SNAPSHOT.
	out, err := e.svc.Create(e.ctx, e.as("gen"), w)
	if err != nil {
		t.Fatal(err)
	}
	if !hasRule(out.Warnings, "R1") {
		t.Fatalf("warnings %v", out.Warnings)
	}
}

// toml 1.1.0: hand-written TOML is a member's to write; naming a
// generator makes it a generated file, and T1 applies.
func TestHandWrittenToml(t *testing.T) {
	e := newEnv(t, true)
	w := Write{GroupID: "user.heather", ArtifactID: "wrangler", Version: "1.0.0-SNAPSHOT", Kind: "toml",
		Summary: "Worker config.", Body: []byte("name = \"tollbooth\"\n")}
	hand, err := e.svc.Create(e.ctx, e.as("helper"), w)
	if err != nil {
		t.Fatal(err)
	}
	// An agent may not pass a hand edit off as generated output.
	w.Metadata = map[string]any{"generatedFrom": "user.heather:src:1.0.0", "generator": "gen@0.1.0"}
	_, err = e.svc.Update(e.ctx, e.as("helper"), hand.Coord, hand.Rev, w)
	wantCode(t, err, CodeForbidden)
	w.ArtifactID = "other"
	_, err = e.svc.Create(e.ctx, e.as("heather"), w)
	wantCode(t, err, CodeForbidden)
	// generator and generatedFrom come together.
	w.Metadata = map[string]any{"generator": "gen@0.1.0"}
	_, err = e.svc.Create(e.ctx, e.as("gen"), Write{GroupID: "gen", ArtifactID: "half", Version: "1.0.0-SNAPSHOT", Kind: "toml",
		Summary: "x", Metadata: w.Metadata, Body: []byte("a = 1\n")})
	wantCode(t, err, CodeInvalid)
	// Its body is searchable.
	if got := e.search("heather", Query{Text: "tollbooth"}); strings.Join(got, " ") != hand.Coord {
		t.Fatalf("search: %v", got)
	}
}

// json and yaml 1.1.0: the body is searchable.
func TestStructuredBodySearchable(t *testing.T) {
	e := newEnv(t, true)
	for _, w := range []Write{
		{GroupID: "user.heather", ArtifactID: "providers", Version: "1.0.0-SNAPSHOT", Kind: "json", Summary: "Providers.",
			Body: []byte(`{"providers":[{"name":"IEX","serves":["dividends"]}]}`)},
		{GroupID: "user.heather", ArtifactID: "routing", Version: "1.0.0-SNAPSHOT", Kind: "yaml", Summary: "Routing.",
			Body: []byte("earnings: [alphavantage]\n")},
	} {
		e.create("heather", w)
	}
	for text, want := range map[string]string{"IEX dividends": "user.heather:providers:1.0.0-SNAPSHOT", "alphavantage": "user.heather:routing:1.0.0-SNAPSHOT"} {
		if got := e.search("heather", Query{Text: text}); strings.Join(got, " ") != want {
			t.Errorf("%q: %v", text, got)
		}
	}
}

// A new kind release reindexes entries written before it: simulate an
// entry indexed under json 1.0.0 (no searchable fields) and reindex.
func TestReindexKind(t *testing.T) {
	e := newEnv(t, true)
	out := e.create("heather", Write{GroupID: "user.heather", ArtifactID: "providers", Version: "1.0.0-SNAPSHOT", Kind: "json",
		Summary: "Providers.", Body: []byte(`{"name":"IEX"}`)})
	if _, err := e.svc.st.DB.Exec(`UPDATE search_text SET fields = NULL`); err != nil {
		t.Fatal(err)
	}
	if got := e.search("heather", Query{Text: "IEX"}); len(got) != 0 {
		t.Fatalf("before: %v", got)
	}
	if err := e.svc.st.Tx(e.ctx, func(tx *sql.Tx) error { return e.svc.reindexKind(e.ctx, tx, "registry.kind:json") }); err != nil {
		t.Fatal(err)
	}
	if got := e.search("heather", Query{Text: "IEX"}); strings.Join(got, " ") != out.Coord {
		t.Fatalf("after: %v", got)
	}
}

func TestPromote(t *testing.T) {
	e := newEnv(t, true)
	snap := e.create("helper", text("user.heather", "notes", "1.0.0-SNAPSHOT", "body"))

	// An agent never promotes on its own: it gets the exact command.
	ne := wantCode(t, func() error { _, err := e.svc.Promote(e.ctx, e.as("helper"), snap.Coord, Bound{}); return err }(), CodeNeedsUser)
	nu := ne.NeedsUser
	if nu.Action != "promote" || nu.Rev != 1 || nu.MAC != snap.MAC || strings.Join(nu.Confirmers, ",") != "heather" ||
		nu.Command != "istando promote "+snap.Coord+" --rev 1 --mac "+snap.MAC {
		t.Fatalf("needs user: %+v", nu)
	}

	// The person confirms exactly what they reviewed.
	_, err := e.svc.Promote(e.ctx, e.as("heather"), snap.Coord, Bound{Rev: 1, MAC: "stale"})
	wantCode(t, err, CodeConflict)
	pr, err := e.svc.Promote(e.ctx, e.as("heather"), snap.Coord, Bound{Rev: nu.Rev, MAC: nu.MAC})
	if err != nil || pr.Coord != "user.heather:notes:1.0.0" {
		t.Fatalf("promote: %+v %v", pr, err)
	}
	rel, err := e.svc.Get(e.ctx, e.as("helper"), pr.Coord, GetOptions{})
	if err != nil || rel.State != "release" || rel.MAC != snap.MAC || rel.ReleasedAt == "" || string(rel.Body) != "body" {
		t.Fatalf("release: %+v %v", rel, err)
	}
	old, _ := e.svc.Get(e.ctx, e.as("heather"), snap.Coord, GetOptions{})
	if old.State != "promoted" {
		t.Fatalf("snapshot state %s", old.State)
	}
	_, err = e.svc.Update(e.ctx, e.as("heather"), snap.Coord, 1, text("", "", "", "changed"))
	wantCode(t, err, CodeConflict)
	_, err = e.svc.Promote(e.ctx, e.as("heather"), snap.Coord, Bound{Rev: 1, MAC: snap.MAC})
	wantCode(t, err, CodeConflict)
	// The number can't come back as a new SNAPSHOT.
	_, err = e.svc.Create(e.ctx, e.as("heather"), text("user.heather", "notes", "1.0.0-SNAPSHOT", "again"))
	wantCode(t, err, CodeConflict)
}

// Kinds agents execute or follow: an agent can't even ask.
func TestPromoteExecutableKind(t *testing.T) {
	e := newEnv(t, true)
	w := Write{GroupID: "user.heather", ArtifactID: "greet", Version: "1.0.0-SNAPSHOT", Kind: "prompt",
		Summary: "A greeting prompt.", Body: []byte("Say hello.")}
	snap := e.create("helper", w)
	_, err := e.svc.Promote(e.ctx, e.as("helper"), snap.Coord, Bound{})
	wantCode(t, err, CodeForbidden)
	pr, err := e.svc.Promote(e.ctx, e.as("heather"), snap.Coord, Bound{Rev: 1, MAC: snap.MAC})
	if err != nil {
		t.Fatal(err)
	}
	// Status changes follow the promotion rule.
	err = e.svc.SetStatus(e.ctx, e.as("helper"), pr.Coord, Yank, "bad prompt", "")
	wantCode(t, err, CodeForbidden)
	if err := e.svc.SetStatus(e.ctx, e.as("heather"), pr.Coord, Yank, "bad prompt", ""); err != nil {
		t.Fatal(err)
	}
}

// In a team group, a member may write a prompt but only a maintainer
// promotes it.
func TestPromoteNeedsRole(t *testing.T) {
	e := newEnv(t, true)
	snap := e.create("carol", Write{GroupID: "finance", ArtifactID: "greet", Version: "1.0.0-SNAPSHOT", Kind: "prompt",
		Summary: "A greeting prompt.", Body: []byte("Say hello.")})
	_, err := e.svc.Promote(e.ctx, e.as("carol"), snap.Coord, Bound{Rev: 1, MAC: snap.MAC})
	wantCode(t, err, CodeForbidden)
	if _, err := e.svc.Promote(e.ctx, e.as("heather"), snap.Coord, Bound{Rev: 1, MAC: snap.MAC}); err != nil {
		t.Fatal(err)
	}
	// A member may promote a data kind; her agent gets needs-user listing
	// the team's members and maintainers.
	data := e.create("carols-agent", text("finance", "readme", "1.0.0-SNAPSHOT", "x"))
	ne := wantCode(t, func() error { _, err := e.svc.Promote(e.ctx, e.as("carols-agent"), data.Coord, Bound{}); return err }(), CodeNeedsUser)
	if strings.Join(ne.NeedsUser.Confirmers, ",") != "carol,heather" {
		t.Fatalf("confirmers %v", ne.NeedsUser.Confirmers)
	}
	if _, err := e.svc.Promote(e.ctx, e.as("carol"), data.Coord, Bound{Rev: 1, MAC: data.MAC}); err != nil {
		t.Fatal(err)
	}
}

func TestPromoteChecksReferences(t *testing.T) {
	e := newEnv(t, true)
	schema := e.create("heather", Write{GroupID: "user.heather", ArtifactID: "rec", Version: "1.0.0-SNAPSHOT", Kind: "schema",
		Summary: "A record.", Body: []byte(`{"type":"object"}`)})
	csv := Write{GroupID: "user.heather", ArtifactID: "rows", Version: "1.0.0-SNAPSHOT", Kind: "csv", Summary: "Rows.",
		Metadata: map[string]any{"rowSchemaRef": schema.Coord}, Body: []byte("a\n1\n")}
	snap := e.create("heather", csv)
	// A release references releases only (R2), and the agent isn't asked
	// to get a promotion confirmed that would fail.
	_, err := e.svc.Promote(e.ctx, e.as("heather"), snap.Coord, Bound{Rev: 1, MAC: snap.MAC})
	if ie := wantCode(t, err, CodeInvalid); !hasRule(ie.Issues, "R2") {
		t.Fatalf("issues %v", ie.Issues)
	}
	_, err = e.svc.Promote(e.ctx, e.as("helper"), snap.Coord, Bound{})
	wantCode(t, err, CodeInvalid)

	// Release the schema, point at it, and promote.
	if _, err := e.svc.Promote(e.ctx, e.as("heather"), schema.Coord, Bound{Rev: 1, MAC: schema.MAC}); err != nil {
		t.Fatal(err)
	}
	csv.Metadata["rowSchemaRef"] = "user.heather:rec:1.0.0"
	up, err := e.svc.Update(e.ctx, e.as("heather"), snap.Coord, 1, csv)
	if err != nil {
		t.Fatal(err)
	}
	pr, err := e.svc.Promote(e.ctx, e.as("heather"), snap.Coord, Bound{Rev: 2, MAC: up.MAC})
	if err != nil {
		t.Fatal(err)
	}
	var pinnedEdges int
	e.st.DB.QueryRow(`SELECT count(*) FROM edge e JOIN version v ON v.pk = e.subject_version_pk
		WHERE v.state = 'release' AND e.object_version_pk IS NOT NULL AND e.object_coord = 'user.heather:rec:1.0.0'`).Scan(&pinnedEdges)
	if pinnedEdges != 1 {
		t.Fatalf("%s: pinned release edges %d", pr.Coord, pinnedEdges)
	}
}

// A reference written before its target exists dangles, and resolves when
// the target is created.
func TestDanglingEdgeResolves(t *testing.T) {
	e := newEnv(t, true)
	out := e.create("heather", Write{GroupID: "user.heather", ArtifactID: "rows", Version: "1.0.0-SNAPSHOT", Kind: "csv", Summary: "Rows.",
		Metadata: map[string]any{"rowSchemaRef": "user.heather:rec:1.0.0-SNAPSHOT"}, Body: []byte("a\n1\n")})
	if !hasRule(out.Warnings, "R1") {
		t.Fatalf("warnings %v", out.Warnings)
	}
	count := func() (n int) {
		e.st.DB.QueryRow(`SELECT count(*) FROM edge WHERE object_coord = 'user.heather:rec:1.0.0-SNAPSHOT' AND object_version_pk IS NOT NULL`).Scan(&n)
		return
	}
	if count() != 0 {
		t.Fatal("edge resolved before its target exists")
	}
	e.create("heather", Write{GroupID: "user.heather", ArtifactID: "rec", Version: "1.0.0-SNAPSHOT", Kind: "schema",
		Summary: "A record.", Body: []byte(`{"type":"object"}`)})
	if count() != 1 {
		t.Fatal("edge not resolved when the target was created")
	}
}

// R5: a team entry may not reference a personal one.
func TestAudience(t *testing.T) {
	e := newEnv(t, true)
	e.create("heather", Write{GroupID: "user.heather", ArtifactID: "rec", Version: "1.0.0-SNAPSHOT", Kind: "schema",
		Summary: "A record.", Body: []byte(`{"type":"object"}`)})
	_, err := e.svc.Create(e.ctx, e.as("heather"), Write{GroupID: "finance", ArtifactID: "rows", Version: "1.0.0-SNAPSHOT", Kind: "csv",
		Summary: "Rows.", Metadata: map[string]any{"rowSchemaRef": "user.heather:rec:1.0.0-SNAPSHOT"}, Body: []byte("a\n1\n")})
	if ie := wantCode(t, err, CodeInvalid); !hasRule(ie.Issues, "R5") {
		t.Fatalf("issues %v", ie.Issues)
	}
}

func TestStatus(t *testing.T) {
	e := newEnv(t, true)
	snap := e.create("heather", text("user.heather", "notes", "1.0.0-SNAPSHOT", "x"))
	err := e.svc.SetStatus(e.ctx, e.as("helper"), snap.Coord, Yank, "r", "")
	wantCode(t, err, CodeConflict)
	pr, err := e.svc.Promote(e.ctx, e.as("heather"), snap.Coord, Bound{Rev: 1, MAC: snap.MAC})
	if err != nil {
		t.Fatal(err)
	}
	// Reversible changes to data kinds: an agent may act directly.
	wantCode(t, e.svc.SetStatus(e.ctx, e.as("helper"), pr.Coord, Yank, "", ""), CodeInvalid)
	if err := e.svc.SetStatus(e.ctx, e.as("helper"), pr.Coord, Yank, "superseded", ""); err != nil {
		t.Fatal(err)
	}
	wantCode(t, e.svc.SetStatus(e.ctx, e.as("helper"), pr.Coord, Deprecate, "old", ""), CodeConflict)
	if err := e.svc.SetStatus(e.ctx, e.as("helper"), pr.Coord, Unyank, "", ""); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.SetStatus(e.ctx, e.as("heather"), pr.Coord, Deprecate, "use notes 2", "user.heather:notes"); err != nil {
		t.Fatal(err)
	}
	got, _ := e.svc.Get(e.ctx, e.as("heather"), pr.Coord, GetOptions{})
	if got.Status != "deprecated" || got.StatusReason != "use notes 2" {
		t.Fatalf("status %+v", got)
	}
	key := "AKIA" + "IOSFODNN7EXAMPLE"
	ie := wantCode(t, e.svc.SetStatus(e.ctx, e.as("heather"), pr.Coord, Yank, "leaked "+key, ""), CodeInvalid)
	if strings.Contains(ie.Error(), key) {
		t.Fatal("rejection echoes the secret")
	}
}

// An admin approves a scanner false positive; the marker matches only
// under the key that made it.
func TestScanAllow(t *testing.T) {
	e := newEnv(t, true)
	snap := e.create("heather", text("user.heather", "notes", "1.0.0-SNAPSHOT", "x"))
	fake := "AKIA" + "IOSFODNN7EXAMPLE"
	w := text("user.heather", "notes", "1.0.0-SNAPSHOT", "the docs' example key "+fake)
	_, err := e.svc.Update(e.ctx, e.as("heather"), snap.Coord, 1, w)
	ie := wantCode(t, err, CodeInvalid)
	if !hasRule(ie.Issues, "R3") || strings.Contains(ie.Error(), fake) {
		t.Fatalf("issues %v", ie.Issues)
	}
	wantCode(t, e.svc.AllowScan(e.ctx, e.as("helper"), snap.Coord, "body", "secret.prefix", fake), CodeNeedsUser)
	wantCode(t, e.svc.AllowScan(e.ctx, e.as("heather"), snap.Coord, "body", "secret.prefix", "harmless"), CodeInvalid)
	if err := e.svc.AllowScan(e.ctx, e.as("heather"), snap.Coord, "body", "secret.prefix", fake); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Update(e.ctx, e.as("heather"), snap.Coord, 1, w); err != nil {
		t.Fatalf("after approval: %v", err)
	}
	var stored int
	e.st.DB.QueryRow(`SELECT count(*) FROM scan_allow WHERE mac_key_id = 'k1' AND instr(span_mac, 'AKIA') = 0`).Scan(&stored)
	if stored != 1 {
		t.Fatal("marker not stored as a MAC with its key id")
	}

	// After a rotation that retires k1, the marker no longer matches.
	keys, _ := mac.NewKeyring("k2", bytes.Repeat([]byte("j"), 32))
	sd, _ := seed.Parse(istando.SeedFS)
	rotated := New(e.st, keys, sd.Envelope, seed.ReservedKinds)
	w.Body = []byte("the docs' example key " + fake + " again")
	_, err = rotated.Update(e.ctx, e.as("heather"), snap.Coord, 2, w)
	wantCode(t, err, CodeInvalid)
}

func TestTokens(t *testing.T) {
	e := newEnv(t, false)
	admin := e.as("heather")
	tok, err := e.svc.IssueToken(e.ctx, admin, "helper", TokenOptions{})
	if err != nil || !strings.HasPrefix(tok, "ist_") {
		t.Fatalf("issue: %q %v", tok, err)
	}
	p, err := e.svc.Authenticate(e.ctx, tok)
	if err != nil || p.Name != "helper" || p.User == nil || p.User.Name != "heather" {
		t.Fatalf("authenticate: %+v %v", p, err)
	}
	var stored int
	e.st.DB.QueryRow(`SELECT count(*) FROM token WHERE token_sha256 = ?`, tok).Scan(&stored)
	if stored != 0 {
		t.Fatal("token stored in plain text")
	}
	for _, bad := range []string{"", "ist_nope", tok + "x"} {
		if _, err := e.svc.Authenticate(e.ctx, bad); !errors.Is(err, ErrUnauthenticated) {
			t.Errorf("token %q: %v", bad, err)
		}
	}
	// Agents can't administer, even for an admin.
	_, err = e.svc.IssueToken(e.ctx, p, "helper", TokenOptions{})
	wantCode(t, err, CodeNeedsUser)
	_, err = e.svc.IssueToken(e.ctx, e.as("carol"), "carol", TokenOptions{})
	wantCode(t, err, CodeForbidden)

	past := time.Now().Add(-time.Hour)
	expired, _ := e.svc.IssueToken(e.ctx, admin, "carol", TokenOptions{Expires: &past})
	if _, err := e.svc.Authenticate(e.ctx, expired); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("expired token: %v", err)
	}
	if n, err := e.svc.RevokeTokens(e.ctx, admin, "helper"); err != nil || n != 1 {
		t.Fatalf("revoke: %d %v", n, err)
	}
	if _, err := e.svc.Authenticate(e.ctx, tok); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("revoked token: %v", err)
	}

	// Disabling a user disables their agents.
	tok2, _ := e.svc.IssueToken(e.ctx, admin, "carols-agent", TokenOptions{})
	e.st.DB.Exec(`UPDATE principal SET disabled_at = 'x' WHERE name = 'carol'`)
	if _, err := e.svc.Authenticate(e.ctx, tok2); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("agent of a disabled user: %v", err)
	}
	_, err = e.svc.InitAdmin(e.ctx, "second")
	wantCode(t, err, CodeConflict)
}

// Review follow-ups (milestone 3).

// An agent's supersedes edge is checked against the target artifact's
// fixed kind, whatever state its versions are in.
func TestAgentSupersedes(t *testing.T) {
	e := newEnv(t, true)
	e.create("heather", Write{GroupID: "user.heather", ArtifactID: "greet", Version: "1.0.0-SNAPSHOT", Kind: "prompt",
		Summary: "A greeting prompt.", Body: []byte("Say hello.")})
	for i, target := range []string{"user.heather:greet", "user.heather:not-yet"} {
		w := text("user.heather", fmt.Sprintf("n%d", i), "1.0.0-SNAPSHOT", "x")
		w.Related = []validate.Related{{Ref: target, Relation: "supersedes"}}
		_, err := e.svc.Create(e.ctx, e.as("helper"), w)
		wantCode(t, err, CodeForbidden)
	}
	// A person may.
	w := text("user.heather", "newer", "1.0.0-SNAPSHOT", "x")
	w.Related = []validate.Related{{Ref: "user.heather:greet", Relation: "supersedes"}}
	e.create("heather", w)
}

// R5 covers related items and a deprecation's replacement.
func TestAudienceRelatedAndReplacement(t *testing.T) {
	e := newEnv(t, true)
	personal := e.release("heather", "user.heather", "rec", "1.0.0", "x")
	w := text("finance", "readme", "1.0.0-SNAPSHOT", "x")
	w.Related = []validate.Related{{Ref: personal, Relation: "related-to"}}
	_, err := e.svc.Create(e.ctx, e.as("heather"), w)
	if ie := wantCode(t, err, CodeInvalid); !hasRule(ie.Issues, "R5") {
		t.Fatalf("issues %v", ie.Issues)
	}
	team := e.release("heather", "finance", "readme", "1.0.0", "x")
	ie := wantCode(t, e.svc.SetStatus(e.ctx, e.as("heather"), team, Deprecate, "moved", personal), CodeInvalid)
	if !hasRule(ie.Issues, "R5") {
		t.Fatalf("issues %v", ie.Issues)
	}
	e.create("heather", text("finance", "next", "1.0.0-SNAPSHOT", "x"))
	wantCode(t, e.svc.SetStatus(e.ctx, e.as("heather"), team, Deprecate, "moved", "finance:next:1.0.0-SNAPSHOT"), CodeInvalid)
	next := e.release("heather", "finance", "next2", "1.0.0", "x")
	if err := e.svc.SetStatus(e.ctx, e.as("heather"), team, Deprecate, "moved", next); err != nil {
		t.Fatal(err)
	}
}

// Narrowing limits every change an agent makes, not only writes.
func TestNarrowedAgentStatus(t *testing.T) {
	e := newEnv(t, true)
	rel := e.release("heather", "finance", "readme", "1.0.0", "x")
	wantCode(t, e.svc.SetStatus(e.ctx, e.as("notes-agent"), rel, Yank, "r", ""), CodeForbidden)
	if err := e.svc.SetStatus(e.ctx, e.as("helper"), rel, Yank, "r", ""); err != nil {
		t.Fatal(err)
	}
}

// Approving one scanner rule doesn't approve another at the same place.
func TestScanAllowPerRule(t *testing.T) {
	e := newEnv(t, true)
	w := Write{GroupID: "user.heather", ArtifactID: "conf", Version: "1.0.0-SNAPSHOT", Kind: "json", Summary: "Config.", Body: []byte(`{}`)}
	snap := e.create("heather", w)
	// The key and the whole value start at the same character but differ
	// in length, so both hits survive: one place, two rules.
	fake := "AKIA" + "IOSFODNN7EXAMPLE"
	value := fake + " (prod)"
	w.Body = []byte(`{"password":"` + value + `"}`)
	at := func(issues []validate.Issue, path, scanner string) bool {
		for _, i := range issues {
			if i.Path == path && i.Scanner == scanner {
				return true
			}
		}
		return false
	}
	_, err := e.svc.Update(e.ctx, e.as("heather"), snap.Coord, 1, w)
	ie := wantCode(t, err, CodeInvalid)
	if !at(ie.Issues, "body.password", "secret.prefix") || !at(ie.Issues, "body.password", "secret.assignment") {
		t.Fatalf("issues %v", ie.Issues)
	}
	if err := e.svc.AllowScan(e.ctx, e.as("heather"), snap.Coord, "body.password", "secret.prefix", fake); err != nil {
		t.Fatal(err)
	}
	_, err = e.svc.Update(e.ctx, e.as("heather"), snap.Coord, 1, w)
	ie = wantCode(t, err, CodeInvalid)
	if at(ie.Issues, "body.password", "secret.prefix") || !at(ie.Issues, "body.password", "secret.assignment") {
		t.Fatalf("issues %v", ie.Issues)
	}
	// Assignment hits come from the field name, and can be approved too.
	if err := e.svc.AllowScan(e.ctx, e.as("heather"), snap.Coord, "body.password", "secret.assignment", value); err != nil {
		t.Fatal(err)
	}
	// Both rules approved: the span is reported once, under its field, so
	// nothing is left and the write goes through.
	if _, err = e.svc.Update(e.ctx, e.as("heather"), snap.Coord, 1, w); err != nil {
		t.Fatalf("both hits approved: %v", err)
	}
}

// A deprecated kind still takes writes; deprecated means usable.
func TestDeprecatedKindStillWritable(t *testing.T) {
	e := newEnv(t, true)
	if err := e.svc.SetStatus(e.ctx, e.as("heather"), "registry.kind:text:1.0.0", Deprecate, "use markdown", ""); err != nil {
		t.Fatal(err)
	}
	snap := e.create("heather", text("user.heather", "a", "1.0.0-SNAPSHOT", "x"))
	if _, err := e.svc.Update(e.ctx, e.as("heather"), snap.Coord, 1, text("", "", "", "y")); err != nil {
		t.Fatal(err)
	}
}

// Un-yanking restores what the yank replaced.
func TestUnyankRestoresDeprecation(t *testing.T) {
	e := newEnv(t, true)
	rel := e.release("heather", "user.heather", "a", "1.0.0", "x")
	next := e.release("heather", "user.heather", "b", "1.0.0", "x")
	for _, step := range []struct{ op, reason, repl string }{
		{Deprecate, "use b", next}, {Yank, "broken", ""}, {Unyank, "", ""},
	} {
		if err := e.svc.SetStatus(e.ctx, e.as("heather"), rel, step.op, step.reason, step.repl); err != nil {
			t.Fatal(err)
		}
	}
	got, _ := e.svc.Get(e.ctx, e.as("heather"), rel, GetOptions{})
	if got.Status != "deprecated" || got.StatusReason != "use b" || got.ReplacedBy != next {
		t.Fatalf("after unyank: %+v", got)
	}
}

// A second yank is refused, so un-yank always restores what the first
// one replaced.
func TestYankTwice(t *testing.T) {
	e := newEnv(t, true)
	rel := e.release("heather", "user.heather", "a", "1.0.0", "x")
	if err := e.svc.SetStatus(e.ctx, e.as("heather"), rel, Yank, "broken", ""); err != nil {
		t.Fatal(err)
	}
	wantCode(t, e.svc.SetStatus(e.ctx, e.as("heather"), rel, Yank, "worse", ""), CodeConflict)
	err := e.svc.SetStatus(e.ctx, e.as("notes-agent"), e.release("heather", "finance", "b", "1.0.0", "x"), Yank, "r", "")
	if fe := wantCode(t, err, CodeForbidden); !strings.Contains(fe.Msg, "notes-agent's write grants don't cover finance") {
		t.Fatalf("message %q", fe.Msg)
	}
}

// A json SNAPSHOT written before its schema exists passes with a warning;
// once the schema appears, get re-checks it and reports the failure
// (late check, late schema).
func TestGetRechecksSnapshot(t *testing.T) {
	e := newEnv(t, true)
	late := e.create("heather", Write{GroupID: "user.heather", ArtifactID: "late-check", Version: "0.1.0-SNAPSHOT", Kind: "json",
		Summary: "Late.", Metadata: map[string]any{"schemaRef": "user.heather:late-schema:0.1.0-SNAPSHOT"},
		Body: []byte(`{"provider":"bloomberg"}`)})
	if !hasRule(late.Warnings, "R1") {
		t.Fatalf("write warnings: %v", late.Warnings)
	}
	e.create("heather", Write{GroupID: "user.heather", ArtifactID: "late-schema", Version: "0.1.0-SNAPSHOT", Kind: "schema",
		Summary: "Providers.", Metadata: map[string]any{"purpose": "config"},
		Body: []byte(`{"type":"object","properties":{"provider":{"enum":["massive","yfinance"]}}}`)})
	got, err := e.svc.Get(e.ctx, e.as("heather"), late.Coord, GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, i := range got.Problems {
		if i.Path == "body.provider" && i.Warning {
			found = true
		}
	}
	if !found {
		t.Fatalf("problems: %v", got.Problems)
	}
	// A clean SNAPSHOT has none.
	clean := e.create("heather", text("user.heather", "clean", "1.0.0-SNAPSHOT", "fine"))
	if got, _ := e.svc.Get(e.ctx, e.as("heather"), clean.Coord, GetOptions{}); len(got.Problems) != 0 {
		t.Fatalf("clean: %v", got.Problems)
	}
}

// resolve from a SNAPSHOT warns for each SNAPSHOT dependency.
func TestResolveWarnsOnSnapshotDeps(t *testing.T) {
	e := newEnv(t, true)
	e.create("heather", Write{GroupID: "user.heather", ArtifactID: "rec", Version: "0.1.0-SNAPSHOT", Kind: "schema",
		Summary: "Rec.", Metadata: map[string]any{"purpose": "config"}, Body: []byte(`{"type":"object"}`)})
	doc := e.create("heather", Write{GroupID: "user.heather", ArtifactID: "doc", Version: "0.1.0-SNAPSHOT", Kind: "json",
		Summary: "Doc.", Metadata: map[string]any{"schemaRef": "user.heather:rec:0.1.0-SNAPSHOT"}, Body: []byte(`{}`)})
	res, err := e.svc.Resolve(e.ctx, e.as("heather"), doc.Coord, ResolveOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "user.heather:rec:0.1.0-SNAPSHOT") || !strings.Contains(res.Warnings[0], "can still change") {
		t.Fatalf("warnings: %v", res.Warnings)
	}
}

// Search sees the whole body, and Reindex is idempotent.
func TestWholeBodySearch(t *testing.T) {
	e := newEnv(t, true)
	body := "providers:\n" + strings.Repeat("  - filler entry for padding\n", 100) + "  - IEX volume\n"
	out := e.create("heather", Write{GroupID: "user.heather", ArtifactID: "providers", Version: "1.0.0-SNAPSHOT", Kind: "yaml",
		Summary: "Providers.", Body: []byte(body)})
	if len(body) < 2500 {
		t.Fatal("body too short to test")
	}
	if got := e.search("heather", Query{Text: "IEX volume"}); strings.Join(got, " ") != out.Coord {
		t.Fatalf("search: %v", got)
	}
	// Simulate rows indexed by an older build, then reindex.
	if _, err := e.svc.st.DB.Exec(`UPDATE search_text SET fields = substr(fields, 1, 2048)`); err != nil {
		t.Fatal(err)
	}
	n, err := e.svc.Reindex(e.ctx)
	if err != nil || n == 0 {
		t.Fatalf("reindex: %d %v", n, err)
	}
	if n, err := e.svc.Reindex(e.ctx); err != nil || n != 0 {
		t.Fatalf("second reindex rewrote %d rows: %v", n, err)
	}
	if got := e.search("heather", Query{Text: "IEX"}); strings.Join(got, " ") != out.Coord {
		t.Fatalf("after reindex: %v", got)
	}
}

// An admin's everyday token carries no admin rights; the person and
// their own groups are unchanged.
func TestTokenWithoutAdmin(t *testing.T) {
	e := newEnv(t, true)
	tok, err := e.svc.IssueToken(e.ctx, e.as("heather"), "heather", TokenOptions{NoAdmin: true})
	if err != nil {
		t.Fatal(err)
	}
	p, err := e.svc.Authenticate(e.ctx, tok)
	if err != nil || p.Name != "heather" || p.Admin {
		t.Fatalf("authenticate: %+v %v", p, err)
	}
	_, err = e.svc.IssueToken(e.ctx, p, "carol", TokenOptions{})
	wantCode(t, err, CodeForbidden)
	if err == nil || !strings.Contains(err.Error(), "istando -admin") {
		t.Fatalf("message should point at the admin token: %v", err)
	}
	if _, err := e.svc.Create(e.ctx, p, text("user.heather", "everyday", "0.1.0-SNAPSHOT", "mine")); err != nil {
		t.Fatalf("own group: %v", err)
	}
	// Her full token still administers.
	full, _ := e.svc.IssueToken(e.ctx, e.as("heather"), "heather", TokenOptions{})
	if p, err := e.svc.Authenticate(e.ctx, full); err != nil || !p.Admin {
		t.Fatalf("full token: %+v %v", p, err)
	}
}
