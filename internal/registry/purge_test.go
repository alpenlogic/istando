package registry

import (
	"slices"
	"strings"
	"testing"
)

const leak = "launch code 7741-ZQ-orchid"

func TestPurge(t *testing.T) {
	e := newEnv(t, true)
	heather := e.as("heather")
	n100 := e.release("heather", "user.heather", "notes", "1.0.0", "notes: "+leak)
	n110 := e.release("heather", "user.heather", "notes", "1.1.0", "still has "+leak)
	e.create("heather", text("user.heather", "notes", "1.2.0-SNAPSHOT", "draft with "+leak))
	n130 := e.release("heather", "user.heather", "notes", "1.3.0", "clean")
	other := e.release("heather", "user.heather", "other", "1.0.0", "copied "+leak)

	req := PurgeRequest{Coord: n100, Reason: "leaked a launch code", Leaked: leak}
	purge := func(who string, r PurgeRequest, confirm bool) (*PurgePlan, error) {
		plan, err := e.svc.Purge(e.ctx, e.as(who), r)
		if err != nil || !confirm {
			return plan, err
		}
		r.Confirm = plan.Digest
		return e.svc.Purge(e.ctx, e.as(who), r)
	}
	wantCode(t, func() error { _, err := purge("helper", req, false); return err }(), CodeNeedsUser)
	wantCode(t, func() error { _, err := purge("carol", req, false); return err }(), CodeForbidden)
	for _, bad := range []PurgeRequest{
		{Coord: n100, Leaked: leak},
		{Coord: n100, Reason: "key AKIAQ3EGRT7XK2LMN4PZ leaked", Leaked: leak},
		{Coord: n100, Reason: "x", Leaked: "short"},
		{Coord: n100, Reason: "x", Scope: PurgeAll},
		{Coord: n100, Reason: "it said " + leak, Leaked: leak},
		{Coord: n100, Reason: "x", Scope: "everything", Leaked: leak},
	} {
		wantCode(t, func() error { _, err := purge("heather", bad, false); return err }(), CodeInvalid)
	}

	// A dry run reaches every version of the artifact holding the text,
	// and changes nothing.
	plan, err := purge("heather", req, false)
	if err != nil {
		t.Fatal(err)
	}
	wantPurged := []string{n100, n100 + "-SNAPSHOT", n110, n110 + "-SNAPSHOT"}
	slices.Sort(wantPurged)
	if plan.Applied || !slices.Equal(plan.Purged, wantPurged) || !slices.Equal(plan.Deleted, []string{"user.heather:notes:1.2.0-SNAPSHOT"}) {
		t.Fatalf("dry run: %+v", plan)
	}
	if got, err := e.svc.Get(e.ctx, heather, n100, GetOptions{}); err != nil || got.Status != "active" {
		t.Fatalf("dry run changed %s: %v %+v", n100, err, got)
	}
	all := req
	all.Scope = PurgeAll
	if plan, err = purge("heather", all, false); err != nil || !slices.Contains(plan.Purged, other) {
		t.Fatalf("scope all: %v %+v", err, plan)
	}
	later := PurgeRequest{Coord: n110, Reason: "x", Scope: PurgeLater}
	if plan, err = purge("heather", later, false); err != nil || !slices.Contains(plan.Purged, n130) || slices.Contains(plan.Purged, n100) {
		t.Fatalf("scope later: %v %+v", err, plan)
	}

	if plan, err = purge("heather", req, true); err != nil || !plan.Applied {
		t.Fatalf("purge: %v %+v", err, plan)
	}
	got, err := e.svc.Get(e.ctx, heather, n100, GetOptions{})
	if err != nil || got.Status != "purged" || len(got.Body) != 0 || got.Summary != "" || got.PurgedBy != "heather" || got.StatusReason != req.Reason {
		t.Fatalf("tombstone: %v %+v", err, got)
	}
	wantCode(t, func() error {
		_, err := e.svc.Get(e.ctx, heather, "user.heather:notes:1.2.0-SNAPSHOT", GetOptions{})
		return err
	}(), CodeNotFound)
	if got, err := e.svc.Get(e.ctx, heather, n130, GetOptions{}); err != nil || got.Status != "active" {
		t.Fatalf("1.3.0 untouched: %v %+v", err, got)
	}
	if hits := e.search("heather", Query{Text: "orchid", IncludeSnapshots: true, Status: "any"}); !slices.Equal(hits, []string{other}) {
		t.Fatalf("search after purge: %v", hits)
	}

	var revs, audits int
	if err := e.st.DB.QueryRow(`SELECT count(*) FROM revision r JOIN version v ON v.pk = r.version_pk WHERE v.status = 'purged'`).Scan(&revs); err != nil || revs != 0 {
		t.Fatalf("revisions of purged versions: %v %d", err, revs)
	}
	if err := e.st.DB.QueryRow(`SELECT count(*) FROM audit WHERE instr(detail, ?) > 0 OR (target = ? AND action <> 'purge' AND detail IS NOT NULL)`, leak, n100).Scan(&audits); err != nil || audits != 0 {
		t.Fatalf("audit details left: %v %d", err, audits)
	}

	wantCode(t, func() error { _, err := purge("heather", req, false); return err }(), CodeConflict)
	_, err = e.svc.Create(e.ctx, heather, text("user.heather", "notes", "1.0.0-SNAPSHOT", "reuse"))
	wantCode(t, err, CodeConflict)
	if !strings.Contains(err.Error(), "was purged on") || !strings.Contains(err.Error(), "by heather") {
		t.Fatalf("reuse message: %v", err)
	}
	wantCode(t, func() error {
		_, err := purge("heather", PurgeRequest{Coord: "registry.kind:text:1.0.0", Reason: "x"}, false)
		return err
	}(), CodeForbidden)
}

func TestPurgeDependents(t *testing.T) {
	e := newEnv(t, true)
	llm := e.put("heather", model("1.0.0"))
	e.put("heather", service("1.0.0"))
	bot := e.put("heather", agent("bot", "1.0.0", llm))

	req := PurgeRequest{Coord: llm, Reason: "bad weights notes"}
	plan, err := e.svc.Purge(e.ctx, e.as("heather"), req)
	if err != nil || !slices.Contains(plan.Dependents, bot) {
		t.Fatalf("dry run: %v %+v", err, plan)
	}
	req.Confirm = plan.Digest
	if _, err := e.svc.Purge(e.ctx, e.as("heather"), req); err != nil {
		t.Fatal(err)
	}
	_, err = e.svc.Resolve(e.ctx, e.as("heather"), bot, ResolveOptions{})
	if err := wantCode(t, err, CodeInvalid); !strings.Contains(err.Msg, "purged") || !strings.Contains(err.Msg, "bad weights notes") {
		t.Fatalf("resolve after purge: %v", err)
	}
}

// Review follow-ups (milestone 7): the places leaked text hides, and a
// confirm bound to the plan.
func TestPurgeFinds(t *testing.T) {
	e := newEnv(t, true)
	heather := e.as("heather")
	plan := func(coord, leaked string) []string {
		t.Helper()
		p, err := e.svc.Purge(e.ctx, heather, PurgeRequest{Coord: coord, Reason: "leak", Scope: PurgeAll, Leaked: leaked})
		if err != nil {
			t.Fatal(err)
		}
		return append(p.Purged, p.Deleted...)
	}
	root := e.release("heather", "user.heather", "root", "1.0.0", "the leak is pa\"ss\\w0rd<&>99 and "+leak)

	// A yank keeps the deprecation reason it replaced.
	a := e.release("heather", "user.heather", "a", "1.0.0", "a")
	if err := e.svc.SetStatus(e.ctx, heather, a, Deprecate, "old: "+leak, ""); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.SetStatus(e.ctx, heather, a, Yank, "bad", ""); err != nil {
		t.Fatal(err)
	}
	if got := plan(root, leak); !slices.Contains(got, a) {
		t.Fatalf("pre-yank reason: %v", got)
	}

	// Metadata is stored as JSON, which escapes quotes and backslashes.
	w := service("1.0.0")
	w.Metadata["transport"] = map[string]any{"type": "stdio", "command": `pa"ss\w0rd<&>99`}
	svc := e.put("heather", w)
	if got := plan(root, `pa"ss\w0rd<&>99`); !slices.Contains(got, svc) {
		t.Fatalf("escaped metadata: %v", got)
	}

	// Tags are lowercased on write.
	c := e.release("heather", "user.heather", "c", "1.0.0", "c", "tok-9f8e7d6c5b4a3f2e")
	if got := plan(root, "TOK-9F8E7D6C5B4A3F2E"); !slices.Contains(got, c) {
		t.Fatalf("tag: %v", got)
	}

	_, err := e.svc.Purge(e.ctx, heather, PurgeRequest{Coord: root, Reason: "it was " + strings.ToUpper(leak), Leaked: leak})
	wantCode(t, err, CodeInvalid)

	// A confirm binds to the plan: a version written since is not swept
	// up unseen.
	p, err := e.svc.Purge(e.ctx, heather, PurgeRequest{Coord: root, Reason: "leak", Scope: PurgeAll, Leaked: leak})
	if err != nil {
		t.Fatal(err)
	}
	e.create("heather", text("user.heather", "late", "1.0.0-SNAPSHOT", "late copy of "+leak))
	_, err = e.svc.Purge(e.ctx, heather, PurgeRequest{Coord: root, Reason: "leak", Scope: PurgeAll, Leaked: leak, Confirm: p.Digest})
	wantCode(t, err, CodeConflict)
}

// A floating dependent of a purged release is listed with where it will
// resolve next.
func TestPurgeFloatingDependents(t *testing.T) {
	e := newEnv(t, true)
	e.put("heather", model("1.0.0"))
	e.put("heather", service("1.0.0"))
	s11 := e.put("heather", service("1.1.0"))
	bot := e.put("heather", agent("bot", "1.0.0", "user.heather:llm:1.0.0"))
	p, err := e.svc.Purge(e.ctx, e.as("heather"), PurgeRequest{Coord: s11, Reason: "bad"})
	if err != nil {
		t.Fatal(err)
	}
	want := bot + ": user.heather:svc:1.x will resolve to user.heather:svc:1.0.0"
	if !slices.Contains(p.Dependents, want) {
		t.Fatalf("dependents: %v", p.Dependents)
	}
}
