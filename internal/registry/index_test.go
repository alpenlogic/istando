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
	// epsilon's newest release is deprecated; beta's only one is.
	e.release("heather", "user.heather", "epsilon", "1.0.0", "epsilon one")
	e.release("heather", "user.heather", "epsilon", "1.1.0", "epsilon two")
	for _, c := range []string{"user.heather:beta:1.20.0", "user.heather:epsilon:1.1.0"} {
		if err := e.svc.SetStatus(e.ctx, e.as("heather"), c, Deprecate, "use delta", ""); err != nil {
			t.Fatal(err)
		}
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

	const (
		gamma  = "finance:gamma:2.0.0 "
		alpha  = "user.heather:alpha:1.2.0-SNAPSHOT user.heather:alpha:1.1.0 "
		alpha0 = "user.heather:alpha:1.0.0(purged) "
		beta   = "user.heather:beta:1.20.0(deprecated) "
		delta  = "user.heather:delta:2.0.0 "
		delta1 = "user.heather:delta:1.5.0-SNAPSHOT "
		draft  = "user.heather:draft:0.1.0-SNAPSHOT "
		eps1   = "user.heather:epsilon:1.1.0(deprecated) "
		eps0   = "user.heather:epsilon:1.0.0 "
		old    = "user.heather:old:1.0.0 "
	)
	tests := []struct {
		name string
		q    IndexQuery
		want string
	}{
		// Deprecated versions are left out: epsilon falls back to 1.0.0.
		{"default", IndexQuery{}, gamma + alpha + delta + draft + eps0 + old},
		// all is everything not yanked: deprecated versions too.
		{"all", IndexQuery{All: true}, gamma + alpha + beta + delta + delta1 + draft + eps1 + eps0 + old},
		{"tombstones", IndexQuery{Tombstones: true}, gamma + alpha + alpha0 + delta + draft + eps0 + old},
		{"all with tombstones", IndexQuery{All: true, Tombstones: true}, gamma + alpha + alpha0 + beta + delta + delta1 + draft + eps1 + eps0 + old},
		{"all, active only", IndexQuery{All: true, Status: "active"}, gamma + alpha + delta + delta1 + draft + eps0 + old},
		{"deprecated", IndexQuery{Status: "deprecated"}, beta + eps1},
		{"any status", IndexQuery{Status: "any"}, gamma + alpha + beta + delta + draft + eps1 + old},
		{"any status, all", IndexQuery{Status: "any", All: true}, gamma + alpha + beta + delta + delta1 + draft + eps1 + eps0 + old},
		{"group subtree", IndexQuery{GroupID: "finance.*"}, gamma},
		{"artifact glob", IndexQuery{ArtifactID: "al*", Tombstones: true}, alpha + alpha0},
		{"kind", IndexQuery{Kind: []string{"text"}, ArtifactID: "d*"}, delta + draft},
		{"text", IndexQuery{Text: "delta"}, delta},
		// The text only an older SNAPSHOT has is not current.
		{"text on an old version", IndexQuery{Text: "backport"}, ""},
		{"text on an old version, all", IndexQuery{Text: "backport", All: true}, delta1},
		{"text and tombstones", IndexQuery{Text: "alpha", Tombstones: true}, alpha},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := e.index("heather", tt.q)
			if g, w := userIndex(got), strings.TrimSpace(tt.want); g != w {
				t.Fatalf("got  %q\nwant %q", g, w)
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
	e, err := indexEntry(r, "", nil)
	if err != nil || e.Name != "Pretty name" || e.Summary != "s" || e.Status != "" {
		t.Fatalf("%+v %v", e, err)
	}
	r.metadata = sql.NullString{}
	if e, _ := indexEntry(r, "", nil); e.Name != "a" {
		t.Fatalf("fallback name: %+v", e)
	}
}
