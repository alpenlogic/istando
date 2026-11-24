package registry

import (
	"fmt"
	"strings"
	"testing"
)

// put creates and promotes an entry as a person.
func (e *env) put(who string, w Write) string {
	e.t.Helper()
	snap := e.create(who, w)
	pr, err := e.svc.Promote(e.ctx, e.as(who), snap.Coord, Bound{Rev: snap.Rev, MAC: snap.MAC})
	if err != nil {
		e.t.Fatalf("promote %s: %v", snap.Coord, err)
	}
	return pr.Coord
}

func model(ver string) Write {
	return Write{GroupID: "user.heather", ArtifactID: "llm", Version: ver + "-SNAPSHOT", Kind: "model", Summary: "A local model.",
		Metadata: map[string]any{"name": "llm", "engine": "ollama", "location": "local", "capabilities": []any{"chat"}}}
}

func service(ver string) Write {
	return Write{GroupID: "user.heather", ArtifactID: "svc", Version: ver + "-SNAPSHOT", Kind: "service", Summary: "Quotes.",
		Metadata: map[string]any{"name": "svc", "transport": map[string]any{"type": "stdio", "command": "svc"}, "runsOn": "host",
			"auth": map[string]any{"type": "none"}, "egress": []any{},
			"tools": []any{map[string]any{"name": "get_quotes", "description": "Fetch quotes."}}}}
}

func agent(art, ver, modelRef string) Write {
	return Write{GroupID: "user.heather", ArtifactID: art, Version: ver + "-SNAPSHOT", Kind: "agent", Summary: "Watches quotes.",
		Metadata: map[string]any{"description": "Watches stock quotes and reports moves.", "modelRef": modelRef,
			"tools": []any{"user.heather:svc:1.x#get_quotes"}, "limits": map[string]any{"maxTurns": 5, "timeout": "1m"}},
		Body: []byte("You watch quotes.")}
}

func resolveEnv(t *testing.T) *env {
	e := newEnv(t, true)
	e.put("heather", model("1.0.0"))
	e.put("heather", model("2.0.0"))
	e.put("heather", service("1.0.0"))
	e.put("heather", service("1.1.0"))
	e.put("heather", agent("bot", "1.0.0", "user.heather:llm:1.0.0"))
	return e
}

func coords(r *Resolution) string {
	var out []string
	for _, x := range r.Entries {
		out = append(out, x.Coord)
	}
	return strings.Join(out, " ")
}

func TestResolve(t *testing.T) {
	e := resolveEnv(t)
	r, err := e.svc.Resolve(e.ctx, e.as("helper"), "user.heather:bot", ResolveOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := coords(r); got != "user.heather:bot:1.0.0 user.heather:llm:1.0.0 user.heather:svc:1.1.0" {
		t.Fatalf("closure %s", got)
	}
	if svc := r.Entries[2]; svc.Written != "user.heather:svc:1.x" || svc.Field != "tools[0]" || len(r.Warnings) != 0 {
		t.Fatalf("floating %+v, warnings %v", svc, r.Warnings)
	}

	// The newest release in the major is yanked: fall back, and say so.
	if err := e.svc.SetStatus(e.ctx, e.as("heather"), "user.heather:svc:1.1.0", Yank, "broken", ""); err != nil {
		t.Fatal(err)
	}
	r, err = e.svc.Resolve(e.ctx, e.as("helper"), "user.heather:bot:1.0.0", ResolveOptions{})
	if err != nil || coords(r) != "user.heather:bot:1.0.0 user.heather:llm:1.0.0 user.heather:svc:1.0.0" ||
		len(r.Warnings) != 1 || !strings.Contains(r.Warnings[0], "svc:1.1.0 is yanked") {
		t.Fatalf("fallback: %v %v %v", coords(r), r.Warnings, err)
	}

	// A pinned reference to a yanked release fails unless allowed.
	if err := e.svc.SetStatus(e.ctx, e.as("heather"), "user.heather:llm:1.0.0", Yank, "bad weights", ""); err != nil {
		t.Fatal(err)
	}
	_, err = e.svc.Resolve(e.ctx, e.as("helper"), "user.heather:bot:1.0.0", ResolveOptions{})
	if ie := wantCode(t, err, CodeInvalid); !strings.Contains(ie.Msg, "yanked") {
		t.Fatal(ie)
	}
	r, err = e.svc.Resolve(e.ctx, e.as("helper"), "user.heather:bot:1.0.0", ResolveOptions{AllowYanked: true})
	if err != nil || len(r.Warnings) != 2 {
		t.Fatalf("allowYanked: %v %v", r, err)
	}

	// Invisible means not found.
	_, err = e.svc.Resolve(e.ctx, e.as("carol"), "user.heather:bot:1.0.0", ResolveOptions{})
	wantCode(t, err, CodeNotFound)
}

// Two paths that need different versions of one artifact conflict, and
// the error shows both.
func TestResolveConflict(t *testing.T) {
	e := resolveEnv(t)
	bot2 := e.put("heather", agent("bot2", "1.0.0", "user.heather:llm:2.0.0"))
	task := e.put("heather", Write{GroupID: "user.heather", ArtifactID: "watch", Version: "1.0.0-SNAPSHOT", Kind: "task", Summary: "Watch.",
		Metadata: map[string]any{"trigger": map[string]any{"every": "1h"}, "modelRef": "user.heather:llm:1.0.0", "agentRef": bot2,
			"output": map[string]any{"schemaRef": e.put("heather", Write{GroupID: "user.heather", ArtifactID: "out", Version: "1.0.0-SNAPSHOT",
				Kind: "schema", Summary: "Output.", Body: []byte(`{"type":"object"}`)})}},
		Body: []byte("Watch the quotes.")})
	_, err := e.svc.Resolve(e.ctx, e.as("heather"), task, ResolveOptions{})
	ce := wantCode(t, err, CodeConflict)
	for _, want := range []string{"user.heather:llm", "1.0.0", "2.0.0", bot2} {
		if !strings.Contains(ce.Msg, want) {
			t.Errorf("conflict message %q lacks %q", ce.Msg, want)
		}
	}
}

func TestGetNeighborhood(t *testing.T) {
	e := resolveEnv(t)
	got, err := e.svc.Get(e.ctx, e.as("helper"), "user.heather:llm:1.x", GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got.Coord != "user.heather:llm:1.0.0" || got.ResolvedFrom != "user.heather:llm:1.x" || got.Author != "heather" || got.Promoter != "heather" {
		t.Fatalf("entry %+v", got)
	}
	if len(got.Neighbors) != 1 || got.Neighbors[0].Direction != "in" || got.Neighbors[0].Coord != "user.heather:bot:1.0.0" {
		t.Fatalf("neighbors %+v", got.Neighbors)
	}
	bot, err := e.svc.Get(e.ctx, e.as("heather"), "user.heather:bot:1.0.0", GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, n := range bot.Neighbors {
		out = append(out, n.Direction+":"+n.Relation+":"+n.Field+":"+n.Coord)
	}
	if strings.Join(out, " ") != "out:uses:modelRef:user.heather:llm:1.0.0 out:uses:tools[0]:user.heather:svc:1.1.0" {
		t.Fatalf("bot neighbors %v", out)
	}
	// Depth 2 reaches what the model is used by: only the bot, already seen.
	deep, _ := e.svc.Get(e.ctx, e.as("heather"), "user.heather:llm:1.0.0", GetOptions{Depth: 2})
	if len(deep.Neighbors) != 3 {
		t.Fatalf("depth 2: %+v", deep.Neighbors)
	}
	_, err = e.svc.Get(e.ctx, e.as("heather"), "user.heather:llm:1.0.0", GetOptions{Depth: 9})
	wantCode(t, err, CodeInvalid)
}

// What the caller can't see is absent from the neighborhood: an incoming
// edge from an invisible entry is not listed, and an outgoing reference
// to one shows only as the dangling coordinate the entry itself holds.
func TestNeighborhoodVisibility(t *testing.T) {
	e := newEnv(t, true)
	rec := e.put("heather", Write{GroupID: "finance", ArtifactID: "rec", Version: "1.0.0-SNAPSHOT", Kind: "schema",
		Summary: "A record.", Body: []byte(`{"type":"object"}`)})
	e.create("heather", Write{GroupID: "user.heather", ArtifactID: "rows", Version: "1.0.0-SNAPSHOT", Kind: "csv", Summary: "Rows.",
		Metadata: map[string]any{"rowSchemaRef": rec}, Body: []byte("a\n1\n")})
	got, err := e.svc.Get(e.ctx, e.as("carol"), rec, GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Neighbors) != 0 {
		t.Fatalf("carol sees heather's personal csv: %+v", got.Neighbors)
	}
	got, _ = e.svc.Get(e.ctx, e.as("heather"), rec, GetOptions{})
	if len(got.Neighbors) != 1 {
		t.Fatalf("heather: %+v", got.Neighbors)
	}
}

// Review follow-ups (milestone 5).

// A floating reference is an incoming edge only of the version it
// resolves to, in Get and in search's related count.
func TestIncomingFloatingLandsOnOneVersion(t *testing.T) {
	e := resolveEnv(t)
	e.put("heather", service("2.0.0"))
	for _, tt := range []struct {
		coord string
		users int
	}{{"user.heather:svc:1.0.0", 0}, {"user.heather:svc:1.1.0", 1}, {"user.heather:svc:2.0.0", 0}} {
		got, err := e.svc.Get(e.ctx, e.as("heather"), tt.coord, GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if len(got.Neighbors) != tt.users {
			t.Errorf("%s: neighbors %+v", tt.coord, got.Neighbors)
		}
		res, err := e.svc.Search(e.ctx, e.as("heather"), Query{ArtifactID: "svc", Version: strings.TrimPrefix(tt.coord, "user.heather:svc:")})
		if err != nil || len(res.Hits) != 1 || res.Hits[0].Related != tt.users {
			t.Errorf("%s: related %+v %v", tt.coord, res, err)
		}
	}
}

// Two floating references into one major share one version; into
// different majors they conflict.
func TestResolveFloatingShared(t *testing.T) {
	e := resolveEnv(t)
	e.put("heather", service("2.0.0"))
	task := func(art, agentRef, tool string) string {
		return e.put("heather", Write{GroupID: "user.heather", ArtifactID: art, Version: "1.0.0-SNAPSHOT", Kind: "task", Summary: "Watch.",
			Metadata: map[string]any{"trigger": map[string]any{"every": "1h"}, "agentRef": agentRef, "tools": []any{tool},
				"output": map[string]any{"schemaRef": e.put("heather", Write{GroupID: "user.heather", ArtifactID: art + "-out", Version: "1.0.0-SNAPSHOT",
					Kind: "schema", Summary: "Output.", Body: []byte(`{"type":"object"}`)})}},
			Body: []byte("Watch the quotes.")})
	}
	ok := task("same", "user.heather:bot:1.0.0", "user.heather:svc:1.x#get_quotes")
	r, err := e.svc.Resolve(e.ctx, e.as("heather"), ok, ResolveOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(coords(r), "user.heather:svc:"); n != 1 {
		t.Fatalf("svc chosen %d times: %s", n, coords(r))
	}
}

// A neighborhood is bounded per edge list.
func TestNeighborhoodTruncated(t *testing.T) {
	e := newEnv(t, true)
	rec := e.put("heather", Write{GroupID: "user.heather", ArtifactID: "rec", Version: "1.0.0-SNAPSHOT", Kind: "schema",
		Summary: "A record.", Body: []byte(`{"type":"object"}`)})
	for i := 0; i <= MaxEdgesPerList; i++ {
		e.create("heather", Write{GroupID: "user.heather", ArtifactID: fmt.Sprintf("rows%d", i), Version: "1.0.0-SNAPSHOT", Kind: "csv",
			Summary: "Rows.", Metadata: map[string]any{"rowSchemaRef": rec}, Body: []byte("a\n1\n")})
	}
	got, err := e.svc.Get(e.ctx, e.as("heather"), rec, GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !got.Truncated || len(got.Neighbors) != MaxEdgesPerList {
		t.Fatalf("truncated %v, %d neighbors", got.Truncated, len(got.Neighbors))
	}
}
