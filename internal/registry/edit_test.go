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

	if err := e.svc.Relate(e.ctx, helper, a, "related-to", b); err != nil {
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
	wantCode(t, e.svc.Unrelate(e.ctx, helper, a, "related-to", b), CodeNotFound)
	if err := e.svc.Relate(e.ctx, helper, a, "related-to", b); err != nil {
		t.Fatalf("relate again after unrelate: %v", err)
	}

	wantCode(t, e.svc.Relate(e.ctx, helper, a, "uses", b), CodeInvalid)
	if err := wantCode(t, e.svc.Relate(e.ctx, helper, a, "related-to", "user.heather:nope:1.0.0"), CodeInvalid); !hasRule(err.Issues, "R1") {
		t.Fatalf("missing target: %v", err)
	}
	wantCode(t, e.svc.Relate(e.ctx, e.as("carol"), a, "related-to", b), CodeNotFound)
	wantCode(t, e.svc.Relate(e.ctx, e.as("notes-agent"), a, "related-to", b), CodeForbidden)

	// R5: a team entry can't point at a personal one.
	fin := e.release("heather", "finance", "fx", "1.0.0", "fx")
	if err := wantCode(t, e.svc.Relate(e.ctx, e.as("heather"), fin, "related-to", a), CodeInvalid); !hasRule(err.Issues, "R5") {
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
	if err := e.svc.Relate(e.ctx, helper, b, "supersedes", a); err != nil {
		t.Fatalf("agent supersedes between texts: %v", err)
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
