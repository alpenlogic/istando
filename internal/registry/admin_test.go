package registry

import (
	"slices"
	"strings"
	"testing"

	"istando.dev/internal/validate"
)

func TestTeams(t *testing.T) {
	e := newEnv(t, true)
	heather := e.as("heather")
	if err := e.svc.CreatePrincipal(e.ctx, heather, NewPrincipal{Name: "dan", Type: User}); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.CreateTeam(e.ctx, heather, "ops"); err != nil {
		t.Fatal(err)
	}
	wantCode(t, e.svc.CreateTeam(e.ctx, heather, "ops"), CodeConflict)
	wantCode(t, e.svc.CreateTeam(e.ctx, heather, "Ops"), CodeInvalid)
	wantCode(t, e.svc.CreateTeam(e.ctx, e.as("helper"), "x"), CodeNeedsUser)
	wantCode(t, e.svc.CreateTeam(e.ctx, e.as("carol"), "x"), CodeForbidden)

	if err := e.svc.SetMember(e.ctx, heather, "ops", "carol", "maintainer"); err != nil {
		t.Fatal(err)
	}
	// The team's maintainer manages members, in person.
	if err := e.svc.SetMember(e.ctx, e.as("carol"), "ops", "dan", "member"); err != nil {
		t.Fatal(err)
	}
	wantCode(t, e.svc.SetMember(e.ctx, e.as("carols-agent"), "ops", "dan", "maintainer"), CodeNeedsUser)
	wantCode(t, e.svc.SetMember(e.ctx, e.as("dan"), "ops", "dan", "maintainer"), CodeForbidden)
	wantCode(t, e.svc.SetMember(e.ctx, heather, "ops", "helper", "member"), CodeInvalid)
	wantCode(t, e.svc.SetMember(e.ctx, heather, "ops", "dan", "owner"), CodeInvalid)
	wantCode(t, e.svc.RemoveMember(e.ctx, heather, "ops", "carol"), CodeConflict)
	if err := e.svc.RemoveMember(e.ctx, e.as("carol"), "ops", "dan"); err != nil {
		t.Fatal(err)
	}
	wantCode(t, e.svc.RemoveMember(e.ctx, heather, "ops", "dan"), CodeNotFound)
}

func TestReassignGroup(t *testing.T) {
	e := newEnv(t, true)
	heather := e.as("heather")
	if err := e.svc.AssignGroup(e.ctx, heather, "research", GroupOwner{User: "carol"}); err != nil {
		t.Fatal(err)
	}
	wantCode(t, e.svc.AssignGroup(e.ctx, heather, "research", GroupOwner{Team: "finance"}), CodeConflict)
	wantCode(t, e.svc.AssignGroup(e.ctx, heather, "user.carol.x", GroupOwner{User: "carol"}), CodeInvalid)
	wantCode(t, e.svc.AssignGroup(e.ctx, heather, "registry.x", GroupOwner{User: "carol"}), CodeInvalid)
	wantCode(t, e.svc.AssignGroup(e.ctx, heather, "lab", GroupOwner{User: "carol", Team: "finance"}), CodeInvalid)
	wantCode(t, e.svc.AssignGroup(e.ctx, e.as("helper"), "lab", GroupOwner{User: "carol"}), CodeNeedsUser)

	// research is carol's, so it may reference her personal entries.
	note := e.release("carol", "user.carol", "note", "1.0.0", "carol's note")
	x := e.release("carol", "research", "x", "1.0.0", "x")
	w := text("research", "y", "1.0.0-SNAPSHOT", "y")
	w.Related = []validate.Related{{Ref: note, Relation: "related-to"}}
	e.create("carol", w)

	dry, err := e.svc.ReassignGroup(e.ctx, heather, "research", GroupOwner{Team: "finance"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if dry.Applied || dry.From != "user carol" || dry.To != "team finance" || !slices.Contains(dry.Affected, x) || len(dry.Breaks) != 1 ||
		!strings.Contains(dry.Breaks[0].Msg, "research:y:1.0.0-SNAPSHOT") || !strings.Contains(dry.Breaks[0].Msg, note) {
		t.Fatalf("dry run: %+v", dry)
	}
	wantCode(t, func() error { _, err := e.svc.Get(e.ctx, heather, x, GetOptions{}); return err }(), CodeNotFound)

	_, err = e.svc.ReassignGroup(e.ctx, heather, "research", GroupOwner{Team: "finance"}, "stale")
	wantCode(t, err, CodeConflict)
	done, err := e.svc.ReassignGroup(e.ctx, heather, "research", GroupOwner{Team: "finance"}, dry.Digest)
	if err != nil || !done.Applied || len(done.Breaks) != 1 {
		t.Fatalf("confirm: %v %+v", err, done)
	}
	if _, err := e.svc.Get(e.ctx, heather, x, GetOptions{}); err != nil {
		t.Fatalf("finance's maintainer sees research now: %v", err)
	}
	wantCode(t, func() error {
		_, err := e.svc.ReassignGroup(e.ctx, heather, "lab", GroupOwner{User: "carol"}, "")
		return err
	}(), CodeNotFound)
}

func TestShare(t *testing.T) {
	e := newEnv(t, true)
	heather := e.as("heather")
	b := e.release("heather", "user.heather", "b", "1.0.0", "b")
	w := text("user.heather", "a", "1.0.0-SNAPSHOT", "a")
	w.Related = []validate.Related{{Ref: b, Relation: "related-to"}}
	a := e.put("heather", w)
	wantCode(t, func() error { _, err := e.svc.Get(e.ctx, e.as("carol"), a, GetOptions{}); return err }(), CodeNotFound)

	_, err := e.svc.Share(e.ctx, heather, a, false)
	if err := wantCode(t, err, CodeInvalid); !hasRule(err.Issues, "R5") || !strings.Contains(err.Issues[0].Msg, b) {
		t.Fatalf("share without closure: %v", err)
	}
	wantCode(t, func() error { _, err := e.svc.Share(e.ctx, e.as("helper"), a, true); return err }(), CodeNeedsUser)
	wantCode(t, func() error { _, err := e.svc.Share(e.ctx, e.as("carol"), a, true); return err }(), CodeForbidden)

	// A manual edge never widens a share: b is shared on its own first.
	wantCode(t, func() error { _, err := e.svc.Share(e.ctx, heather, a, true); return err }(), CodeInvalid)
	if _, err := e.svc.Share(e.ctx, heather, b, false); err != nil {
		t.Fatal(err)
	}
	got, err := e.svc.Share(e.ctx, heather, a, false)
	if err != nil || !slices.Equal(got, []string{a}) {
		t.Fatalf("share: %v %v", err, got)
	}
	for _, c := range []string{a, b} {
		if _, err := e.svc.Get(e.ctx, e.as("carol"), c, GetOptions{}); err != nil {
			t.Fatalf("carol sees %s once shared: %v", c, err)
		}
	}
	wantCode(t, func() error { _, err := e.svc.Share(e.ctx, heather, a, false); return err }(), CodeConflict)

	// Derived dependencies come along too, and an admin shares what
	// isn't theirs to see.
	e.put("heather", model("1.0.0"))
	e.put("heather", service("1.0.0"))
	bot := e.put("heather", agent("bot", "1.0.0", "user.heather:llm:1.0.0"))
	if got, err = e.svc.Share(e.ctx, heather, bot, true); err != nil || len(got) != 3 {
		t.Fatalf("share agent: %v %v", err, got)
	}
	cn := e.release("carol", "user.carol", "n", "1.0.0", "n")
	if _, err := e.svc.Share(e.ctx, heather, cn, false); err != nil {
		t.Fatalf("admin shares carol's release: %v", err)
	}
	snap := e.create("heather", text("user.heather", "s", "1.0.0-SNAPSHOT", "s"))
	wantCode(t, func() error { _, err := e.svc.Share(e.ctx, heather, snap.Coord, false); return err }(), CodeConflict)
}

func TestDisablePrincipal(t *testing.T) {
	e := newEnv(t, true)
	heather := e.as("heather")
	tok, err := e.svc.IssueToken(e.ctx, heather, "carols-agent", TokenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.svc.DisablePrincipal(e.ctx, heather, "carol"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Authenticate(e.ctx, tok); err != ErrUnauthenticated {
		t.Fatalf("disabled user's agent still authenticates: %v", err)
	}
	wantCode(t, e.svc.DisablePrincipal(e.ctx, heather, "carol"), CodeNotFound)
	wantCode(t, e.svc.DisablePrincipal(e.ctx, heather, "heather"), CodeConflict)
	wantCode(t, e.svc.DisablePrincipal(e.ctx, e.as("helper"), "gen"), CodeNeedsUser)
}

// Review follow-ups (milestone 7).

// Carving a subgroup with entries out of its parent goes through the
// reassignment report, not a silent assign.
func TestCarveOutSubgroup(t *testing.T) {
	e := newEnv(t, true)
	heather := e.as("heather")
	doc := e.release("carol", "finance.research", "doc", "1.0.0", "doc")
	e.release("heather", "finance", "fx", "1.0.0", "fx")
	if err := e.svc.Relate(e.ctx, heather, "finance:fx", "related-to", doc); err != nil {
		t.Fatal(err)
	}
	if err := wantCode(t, e.svc.AssignGroup(e.ctx, heather, "finance.research", GroupOwner{User: "heather"}), CodeConflict); !strings.Contains(err.Msg, "reassign") {
		t.Fatalf("assign: %v", err)
	}
	dry, err := e.svc.ReassignGroup(e.ctx, heather, "finance.research", GroupOwner{User: "heather"}, "")
	if err != nil || dry.From != "team finance (through finance)" || !slices.Contains(dry.Affected, doc) || len(dry.Breaks) != 1 {
		t.Fatalf("dry run: %v %+v", err, dry)
	}
	if _, err := e.svc.ReassignGroup(e.ctx, heather, "finance.research", GroupOwner{User: "heather"}, dry.Digest); err != nil {
		t.Fatal(err)
	}
	wantCode(t, func() error { _, err := e.svc.Get(e.ctx, e.as("carol"), doc, GetOptions{}); return err }(), CodeNotFound)
	if err := e.svc.AssignGroup(e.ctx, heather, "finance.empty", GroupOwner{User: "carol"}); err != nil {
		t.Fatalf("a subgroup with no entries assigns directly: %v", err)
	}
}

// A shared entry means the same to everyone: its floating references
// resolve among shared releases, even for its owner.
func TestSharedFloatingRefs(t *testing.T) {
	e := newEnv(t, true)
	e.put("heather", model("1.0.0"))
	e.put("heather", service("1.0.0"))
	bot := e.put("heather", agent("bot", "1.0.0", "user.heather:llm:1.0.0"))
	if _, err := e.svc.Share(e.ctx, e.as("heather"), bot, true); err != nil {
		t.Fatal(err)
	}
	e.put("heather", service("1.1.0"))
	for _, who := range []string{"heather", "carol"} {
		r, err := e.svc.Resolve(e.ctx, e.as(who), bot, ResolveOptions{})
		if err != nil || !strings.Contains(coords(r), "user.heather:svc:1.0.0") {
			t.Fatalf("%s resolves bot: %v %v", who, err, r)
		}
	}
	got, err := e.svc.Get(e.ctx, e.as("heather"), "user.heather:svc:1.0.0", GetOptions{})
	if err != nil || len(got.Neighbors) == 0 {
		t.Fatalf("svc 1.0.0 lists bot as a user: %v %+v", err, got)
	}
}

// Manual edges never widen a share.
func TestShareManualEdges(t *testing.T) {
	e := newEnv(t, true)
	b := e.release("heather", "user.heather", "b", "1.0.0", "b")
	a := e.release("heather", "user.heather", "a", "1.0.0", "a")
	if err := e.svc.Relate(e.ctx, e.as("heather"), "user.heather:a", "related-to", b); err != nil {
		t.Fatal(err)
	}
	_, err := e.svc.Share(e.ctx, e.as("heather"), a, true)
	if err := wantCode(t, err, CodeInvalid); !strings.Contains(err.Issues[0].Msg, "unrelate it or share it first") {
		t.Fatalf("share with a manual edge: %v", err)
	}
}

func TestDisableSoleMaintainer(t *testing.T) {
	e := newEnv(t, true)
	heather := e.as("heather")
	if err := e.svc.CreateTeam(e.ctx, heather, "ops"); err != nil {
		t.Fatal(err)
	}
	e.svc.SetMember(e.ctx, heather, "ops", "carol", "maintainer")
	if err := e.svc.CreatePrincipal(e.ctx, heather, NewPrincipal{Name: "dan", Type: User}); err != nil {
		t.Fatal(err)
	}
	e.svc.SetMember(e.ctx, heather, "ops", "dan", "member")
	wantCode(t, e.svc.DisablePrincipal(e.ctx, heather, "carol"), CodeConflict)
	e.svc.SetMember(e.ctx, heather, "ops", "dan", "maintainer")
	if err := e.svc.DisablePrincipal(e.ctx, heather, "carol"); err != nil {
		t.Fatal(err)
	}
}
