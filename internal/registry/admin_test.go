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

	dry, err := e.svc.ReassignGroup(e.ctx, heather, "research", GroupOwner{Team: "finance"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if dry.Applied || dry.From != "user carol" || dry.To != "team finance" || !slices.Contains(dry.Affected, x) || len(dry.Breaks) != 1 ||
		!strings.Contains(dry.Breaks[0].Msg, "research:y:1.0.0-SNAPSHOT") || !strings.Contains(dry.Breaks[0].Msg, note) {
		t.Fatalf("dry run: %+v", dry)
	}
	wantCode(t, func() error { _, err := e.svc.Get(e.ctx, heather, x, GetOptions{}); return err }(), CodeNotFound)

	done, err := e.svc.ReassignGroup(e.ctx, heather, "research", GroupOwner{Team: "finance"}, true)
	if err != nil || !done.Applied || len(done.Breaks) != 1 {
		t.Fatalf("confirm: %v %+v", err, done)
	}
	if _, err := e.svc.Get(e.ctx, heather, x, GetOptions{}); err != nil {
		t.Fatalf("finance's maintainer sees research now: %v", err)
	}
	wantCode(t, func() error {
		_, err := e.svc.ReassignGroup(e.ctx, heather, "lab", GroupOwner{User: "carol"}, false)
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

	got, err := e.svc.Share(e.ctx, heather, a, true)
	if err != nil || !slices.Equal(got, []string{a, b}) {
		t.Fatalf("share with closure: %v %v", err, got)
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
	tok, err := e.svc.IssueToken(e.ctx, heather, "carols-agent", nil)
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
