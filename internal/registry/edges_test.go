package registry

import (
	"strings"
	"testing"

	"istando.dev/internal/validate"
)

// A reference to an artifact that has only SNAPSHOTs says "no release
// yet", and get resolves it the same way whether or not the target gets
// another version later.
func TestEdgeToSnapshotOnlyArtifact(t *testing.T) {
	e := newEnv(t, true)
	e.create("heather", text("user.heather", "target", "0.1.0-SNAPSHOT", "t"))

	w := text("user.heather", "subject", "0.1.0-SNAPSHOT", "s")
	w.Related = []validate.Related{{Ref: "user.heather:target", Relation: "related-to"}}
	out := e.create("heather", w)
	if len(out.Warnings) != 1 || !strings.Contains(out.Warnings[0].Msg, "no release yet") {
		t.Fatalf("warnings: %+v", out.Warnings)
	}
	w2 := text("user.heather", "other", "0.1.0-SNAPSHOT", "o")
	w2.Related = []validate.Related{{Ref: "user.heather:nothing", Relation: "related-to"}}
	if out := e.create("heather", w2); len(out.Warnings) != 1 || !strings.Contains(out.Warnings[0].Msg, "does not exist") {
		t.Fatalf("missing target: %+v", out.Warnings)
	}

	got, err := e.svc.Get(e.ctx, e.as("heather"), out.Coord, GetOptions{Depth: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Neighbors) != 1 || got.Neighbors[0].Dangling || got.Neighbors[0].Coord != "user.heather:target:0.1.0-SNAPSHOT" {
		t.Fatalf("neighbors: %+v", got.Neighbors)
	}

	// An edge left waiting by an earlier server is attached at start.
	if _, err := e.svc.st.DB.ExecContext(e.ctx, `UPDATE edge SET object_pk = NULL WHERE object_coord = 'user.heather:target'`); err != nil {
		t.Fatal(err)
	}
	n, err := e.svc.AttachEdges(e.ctx)
	if err != nil || n != 1 {
		t.Fatalf("attach: %d %v", n, err)
	}
	got, _ = e.svc.Get(e.ctx, e.as("heather"), out.Coord, GetOptions{Depth: 1})
	if got.Neighbors[0].Dangling {
		t.Fatalf("still dangling after attach: %+v", got.Neighbors)
	}
	if n, _ := e.svc.AttachEdges(e.ctx); n != 0 {
		t.Fatalf("second attach changed %d edges", n)
	}
}
