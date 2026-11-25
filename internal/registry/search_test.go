package registry

import (
	"strings"
	"testing"
)

// release creates and promotes a text entry as a person.
func (e *env) release(who, group, art, ver, body string, tags ...string) string {
	e.t.Helper()
	w := text(group, art, ver+"-SNAPSHOT", body)
	w.Tags = tags
	snap := e.create(who, w)
	pr, err := e.svc.Promote(e.ctx, e.as(who), snap.Coord, Bound{Rev: snap.Rev, MAC: snap.MAC})
	if err != nil {
		e.t.Fatalf("promote %s: %v", snap.Coord, err)
	}
	return pr.Coord
}

func (e *env) search(who string, q Query) []string {
	e.t.Helper()
	res, err := e.svc.Search(e.ctx, e.as(who), q)
	if err != nil {
		e.t.Fatalf("search %+v: %v", q, err)
	}
	var out []string
	for _, h := range res.Hits {
		out = append(out, h.Coord)
	}
	return out
}

func searchEnv(t *testing.T) *env {
	e := newEnv(t, true)
	e.release("heather", "user.heather", "alpha", "1.0.0", "first alpha", "source:yahoo", "stable")
	e.release("heather", "user.heather", "alpha", "1.1.0", "second alpha", "source:yahoo")
	e.create("heather", text("user.heather", "alpha", "1.2.0-SNAPSHOT", "draft alpha"))
	e.release("heather", "user.heather", "beta", "1.20.0", "beta notes")
	e.release("heather", "user.heather", "old", "1.0.0", "old notes", "experimental")
	e.release("carol", "finance", "gamma", "2.0.0", "quarterly earnings summary")
	e.release("carol", "user.carol", "secret", "1.0.0", "carol's private quarterly earnings")
	return e
}

func TestSearch(t *testing.T) {
	e := searchEnv(t)
	tests := []struct {
		name string
		q    Query
		want string
	}{
		// Each artifact's newest release, plus its newest SNAPSHOT when newer.
		{"subtree and kind", Query{GroupID: "user.heather", Kind: []string{"text"}},
			"user.heather:alpha:1.2.0-SNAPSHOT user.heather:alpha:1.1.0 user.heather:beta:1.20.0 user.heather:old:1.0.0"},
		{"all", Query{GroupID: "user.heather", Kind: []string{"text"}, All: true},
			"user.heather:alpha:1.2.0-SNAPSHOT user.heather:alpha:1.1.0 user.heather:alpha:1.0.0 user.heather:beta:1.20.0 user.heather:old:1.0.0"},
		{"1.2.x is not 1.20.0", Query{GroupID: "user.heather", Version: "1.2.x"}, "user.heather:alpha:1.2.0-SNAPSHOT"},
		{"1.1.x", Query{GroupID: "user.heather", Version: "1.1.x"}, "user.heather:alpha:1.1.0"},
		{"1.x", Query{ArtifactID: "beta", Version: "1.x"}, "user.heather:beta:1.20.0"},
		{"exact snapshot", Query{ArtifactID: "alpha", Version: "1.2.0-SNAPSHOT"}, "user.heather:alpha:1.2.0-SNAPSHOT"},
		{"glob", Query{ArtifactID: "al*"}, "user.heather:alpha:1.2.0-SNAPSHOT user.heather:alpha:1.1.0"},
		{"latest", Query{ArtifactID: "al*", Latest: true}, "user.heather:alpha:1.2.0-SNAPSHOT"},
		{"team group", Query{GroupID: "finance.*"}, "finance:gamma:2.0.0"},
		{"audience", Query{Audience: []string{"team"}}, "finance:gamma:2.0.0"},
		{"invisible is absent", Query{GroupID: "user.carol"}, ""},
		{"text", Query{Text: "quarterly earnings"}, "finance:gamma:2.0.0"},
		{"text is not syntax", Query{Text: `earnings" OR (secret`}, ""},
		{"text in summary and coordinate", Query{Text: "beta", Kind: []string{"text"}}, "user.heather:beta:1.20.0"},
		// Tags apply to the newest active release by default.
		{"tag only on an older release", Query{TagsAll: []string{"stable"}}, ""},
		{"latestMatching", Query{TagsAll: []string{"stable"}, LatestMatching: true}, "user.heather:alpha:1.0.0"},
		{"namespace wildcard", Query{TagsAny: []string{"SOURCE:*"}, Latest: true}, "user.heather:alpha:1.1.0"},
		{"tagsNone", Query{GroupID: "user.heather", TagsNone: []string{"experimental", "source:*"}}, "user.heather:alpha:1.2.0-SNAPSHOT user.heather:beta:1.20.0"},
		// The SNAPSHOT is alpha's newest version; it has no tags.
		// The SNAPSHOT lacks the tag; the release beside it has it.
		{"tags on the current release", Query{TagsAny: []string{"source:yahoo"}}, "user.heather:alpha:1.1.0"},
		{"tags, all", Query{TagsAny: []string{"source:yahoo"}, All: true}, "user.heather:alpha:1.1.0 user.heather:alpha:1.0.0"},
		{"tagsNone", Query{ArtifactID: "alpha", TagsNone: []string{"stable"}}, "user.heather:alpha:1.2.0-SNAPSHOT user.heather:alpha:1.1.0"},
		{"system entries", Query{GroupID: "registry.kind", ArtifactID: "text"}, "registry.kind:text:1.0.0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := strings.Join(e.search("heather", tt.q), " "); got != tt.want {
				t.Fatalf("got  %q\nwant %q", got, tt.want)
			}
		})
	}
	// Carol sees her own entry, and the team's.
	if got := strings.Join(e.search("carol", Query{Text: "quarterly earnings"}), " "); got != "finance:gamma:2.0.0 user.carol:secret:1.0.0" &&
		got != "user.carol:secret:1.0.0 finance:gamma:2.0.0" {
		t.Fatalf("carol: %q", got)
	}
}

func TestSearchStatus(t *testing.T) {
	e := searchEnv(t)
	if err := e.svc.SetStatus(e.ctx, e.as("heather"), "user.heather:alpha:1.1.0", Yank, "broken", ""); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		q    Query
		want string
	}{
		{Query{ArtifactID: "alpha"}, "user.heather:alpha:1.2.0-SNAPSHOT user.heather:alpha:1.0.0"},
		{Query{ArtifactID: "alpha", Status: "yanked"}, "user.heather:alpha:1.1.0"},
		{Query{ArtifactID: "alpha", Status: "any"}, "user.heather:alpha:1.2.0-SNAPSHOT user.heather:alpha:1.1.0"},
		{Query{ArtifactID: "alpha", Status: "any", All: true}, "user.heather:alpha:1.2.0-SNAPSHOT user.heather:alpha:1.1.0 user.heather:alpha:1.0.0"},
		// all leaves out what was yanked.
		{Query{ArtifactID: "alpha", All: true}, "user.heather:alpha:1.2.0-SNAPSHOT user.heather:alpha:1.0.0"},
		// An exact lookup returns it anyway.
		{Query{ArtifactID: "alpha", Version: "1.1.0"}, "user.heather:alpha:1.1.0"},
		// The newest active release is now 1.0.0, which is tagged stable.
		{Query{TagsAll: []string{"stable"}}, "user.heather:alpha:1.0.0"},
	} {
		if got := strings.Join(e.search("heather", tt.q), " "); got != tt.want {
			t.Errorf("%+v: got %q, want %q", tt.q, got, tt.want)
		}
	}
	res, _ := e.svc.Search(e.ctx, e.as("heather"), Query{ArtifactID: "alpha", Version: "1.1.0"})
	if h := res.Hits[0]; h.Status != "yanked" || h.Author != "heather" || h.Promoter != "heather" || h.ReleasedAt == "" || h.Audience != "personal" {
		t.Fatalf("hit %+v", h)
	}
}

func TestSearchPaging(t *testing.T) {
	e := searchEnv(t)
	q := Query{GroupID: "user.heather", Limit: 2}
	var all []string
	for page := 0; page < 5; page++ {
		res, err := e.svc.Search(e.ctx, e.as("heather"), q)
		if err != nil {
			t.Fatal(err)
		}
		for _, h := range res.Hits {
			all = append(all, h.Coord)
		}
		if res.Next == "" {
			break
		}
		q.Cursor = res.Next
	}
	if want := strings.Join(e.search("heather", Query{GroupID: "user.heather"}), " "); strings.Join(all, " ") != want {
		t.Fatalf("pages %v, want %s", all, want)
	}
	for _, bad := range []Query{{Version: "1.2"}, {Version: "1.x.3"}, {GroupID: "Bad"}, {ArtifactID: "a?"}, {Limit: 501},
		{Cursor: "nope"}, {Status: "gone"}, {Kind: []string{"nokind"}}} {
		if _, err := e.svc.Search(e.ctx, e.as("heather"), bad); err == nil {
			t.Errorf("%+v accepted", bad)
		}
	}
}

// Related counts only edges whose other end the caller can see.
func TestSearchRelated(t *testing.T) {
	e := newEnv(t, true)
	schema := e.create("heather", Write{GroupID: "user.heather", ArtifactID: "rec", Version: "1.0.0-SNAPSHOT", Kind: "schema",
		Summary: "A record.", Body: []byte(`{"type":"object"}`)})
	e.create("heather", Write{GroupID: "user.heather", ArtifactID: "rows", Version: "1.0.0-SNAPSHOT", Kind: "csv", Summary: "Rows.",
		Metadata: map[string]any{"rowSchemaRef": schema.Coord}, Body: []byte("a\n1\n")})
	res, err := e.svc.Search(e.ctx, e.as("heather"), Query{GroupID: "user.heather"})
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range res.Hits {
		if h.Related != 1 {
			t.Errorf("%s related %d, want 1", h.Coord, h.Related)
		}
	}
}

// Review follow-ups (milestone 4).

// By default the tags decide on each artifact's newest matching release,
// and only that release is returned.
func TestSearchTagsNeverSurfaceOldVersions(t *testing.T) {
	e := newEnv(t, true)
	e.release("heather", "user.heather", "lib", "1.0.0", "x")
	e.release("heather", "user.heather", "lib", "1.1.0", "x")
	e.release("heather", "user.heather", "lib", "2.0.0", "x", "stable")
	for _, tt := range []struct {
		q    Query
		want string
	}{
		{Query{TagsAll: []string{"stable"}}, "user.heather:lib:2.0.0"},
		{Query{TagsAll: []string{"stable"}, Version: "1.x"}, ""},
		{Query{GroupID: "user.heather", TagsNone: []string{"stable"}, Version: "1.x"}, "user.heather:lib:1.1.0"},
	} {
		if got := strings.Join(e.search("heather", tt.q), " "); got != tt.want {
			t.Errorf("%+v: got %q, want %q", tt.q, got, tt.want)
		}
	}
	// The status filter applies to the release that decides.
	if err := e.svc.SetStatus(e.ctx, e.as("heather"), "user.heather:lib:2.0.0", Deprecate, "old", ""); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(e.search("heather", Query{TagsAll: []string{"stable"}, Status: "deprecated"}), " "); got != "user.heather:lib:2.0.0" {
		t.Fatalf("deprecated with tags: %q", got)
	}
}

func TestSearchCursorBoundToQuery(t *testing.T) {
	e := searchEnv(t)
	res, err := e.svc.Search(e.ctx, e.as("heather"), Query{GroupID: "user.heather", Limit: 1})
	if err != nil || res.Next == "" {
		t.Fatalf("%+v %v", res, err)
	}
	_, err = e.svc.Search(e.ctx, e.as("heather"), Query{GroupID: "finance", Limit: 1, Cursor: res.Next})
	wantCode(t, err, CodeInvalid)
}

// A promoted SNAPSHOT's edges aren't counted beside its release's.
func TestSearchRelatedAfterPromotion(t *testing.T) {
	e := newEnv(t, true)
	schema := e.create("heather", Write{GroupID: "user.heather", ArtifactID: "s", Version: "1.0.0-SNAPSHOT", Kind: "schema",
		Summary: "A record.", Body: []byte(`{"type":"object"}`)})
	if _, err := e.svc.Promote(e.ctx, e.as("heather"), schema.Coord, Bound{Rev: 1, MAC: schema.MAC}); err != nil {
		t.Fatal(err)
	}
	rows := e.create("heather", Write{GroupID: "user.heather", ArtifactID: "rows", Version: "1.0.0-SNAPSHOT", Kind: "csv", Summary: "Rows.",
		Metadata: map[string]any{"rowSchemaRef": "user.heather:s:1.0.0"}, Body: []byte("a\n1\n")})
	if _, err := e.svc.Promote(e.ctx, e.as("heather"), rows.Coord, Bound{Rev: 1, MAC: rows.MAC}); err != nil {
		t.Fatal(err)
	}
	res, err := e.svc.Search(e.ctx, e.as("heather"), Query{ArtifactID: "s", Version: "1.0.0"})
	if err != nil || len(res.Hits) != 1 || res.Hits[0].Related != 1 {
		t.Fatalf("%+v %v", res, err)
	}
}

// Before anything is promoted, tag search finds the tagged SNAPSHOTs (it
// used to return nothing).
func TestSearchTagsOnSnapshots(t *testing.T) {
	e := searchEnv(t)
	w := text("user.heather", "draft", "0.1.0-SNAPSHOT", "unreleased")
	w.Tags = []string{"finance"}
	e.create("heather", w)
	if got := strings.Join(e.search("heather", Query{TagsAny: []string{"finance"}}), " "); got != "user.heather:draft:0.1.0-SNAPSHOT" {
		t.Fatalf("got %q", got)
	}
}

// get on g:a with only SNAPSHOTs says why it found nothing.
func TestGetOnlySnapshots(t *testing.T) {
	e := searchEnv(t)
	e.create("heather", text("user.heather", "draft", "0.1.0-SNAPSHOT", "unreleased"))
	_, err := e.svc.Get(e.ctx, e.as("heather"), "user.heather:draft", GetOptions{})
	if got := wantCode(t, err, CodeNotFound); !strings.Contains(got.Msg, "no usable release yet") || !strings.Contains(got.Msg, "user.heather:draft:0.1.0-SNAPSHOT") {
		t.Fatalf("msg: %s", got.Msg)
	}
	// Someone who can't see the group learns nothing.
	_, err = e.svc.Get(e.ctx, e.as("carol"), "user.heather:draft", GetOptions{})
	if got := wantCode(t, err, CodeNotFound); strings.Contains(got.Msg, "SNAPSHOT") {
		t.Fatalf("leaked to carol: %s", got.Msg)
	}
	_, err = e.svc.Get(e.ctx, e.as("heather"), "user.heather:nothing", GetOptions{})
	if got := wantCode(t, err, CodeNotFound); got.Msg != "user.heather:nothing not found" {
		t.Fatalf("msg: %s", got.Msg)
	}
}

// By default each artifact gives its newest release, plus its newest
// SNAPSHOT only when that is newer; all gives everything not yanked.
func TestSearchCurrentVersions(t *testing.T) {
	e := newEnv(t, true)
	e.create("heather", text("user.heather", "old-draft", "0.1.0-SNAPSHOT", "early idea"))
	e.release("heather", "user.heather", "old-draft", "1.0.0", "shipped idea")
	e.release("heather", "user.heather", "next", "1.0.0", "first")
	e.create("heather", text("user.heather", "next", "1.1.0-SNAPSHOT", "second, with backport notes"))
	e.create("heather", text("user.heather", "next", "1.2.0-SNAPSHOT", "third"))
	e.release("heather", "user.heather", "dep", "1.0.0", "one")
	e.release("heather", "user.heather", "dep", "2.0.0", "two")
	if err := e.svc.SetStatus(e.ctx, e.as("heather"), "user.heather:dep:1.0.0", Deprecate, "use 2", ""); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name string
		q    Query
		want string
	}{
		{"release newer than the SNAPSHOT", Query{ArtifactID: "old-draft"}, "user.heather:old-draft:1.0.0"},
		{"SNAPSHOT newer than the release", Query{ArtifactID: "next"}, "user.heather:next:1.2.0-SNAPSHOT user.heather:next:1.0.0"},
		{"all", Query{ArtifactID: "next", All: true}, "user.heather:next:1.2.0-SNAPSHOT user.heather:next:1.1.0-SNAPSHOT user.heather:next:1.0.0"},
		{"all, old SNAPSHOT under a release", Query{ArtifactID: "old-draft", All: true}, "user.heather:old-draft:1.0.0 user.heather:old-draft:0.1.0-SNAPSHOT"},
		{"all includes deprecated", Query{ArtifactID: "dep", All: true}, "user.heather:dep:2.0.0 user.heather:dep:1.0.0"},
		// Text that only a superseded version has is not current.
		{"text on an old version", Query{Text: "backport"}, ""},
		{"text on an old version, all", Query{Text: "backport", All: true}, "user.heather:next:1.1.0-SNAPSHOT"},
	} {
		if got := strings.Join(e.search("heather", tt.q), " "); got != tt.want {
			t.Errorf("%s: got %q, want %q", tt.name, got, tt.want)
		}
	}
}
