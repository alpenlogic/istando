package registry

import (
	"slices"
	"strings"
	"testing"
)

func TestNames(t *testing.T) {
	e := searchEnv(t)
	heather, helper, carol := e.as("heather"), e.as("helper"), e.as("carol")
	ok := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ok(e.svc.SetName(e.ctx, heather, "user.heather:beta", "  Beta   Release Notes "))
	ok(e.svc.Alias(e.ctx, helper, "user.heather:beta", []string{"changelog", "What's New"}))
	ok(e.svc.Alias(e.ctx, heather, "user.heather:beta", []string{"CHANGELOG"})) // already there, ignoring case

	idx := e.svc.Index
	res, err := idx(e.ctx, heather, IndexQuery{ArtifactID: "beta"})
	ok(err)
	if len(res.Entries) != 1 || res.Entries[0].Name != "Beta Release Notes" || !slices.Equal(res.Entries[0].Aliases, []string{"changelog", "What's New"}) {
		t.Fatalf("index: %+v", res.Entries)
	}
	got, err := e.svc.Get(e.ctx, heather, "user.heather:beta:1.20.0", GetOptions{})
	ok(err)
	if got.Name != "Beta Release Notes" || len(got.Aliases) != 2 {
		t.Fatalf("get: %q %v", got.Name, got.Aliases)
	}

	// Found by name and by alias, in get_index and search.
	for _, text := range []string{"release notes", "changelog", "whats new", "new"} {
		if r := userIndex(e.index("heather", IndexQuery{Text: text})); r != "user.heather:beta:1.20.0" {
			t.Errorf("index text %q: %q", text, r)
		}
	}
	if r := e.search("heather", Query{Text: "changelog"}); strings.Join(r, " ") != "user.heather:beta:1.20.0" {
		t.Errorf("search: %v", r)
	}

	// Names hold across versions: a new SNAPSHOT and its release are found.
	snap := e.create("heather", text("user.heather", "beta", "1.21.0-SNAPSHOT", "beta more"))
	if r := userIndex(e.index("heather", IndexQuery{Text: "changelog"})); r != "user.heather:beta:1.21.0-SNAPSHOT user.heather:beta:1.20.0" {
		t.Fatalf("snapshot: %q", r)
	}
	_, err = e.svc.Promote(e.ctx, heather, snap.Coord, Bound{Rev: snap.Rev, MAC: snap.MAC})
	ok(err)
	if r := userIndex(e.index("heather", IndexQuery{Text: "changelog"})); r != "user.heather:beta:1.21.0" {
		t.Fatalf("release: %q", r)
	}

	// Unalias ignores case; clearing the name falls back to the artifactId.
	ok(e.svc.Unalias(e.ctx, heather, "user.heather:beta", []string{"WHAT'S NEW"}))
	ok(e.svc.SetName(e.ctx, heather, "user.heather:beta", ""))
	res, err = idx(e.ctx, heather, IndexQuery{ArtifactID: "beta"})
	ok(err)
	if res.Entries[0].Name != "beta" || !slices.Equal(res.Entries[0].Aliases, []string{"changelog"}) {
		t.Fatalf("after clearing: %+v", res.Entries[0])
	}
	if r := userIndex(e.index("heather", IndexQuery{Text: "release notes"})); r != "" {
		t.Fatalf("old name still indexed: %q", r)
	}

	// Refusals.
	wantCode(t, e.svc.SetName(e.ctx, carol, "user.heather:beta", "x"), CodeNotFound)
	wantCode(t, e.svc.SetName(e.ctx, heather, "user.heather:beta:1.20.0", "x"), CodeInvalid)
	wantCode(t, e.svc.SetName(e.ctx, heather, "user.heather:nope", "x"), CodeNotFound)
	wantCode(t, e.svc.SetName(e.ctx, heather, "user.heather:beta", strings.Repeat("n", MaxNameChars+1)), CodeInvalid)
	wantCode(t, e.svc.SetName(e.ctx, heather, "user.heather:beta", "tab\x07bell"), CodeInvalid)
	wantCode(t, e.svc.Alias(e.ctx, heather, "user.heather:beta", nil), CodeInvalid)
	wantCode(t, e.svc.Alias(e.ctx, heather, "user.heather:beta", []string{"  "}), CodeInvalid)
	wantCode(t, e.svc.Alias(e.ctx, heather, "user.heather:beta", []string{"key AKIAQ3EGRT7XK2LMN4PZ"}), CodeInvalid)
	many := make([]string, MaxAliases)
	for i := range many {
		many[i] = "alias " + strings.Repeat("x", i+1)
	}
	wantCode(t, e.svc.Alias(e.ctx, heather, "user.heather:beta", many), CodeInvalid) // with changelog, one too many
}

func TestPurgeClearsLeakedNames(t *testing.T) {
	e := newEnv(t, true)
	heather := e.as("heather")
	n100 := e.release("heather", "user.heather", "notes", "1.0.0", "notes: "+leak)
	e.release("heather", "user.heather", "other", "1.0.0", "clean")
	if err := e.svc.SetName(e.ctx, heather, "user.heather:other", "about "+strings.ToUpper(leak)); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.Alias(e.ctx, heather, "user.heather:other", []string{"kept", "has " + leak}); err != nil {
		t.Fatal(err)
	}
	req := PurgeRequest{Coord: n100, Reason: "leaked a launch code", Leaked: leak}
	plan, err := e.svc.Purge(e.ctx, heather, req)
	if err != nil || !slices.Equal(plan.Unnamed, []string{"user.heather:other"}) {
		t.Fatalf("plan: %+v %v", plan, err)
	}
	req.Confirm = plan.Digest
	if _, err := e.svc.Purge(e.ctx, heather, req); err != nil {
		t.Fatal(err)
	}
	got, err := e.svc.Get(e.ctx, heather, "user.heather:other:1.0.0", GetOptions{})
	if err != nil || got.Name != "" || !slices.Equal(got.Aliases, []string{"kept"}) {
		t.Fatalf("after purge: %q %v %v", got.Name, got.Aliases, err)
	}
	if r := userIndex(e.index("heather", IndexQuery{Text: "orchid"})); r != "" {
		t.Fatalf("leaked name still indexed: %q", r)
	}
}
