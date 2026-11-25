package registry

import (
	"database/sql"
	"strings"
	"testing"
)

func (e *env) index(who string, q IndexQuery) []string {
	e.t.Helper()
	res, err := e.svc.Index(e.ctx, e.as(who), q)
	if err != nil {
		e.t.Fatalf("index %+v: %v", q, err)
	}
	var out []string
	for _, x := range res.Entries {
		s := x.Coord
		if x.Status != "" {
			s += "(" + x.Status + ")"
		}
		out = append(out, s)
	}
	return out
}

// userIndex drops the system entries every caller sees.
func userIndex(coords []string) string {
	var out []string
	for _, c := range coords {
		if !strings.HasPrefix(c, "registry.") {
			out = append(out, c)
		}
	}
	return strings.Join(out, " ")
}

func TestIndex(t *testing.T) {
	e := searchEnv(t)
	// A SNAPSHOT older than the newest release, and an artifact that is
	// only a SNAPSHOT.
	e.release("heather", "user.heather", "delta", "2.0.0", "delta two")
	e.create("heather", text("user.heather", "delta", "1.5.0-SNAPSHOT", "delta backport"))
	e.create("heather", text("user.heather", "draft", "0.1.0-SNAPSHOT", "just a draft"))
	if err := e.svc.SetStatus(e.ctx, e.as("heather"), "user.heather:beta:1.20.0", Deprecate, "use delta", ""); err != nil {
		t.Fatal(err)
	}
	// alpha 1.0.0 becomes a tombstone.
	req := PurgeRequest{Coord: "user.heather:alpha:1.0.0", Reason: "wrong content"}
	plan, err := e.svc.Purge(e.ctx, e.as("heather"), req)
	if err != nil {
		t.Fatal(err)
	}
	req.Confirm = plan.Digest
	if _, err := e.svc.Purge(e.ctx, e.as("heather"), req); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name string
		q    IndexQuery
		want string
	}{
		{"default", IndexQuery{},
			"finance:gamma:2.0.0 user.heather:alpha:1.2.0-SNAPSHOT user.heather:alpha:1.1.0 user.heather:beta:1.20.0(deprecated) " +
				"user.heather:delta:2.0.0 user.heather:draft:0.1.0-SNAPSHOT user.heather:old:1.0.0"},
		{"all", IndexQuery{All: true},
			"finance:gamma:2.0.0 user.heather:alpha:1.2.0-SNAPSHOT user.heather:alpha:1.1.0 user.heather:beta:1.20.0(deprecated) " +
				"user.heather:delta:2.0.0 user.heather:delta:1.5.0-SNAPSHOT user.heather:draft:0.1.0-SNAPSHOT " +
				"user.heather:old:1.0.0"},
		{"tombstones", IndexQuery{Tombstones: true},
			"finance:gamma:2.0.0 user.heather:alpha:1.2.0-SNAPSHOT user.heather:alpha:1.1.0 user.heather:alpha:1.0.0(purged) " +
				"user.heather:beta:1.20.0(deprecated) user.heather:delta:2.0.0 user.heather:draft:0.1.0-SNAPSHOT " +
				"user.heather:old:1.0.0"},
		{"all with tombstones", IndexQuery{All: true, Tombstones: true},
			"finance:gamma:2.0.0 user.heather:alpha:1.2.0-SNAPSHOT user.heather:alpha:1.1.0 user.heather:alpha:1.0.0(purged) " +
				"user.heather:beta:1.20.0(deprecated) user.heather:delta:2.0.0 user.heather:delta:1.5.0-SNAPSHOT " +
				"user.heather:draft:0.1.0-SNAPSHOT user.heather:old:1.0.0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := e.index("heather", tt.q)
			if g := userIndex(got); g != tt.want {
				t.Fatalf("got  %q\nwant %q", g, tt.want)
			}
		})
	}
	if got := userIndex(e.index("carol", IndexQuery{})); strings.Contains(got, "user.heather") || !strings.Contains(got, "user.carol:secret:1.0.0") {
		t.Fatalf("carol sees %q", got)
	}

	// Paging.
	first, err := e.svc.Index(e.ctx, e.as("heather"), IndexQuery{Limit: 2})
	if err != nil || len(first.Entries) != 2 || first.Next == "" {
		t.Fatalf("page 1: %+v %v", first, err)
	}
	if _, err := e.svc.Index(e.ctx, e.as("heather"), IndexQuery{All: true, Cursor: first.Next}); err == nil {
		t.Fatal("a cursor continued a different query")
	}
	wantCode(t, func() error { _, err := e.svc.Index(e.ctx, e.as("heather"), IndexQuery{Limit: 1001}); return err }(), CodeInvalid)
}

func TestIndexEntryName(t *testing.T) {
	r := &row{group: "g", art: "a", state: "release", status: "active",
		summary: sql.NullString{String: "s", Valid: true}, metadata: sql.NullString{String: `{"name":"Pretty name"}`, Valid: true}}
	e, err := indexEntry(r)
	if err != nil || e.Name != "Pretty name" || e.Summary != "s" || e.Status != "" {
		t.Fatalf("%+v %v", e, err)
	}
	r.metadata = sql.NullString{}
	if e, _ := indexEntry(r); e.Name != "a" {
		t.Fatalf("fallback name: %+v", e)
	}
}
