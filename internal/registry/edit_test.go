package registry

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func (e *env) tags(who, coord string) []string {
	e.t.Helper()
	got, err := e.svc.Get(e.ctx, e.as(who), coord, GetOptions{})
	if err != nil {
		e.t.Fatalf("get %s: %v", coord, err)
	}
	return got.Tags
}

func TestTag(t *testing.T) {
	e := newEnv(t, true)
	rel := e.release("heather", "user.heather", "notes", "1.0.0", "notes")

	// Tags aren't content: an agent tags a release of a kind it may
	// request promotion of, and the tag steers search at once.
	if err := e.svc.Tag(e.ctx, e.as("helper"), rel, []string{"Stable", "stable"}); err != nil {
		t.Fatal(err)
	}
	if got := e.tags("heather", rel); !slices.Equal(got, []string{"stable"}) {
		t.Fatalf("tags after tag: %v", got)
	}
	if got := e.search("heather", Query{TagsAll: []string{"stable"}}); !slices.Equal(got, []string{rel}) {
		t.Fatalf("search stable: %v", got)
	}
	if err := e.svc.Untag(e.ctx, e.as("helper"), rel, []string{"stable"}); err != nil {
		t.Fatal(err)
	}
	if got := e.tags("heather", rel); len(got) != 0 {
		t.Fatalf("tags after untag: %v", got)
	}

	// On a release of a kind agents execute, an agent is refused; its
	// user isn't, and a SNAPSHOT of that kind is the agent's to tag.
	e.put("heather", model("1.0.0"))
	e.put("heather", service("1.0.0"))
	bot := e.put("heather", agent("bot", "1.0.0", "user.heather:llm:1.0.0"))
	if err := wantCode(t, e.svc.Tag(e.ctx, e.as("helper"), bot, []string{"stable"}), CodeForbidden); !strings.Contains(err.Msg, "R6") {
		t.Fatalf("agent tags an agent release: %v", err)
	}
	if err := e.svc.Tag(e.ctx, e.as("heather"), bot, []string{"stable"}); err != nil {
		t.Fatal(err)
	}
	snap := e.create("helper", agent("bot", "1.1.0", "user.heather:llm:1.0.0"))
	if err := e.svc.Tag(e.ctx, e.as("helper"), snap.Coord, []string{"draft"}); err != nil {
		t.Fatal(err)
	}

	wantCode(t, e.svc.Tag(e.ctx, e.as("carol"), rel, []string{"x"}), CodeNotFound)
	wantCode(t, e.svc.Tag(e.ctx, e.as("heather"), rel, []string{"no spaces"}), CodeInvalid)
	wantCode(t, e.svc.Tag(e.ctx, e.as("heather"), rel, nil), CodeInvalid)
	wantCode(t, e.svc.Tag(e.ctx, e.as("heather"), "user.heather:notes:1.0.0-SNAPSHOT", []string{"x"}), CodeConflict)
	wantCode(t, e.svc.Tag(e.ctx, e.as("notes-agent"), bot, []string{"x"}), CodeForbidden)

	many := make([]string, 33)
	for i := range many {
		many[i] = fmt.Sprintf("t%d", i)
	}
	wantCode(t, e.svc.Tag(e.ctx, e.as("heather"), rel, many), CodeInvalid)
	if got := e.tags("heather", rel); len(got) != 0 {
		t.Fatalf("a refused tag left tags behind: %v", got)
	}
}

func TestRelate(t *testing.T) {
	e := newEnv(t, true)
	a := e.release("heather", "user.heather", "a", "1.0.0", "a")
	b := e.release("heather", "user.heather", "b", "1.0.0", "b")
	helper := e.as("helper")

	if err := e.svc.Relate(e.ctx, helper, "user.heather:a", "related-to", b); err != nil {
		t.Fatal(err)
	}
	got, err := e.svc.Get(e.ctx, helper, a, GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Neighbors) != 1 || got.Neighbors[0].Origin != "manual" || got.Neighbors[0].Coord != b {
		t.Fatalf("neighbors after relate: %+v", got.Neighbors)
	}
	wantCode(t, e.svc.Relate(e.ctx, helper, "user.heather:a", "related-to", b), CodeConflict)
	if err := e.svc.Unrelate(e.ctx, helper, "user.heather:a", "related-to", b); err != nil {
		t.Fatal(err)
	}
	wantCode(t, e.svc.Unrelate(e.ctx, helper, "user.heather:a", "related-to", b), CodeNotFound)
	if err := e.svc.Relate(e.ctx, helper, "user.heather:a", "related-to", b); err != nil {
		t.Fatalf("relate again after unrelate: %v", err)
	}

	// The object sees the edge too, pinned or floating.
	if err := e.svc.Relate(e.ctx, helper, "user.heather:c", "related-to", b); err == nil {
		t.Fatal("relate from a missing artifact")
	}
	e.release("heather", "user.heather", "c", "1.0.0", "c")
	if err := e.svc.Relate(e.ctx, helper, "user.heather:c", "related-to", "user.heather:b:1.x"); err != nil {
		t.Fatal(err)
	}
	if got, err = e.svc.Get(e.ctx, helper, b, GetOptions{}); err != nil {
		t.Fatal(err)
	}
	var in []string
	for _, n := range got.Neighbors {
		if n.Direction == "in" {
			in = append(in, n.Coord)
		}
	}
	if !slices.Equal(in, []string{a, "user.heather:c:1.0.0"}) {
		t.Fatalf("incoming on b: %v", got.Neighbors)
	}

	wantCode(t, e.svc.Relate(e.ctx, helper, a, "related-to", b), CodeInvalid)
	wantCode(t, e.svc.Relate(e.ctx, helper, "user.heather:a", "related-to", a), CodeInvalid)
	wantCode(t, e.svc.Relate(e.ctx, helper, "user.heather:a", "uses", b), CodeInvalid)
	if err := wantCode(t, e.svc.Relate(e.ctx, helper, "user.heather:a", "related-to", "user.heather:nope:1.0.0"), CodeInvalid); !hasRule(err.Issues, "R1") {
		t.Fatalf("missing target: %v", err)
	}
	wantCode(t, e.svc.Relate(e.ctx, e.as("carol"), "user.heather:a", "related-to", b), CodeNotFound)
	wantCode(t, e.svc.Relate(e.ctx, e.as("notes-agent"), "user.heather:a", "related-to", b), CodeForbidden)

	// R5: a team entry can't point at a personal one.
	e.release("heather", "finance", "fx", "1.0.0", "fx")
	if err := wantCode(t, e.svc.Relate(e.ctx, e.as("heather"), "finance:fx", "related-to", a), CodeInvalid); !hasRule(err.Issues, "R5") {
		t.Fatalf("team to personal: %v", err)
	}

	// supersedes onto a kind agents execute is a person's call.
	e.put("heather", model("1.0.0"))
	e.put("heather", service("1.0.0"))
	bot := e.put("heather", agent("bot", "1.0.0", "user.heather:llm:1.0.0"))
	e.put("heather", agent("bot2", "1.0.0", "user.heather:llm:1.0.0"))
	wantCode(t, e.svc.Relate(e.ctx, helper, "user.heather:bot2", "supersedes", bot), CodeForbidden)
	if err := e.svc.Relate(e.ctx, e.as("heather"), "user.heather:bot2", "supersedes", bot); err != nil {
		t.Fatal(err)
	}
	wantCode(t, e.svc.Unrelate(e.ctx, helper, "user.heather:bot2", "supersedes", bot), CodeForbidden)
	if err := e.svc.Relate(e.ctx, helper, "user.heather:b", "supersedes", a); err != nil {
		t.Fatalf("agent supersedes between texts: %v", err)
	}

	// supersedes needs what deprecating its object needs: a finance member
	// can't supersede a prompt only maintainers may deprecate.
	greet := e.put("heather", Write{GroupID: "finance", ArtifactID: "greet", Version: "1.0.0-SNAPSHOT", Kind: "prompt",
		Summary: "A greeting prompt.", Body: []byte("Say hello.")})
	e.create("carol", text("finance", "mine", "1.0.0-SNAPSHOT", "mine"))
	wantCode(t, e.svc.SetStatus(e.ctx, e.as("carol"), greet, Deprecate, "old", ""), CodeForbidden)
	wantCode(t, e.svc.Relate(e.ctx, e.as("carol"), "finance:mine", "supersedes", greet), CodeForbidden)
	if err := e.svc.Relate(e.ctx, e.as("carol"), "finance:mine", "related-to", greet); err != nil {
		t.Fatalf("related-to describes the subject only: %v", err)
	}
}

func TestListKinds(t *testing.T) {
	e := newEnv(t, false)
	got, err := e.svc.ListKinds(e.ctx, e.as("helper"))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("before bootstrap: %+v", got)
	}
	e = newEnv(t, true)
	if got, err = e.svc.ListKinds(e.ctx, e.as("helper")); err != nil {
		t.Fatal(err)
	}
	byName := map[string]KindInfo{}
	for _, k := range got {
		byName[k.Name] = k
	}
	if k := byName["text"]; !k.AgentsMayPromote || k.Coord != "registry.kind:text:1.0.0" || !slices.Equal(k.ContentTypes, []string{"text/plain"}) {
		t.Fatalf("text: %+v", k)
	}
	if k := byName["agent"]; k.AgentsMayPromote || k.MinRole != "maintainer" || k.Summary == "" {
		t.Fatalf("agent: %+v", k)
	}
}

// A person's bound promote covers the SNAPSHOT's tags: an agent's tag
// change after they read it is a new revision, so the stale bound fails.
func TestTagBumpsRevision(t *testing.T) {
	e := newEnv(t, true)
	e.put("heather", model("1.0.0"))
	e.put("heather", service("1.0.0"))
	snap := e.create("helper", agent("bot", "1.0.0", "user.heather:llm:1.0.0"))
	if err := e.svc.Tag(e.ctx, e.as("helper"), snap.Coord, []string{"stable"}); err != nil {
		t.Fatal(err)
	}
	_, err := e.svc.Promote(e.ctx, e.as("heather"), snap.Coord, Bound{Rev: snap.Rev, MAC: snap.MAC})
	wantCode(t, err, CodeConflict)
	got, err := e.svc.Get(e.ctx, e.as("heather"), snap.Coord, GetOptions{})
	if err != nil || got.Rev != snap.Rev+1 || got.MAC != snap.MAC || !slices.Equal(got.Tags, []string{"stable"}) {
		t.Fatalf("after tag: %v %+v", err, got)
	}
	e.put("heather", Write{GroupID: "user.heather", ArtifactID: "notes", Version: "1.0.0-SNAPSHOT", Kind: "text", Summary: "x", Body: []byte("x")})
	n := e.create("helper", text("user.heather", "notes2", "1.0.0-SNAPSHOT", "x"))
	e.svc.Tag(e.ctx, e.as("helper"), n.Coord, []string{"draft"})
	_, err = e.svc.Promote(e.ctx, e.as("helper"), n.Coord, Bound{})
	if ne := wantCode(t, err, CodeNeedsUser); ne.NeedsUser.Rev != n.Rev+1 || !slices.Equal(ne.NeedsUser.Tags, []string{"draft"}) {
		t.Fatalf("needs user: %+v", ne.NeedsUser)
	}
}
