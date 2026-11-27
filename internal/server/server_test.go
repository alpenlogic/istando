package server

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"io"
	"istando.dev/nod"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"istando.dev"
	"istando.dev/internal/api"
	"istando.dev/internal/mac"
	"istando.dev/internal/registry"
	"istando.dev/internal/seed"
	"istando.dev/internal/store"
)

type env struct {
	t       *testing.T
	ctx     context.Context
	url     string
	heather *api.Client // admin, a person
	helper  *api.Client // heather's agent
	svc     *registry.Service
}

// newEnv serves a bootstrapped registry with an admin (heather) and her
// agent (helper), each with a token.
func newEnv(t *testing.T) *env {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "istando.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	keys, err := mac.NewKeyring("k1", bytes.Repeat([]byte("k"), 32))
	if err != nil {
		t.Fatal(err)
	}
	sd, err := seed.Parse(istando.SeedFS)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := seed.Load(ctx, st, keys, sd); err != nil {
		t.Fatal(err)
	}
	svc := registry.New(st, keys, sd.Envelope, seed.ReservedKinds)
	adminToken, err := svc.InitAdmin(ctx, "heather")
	if err != nil {
		t.Fatal(err)
	}
	admin, err := svc.PrincipalByName(ctx, "heather")
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.CreatePrincipal(ctx, admin, registry.NewPrincipal{Name: "helper", Type: registry.Agent, User: "heather"}); err != nil {
		t.Fatal(err)
	}
	agentToken, err := svc.IssueToken(ctx, admin, "helper", registry.TokenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Bootstrap(ctx, admin); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(New(svc, st.DB.PingContext, slog.New(slog.NewTextHandler(io.Discard, nil))))
	t.Cleanup(ts.Close)
	return &env{t: t, ctx: ctx, url: ts.URL, svc: svc,
		heather: &api.Client{BaseURL: ts.URL, Token: adminToken},
		helper:  &api.Client{BaseURL: ts.URL, Token: agentToken}}
}

func wantCode(t *testing.T, err error, code string) *api.Error {
	t.Helper()
	e, ok := err.(*api.Error)
	if !ok || e.Code != code {
		t.Fatalf("got %v, want %s", err, code)
	}
	return e
}

// raw sends a request without the client, for what the client never sends.
func (e *env) raw(method, path, token, body string) (int, *api.Error) {
	e.t.Helper()
	req, err := http.NewRequest(method, e.url+path, strings.NewReader(body))
	if err != nil {
		e.t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	out := &api.Error{}
	json.NewDecoder(resp.Body).Decode(out)
	return resp.StatusCode, out
}

func TestAuth(t *testing.T) {
	e := newEnv(t)
	if err := (&api.Client{BaseURL: e.url}).Health(e.ctx); err != nil {
		t.Fatalf("health needs no token: %v", err)
	}
	_, err := (&api.Client{BaseURL: e.url}).ListKinds(e.ctx)
	wantCode(t, err, api.CodeUnauthenticated)
	_, err = (&api.Client{BaseURL: e.url, Token: "ist_not-a-token"}).ListKinds(e.ctx)
	wantCode(t, err, api.CodeUnauthenticated)
	if status, _ := e.raw("GET", "/v1/kinds", "ist_x", ""); status != http.StatusUnauthorized {
		t.Fatalf("bad token: %d", status)
	}
	if status, body := e.raw("GET", "/v1/nope", e.helper.Token, ""); status != http.StatusNotFound || body.Code != api.CodeNotFound {
		t.Fatalf("unknown route: %d %+v", status, body)
	}
}

func TestLifecycle(t *testing.T) {
	e := newEnv(t)
	ctx := e.ctx

	kinds, err := e.helper.ListKinds(ctx)
	if err != nil || len(kinds.Kinds) == 0 {
		t.Fatalf("list kinds: %v %+v", err, kinds)
	}

	w := api.Write{GroupID: "user.heather", ArtifactID: "notes", Version: "1.0.0-SNAPSHOT", Kind: "text", Summary: "Notes.", Body: "first"}
	snap, err := e.helper.Create(ctx, w)
	if err != nil {
		t.Fatal(err)
	}
	w.Body = "second"
	wantCode(t, func() error { _, err := e.helper.Update(ctx, snap.Coord, api.Update{Write: w}); return err }(), api.CodeBadRequest)
	if snap, err = e.helper.Update(ctx, snap.Coord, api.Update{BaseRev: snap.Rev, Write: w}); err != nil {
		t.Fatal(err)
	}
	got, err := e.helper.Get(ctx, snap.Coord, 0)
	if err != nil || got.Body != "second" || got.Rev != 2 {
		t.Fatalf("get: %v %+v", err, got)
	}
	if status, body := e.raw("POST", "/v1/entries", e.helper.Token, `{"groupId":"user.heather","artifact":"x"}`); status != http.StatusBadRequest {
		t.Fatalf("unknown field: %d %+v", status, body)
	}
	bad := w
	bad.ArtifactID = "leaky"
	bad.Body = "token ghp_" + strings.Repeat("a", 36)
	if err := wantCode(t, func() error { _, err := e.helper.Create(ctx, bad); return err }(), api.CodeInvalid); len(err.Issues) == 0 {
		t.Fatalf("invalid carries its issues: %+v", err)
	}

	// The agent asks; the person confirms with the revision and MAC.
	ne := wantCode(t, func() error { _, err := e.helper.Promote(ctx, snap.Coord, api.Bound{}); return err }(), api.CodeNeedsUser)
	if ne.NeedsUser == nil || ne.NeedsUser.Rev != snap.Rev || !strings.HasPrefix(ne.NeedsUser.Command, "istando promote ") {
		t.Fatalf("needs user: %+v", ne.NeedsUser)
	}
	pr, err := e.heather.Promote(ctx, snap.Coord, api.Bound{Rev: ne.NeedsUser.Rev, MAC: ne.NeedsUser.MAC})
	if err != nil || pr.Coord != "user.heather:notes:1.0.0" {
		t.Fatalf("promote: %v %+v", err, pr)
	}

	if err := e.helper.Tag(ctx, pr.Coord, []string{"stable"}); err != nil {
		t.Fatal(err)
	}
	res, err := e.helper.Search(ctx, api.Query{TagsAll: []string{"stable"}})
	if err != nil || len(res.Hits) != 1 || res.Hits[0].Coord != pr.Coord {
		t.Fatalf("search: %v %+v", err, res)
	}
	if err := e.helper.Untag(ctx, pr.Coord, []string{"stable"}); err != nil {
		t.Fatal(err)
	}

	other, err := e.helper.Create(ctx, api.Write{GroupID: "user.heather", ArtifactID: "other", Version: "1.0.0-SNAPSHOT", Kind: "text", Summary: "Other.", Body: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.helper.Relate(ctx, "user.heather:notes", "related-to", other.Coord); err != nil {
		t.Fatal(err)
	}
	if got, err = e.helper.Get(ctx, "user.heather:notes:1.x", 1); err != nil || got.ResolvedFrom != "user.heather:notes:1.x" || len(got.Neighbors) != 1 {
		t.Fatalf("get floating: %v %+v", err, got)
	}
	if err := e.helper.Unrelate(ctx, "user.heather:notes", "related-to", other.Coord); err != nil {
		t.Fatal(err)
	}

	r, err := e.helper.Resolve(ctx, pr.Coord, false)
	if err != nil || r.Root != pr.Coord || len(r.Entries) != 1 {
		t.Fatalf("resolve: %v %+v", err, r)
	}

	if err := e.helper.Deprecate(ctx, pr.Coord, "use the wiki", ""); err != nil {
		t.Fatal(err)
	}
	if err := e.helper.Yank(ctx, pr.Coord, "wrong numbers"); err != nil {
		t.Fatal(err)
	}
	wantCode(t, e.helper.Yank(ctx, pr.Coord, "again"), api.CodeConflict)
	if err := e.helper.Unyank(ctx, pr.Coord); err != nil {
		t.Fatal(err)
	}
	if got, err = e.helper.Get(ctx, pr.Coord, 0); err != nil || got.Status != "deprecated" || got.StatusReason != "use the wiki" {
		t.Fatalf("after unyank: %v %+v", err, got)
	}

	ne = wantCode(t, func() error { _, err := e.helper.Delete(ctx, other.Coord, api.Bound{}); return err }(), api.CodeNeedsUser)
	del, err := e.heather.Delete(ctx, other.Coord, api.Bound{Rev: ne.NeedsUser.Rev, MAC: ne.NeedsUser.MAC})
	if err != nil || del.Coord != other.Coord {
		t.Fatalf("delete: %v %+v", err, del)
	}
	wantCode(t, func() error { _, err := e.helper.Get(ctx, other.Coord, 0); return err }(), api.CodeNotFound)
	if status, _ := e.raw("GET", "/v1/entries/"+other.Coord+"?depth=x", e.helper.Token, ""); status != http.StatusBadRequest {
		t.Fatalf("bad depth: %d", status)
	}
}

// Review follow-ups (milestone 6): REST callers other than the Go client.
func TestRawCallers(t *testing.T) {
	e := newEnv(t)
	if status, body := e.raw("GET", "/v1/kinds", "", ""); status != http.StatusUnauthorized || body.Code != api.CodeUnauthenticated {
		t.Fatalf("no token: %d %+v", status, body)
	}
	req, _ := http.NewRequest("GET", e.url+"/v1/kinds", nil)
	req.Header.Set("Authorization", "bearer "+e.helper.Token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("lowercase scheme: %v %v", err, resp.Status)
	}
	resp.Body.Close()

	w := api.Write{GroupID: "user.heather", ArtifactID: "notes", Version: "1.0.0-SNAPSHOT", Kind: "text", Summary: "Notes.", Body: "x"}
	snap, err := e.heather.Create(e.ctx, w)
	if err != nil {
		t.Fatal(err)
	}
	rel, err := e.heather.Promote(e.ctx, snap.Coord, api.Bound{Rev: snap.Rev, MAC: snap.MAC})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.heather.Yank(e.ctx, rel.Coord, "oops"); err != nil {
		t.Fatal(err)
	}
	if status, body := e.raw("POST", "/v1/entries/"+rel.Coord+"/unyank", e.heather.Token, ""); status != http.StatusOK {
		t.Fatalf("unyank with no body: %d %+v", status, body)
	}
}

// With no key enrolled, the client reports none (the server answers {}).
func TestApproverNone(t *testing.T) {
	e := newEnv(t)
	k, err := e.helper.Approver(context.Background())
	if err != nil || k != nil {
		t.Fatalf("got %+v %v", k, err)
	}
}

// sheet answers like the nod helper with a software key.
type sheet struct {
	key    *ecdsa.PrivateKey
	answer error
	asked  []nod.Request
}

func (f *sheet) Ask(_ context.Context, req nod.Request) (*nod.Approval, error) {
	f.asked = append(f.asked, req)
	if f.answer != nil {
		return nil, f.answer
	}
	raw, _ := req.Marshal()
	sum := sha256.Sum256(raw)
	sig, err := ecdsa.SignASN1(rand.Reader, f.key, sum[:])
	return &nod.Approval{Request: raw, Signature: sig}, err
}

// Once heather has enrolled a key, her token's person-only actions need
// the sheet; reads and routine writes don't.
func TestPersonActionsNeedTouchID(t *testing.T) {
	e := newEnv(t)
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	f := &sheet{key: k}
	e.svc.SetApprover(f)

	snap, err := e.heather.Create(e.ctx, api.Write{GroupID: "user.heather", ArtifactID: "n", Version: "1.0.0-SNAPSHOT", Kind: "text", Summary: "N.", Body: "x"})
	if err != nil {
		t.Fatal(err)
	}
	// No key yet: as before, no sheet.
	if _, err := e.heather.Promote(e.ctx, snap.Coord, api.Bound{Rev: snap.Rev, MAC: snap.MAC}); err != nil {
		t.Fatal(err)
	}
	if len(f.asked) != 0 {
		t.Fatal("asked without a key")
	}
	if _, err := e.heather.EnrollApprover(e.ctx, (&nod.PublicKey{Key: &k.PublicKey}).String()); err != nil {
		t.Fatal(err)
	}

	s2, err := e.heather.Create(e.ctx, api.Write{GroupID: "user.heather", ArtifactID: "m", Version: "1.0.0-SNAPSHOT", Kind: "text", Summary: "M.", Body: "y"})
	if err != nil {
		t.Fatal(err)
	}
	if len(f.asked) != 0 {
		t.Fatal("a routine write asked")
	}
	f.answer = nod.ErrDeclined
	_, err = e.heather.Promote(e.ctx, s2.Coord, api.Bound{Rev: s2.Rev, MAC: s2.MAC})
	wantCode(t, err, api.CodeDeclined)
	f.answer = nil
	if _, err := e.heather.Promote(e.ctx, s2.Coord, api.Bound{Rev: s2.Rev, MAC: s2.MAC}); err != nil {
		t.Fatal(err)
	}
	q := f.asked[len(f.asked)-1]
	if q.Requester != "" || q.Action != "promote" || q.Subject != "user.heather:m to 1.0.0.RELEASE" {
		t.Fatalf("request: %+v", q)
	}
	if _, err := e.heather.IssueToken(e.ctx, "helper", api.TokenRequest{}); err != nil {
		t.Fatal(err)
	}
	if q := f.asked[len(f.asked)-1]; q.Action != "issue a token for" || q.Subject != "helper" {
		t.Fatalf("token request: %+v", q)
	}
	// Fails closed when the sheet can't be shown.
	f.answer = nod.ErrUnavailable
	_, err = e.heather.IssueToken(e.ctx, "helper", api.TokenRequest{})
	wantCode(t, err, api.CodeConflict)
	n := len(f.asked)
	if _, err := e.heather.Search(e.ctx, api.Query{}); err != nil || len(f.asked) != n {
		t.Fatalf("search asked: %v", err)
	}
}

// Search tools from before the current-versions default still send
// includeSnapshots; it is ignored, not refused.
func TestSearchIgnoresIncludeSnapshots(t *testing.T) {
	e := newEnv(t)
	if _, err := e.helper.Search(e.ctx, api.Query{IncludeSnapshots: true}); err != nil {
		t.Fatal(err)
	}
}
