package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"istando.dev"
	"istando.dev/internal/api"
	"istando.dev/nod"
	"istando.dev/internal/mac"
	"istando.dev/internal/registry"
	"istando.dev/internal/seed"
	"istando.dev/internal/server"
	"istando.dev/internal/store"
)

// serve runs a seeded, unbootstrapped registry with one admin, heather,
// and returns her client.
func serve(t *testing.T) *api.Client {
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
	tok, err := svc.InitAdmin(ctx, "heather")
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(server.New(svc, st.DB.PingContext, slog.New(slog.NewTextHandler(io.Discard, nil))))
	t.Cleanup(ts.Close)
	return &api.Client{BaseURL: ts.URL, Token: tok}
}

// istando runs one command as the client's principal and returns its
// output.
func runCLI(t *testing.T, c *api.Client, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	yes := func(prompt, want string) error { return nil }
	err := (&command{ctx: context.Background(), c: c, out: &out, confirm: yes}).dispatch(args)
	return out.String(), err
}

func must(t *testing.T, c *api.Client, args ...string) string {
	t.Helper()
	out, err := runCLI(t, c, args...)
	if err != nil {
		t.Fatalf("istando %s: %v", strings.Join(args, " "), err)
	}
	return out
}

func TestAdministration(t *testing.T) {
	admin := serve(t)
	must(t, admin, "bootstrap")
	must(t, admin, "principal", "add", "-name", "carol", "-type", "user")
	must(t, admin, "principal", "add", "-name", "helper", "-type", "agent", "-user", "heather")
	agentTok := strings.TrimSpace(must(t, admin, "token", "issue", "helper", "-expires", "24h"))
	if !strings.HasPrefix(agentTok, "ist_") {
		t.Fatalf("token issue printed %q", agentTok)
	}
	carol := &api.Client{BaseURL: admin.BaseURL, Token: strings.TrimSpace(must(t, admin, "token", "issue", "carol"))}
	agent := &api.Client{BaseURL: admin.BaseURL, Token: agentTok}

	must(t, admin, "team", "create", "ops")
	must(t, admin, "team", "set", "ops", "carol", "-role", "maintainer")
	must(t, admin, "group", "assign", "ops", "-team", "ops")

	// An agent's request comes back with the command a person runs.
	snap, err := agent.Create(context.Background(), api.Write{GroupID: "ops", ArtifactID: "runbook", Version: "1.0.0-SNAPSHOT",
		Kind: "text", Summary: "How we deploy.", Body: "steps"})
	if err == nil {
		t.Fatal("heather's agent wrote in ops, which heather isn't on")
	}
	snap, err = carol.Create(context.Background(), api.Write{GroupID: "ops", ArtifactID: "runbook", Version: "1.0.0-SNAPSHOT",
		Kind: "text", Summary: "How we deploy.", Body: "steps"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = runCLI(t, carol, "promote", snap.Coord)
	if err == nil || !strings.Contains(err.Error(), "-rev and -mac") {
		t.Fatalf("promote without a bound: %v", err)
	}
	out := must(t, carol, "promote", snap.Coord, "--rev", "1", "--mac", snap.MAC)
	if out != "released ops:runbook:1.0.0\n" {
		t.Fatalf("promote: %q", out)
	}
	if out = must(t, carol, "search", "deploy"); !strings.Contains(out, "ops:runbook:1.0.0") {
		t.Fatalf("search: %q", out)
	}
	must(t, carol, "yank", "ops:runbook:1.0.0", "-reason", "wrong host")
	must(t, carol, "unyank", "ops:runbook:1.0.0")

	if _, err := runCLI(t, agent, "share", "ops:runbook:1.0.0"); !api.IsCode(err, api.CodeNeedsUser) && !api.IsCode(err, api.CodeNotFound) {
		t.Fatalf("agent share: %v", err)
	}
	if _, err := runCLI(t, carol, "share", "ops:runbook:1.0.0"); !api.IsCode(err, api.CodeForbidden) {
		t.Fatalf("member share: %v", err)
	}
	if out = must(t, admin, "share", "ops:runbook:1.0.0"); out != "shared ops:runbook:1.0.0\n" {
		t.Fatalf("share: %q", out)
	}

	must(t, admin, "principal", "add", "-name", "dan", "-type", "user")
	if out = must(t, admin, "group", "reassign", "ops", "-user", "dan"); !strings.Contains(out, "team ops -> user dan") {
		t.Fatalf("reassign: %q", out)
	}
	if out = must(t, admin, "token", "revoke", "helper"); out != "revoked 1 token(s) of helper\n" {
		t.Fatalf("revoke: %q", out)
	}
	if _, err := agent.ListKinds(context.Background()); !api.IsCode(err, api.CodeUnauthenticated) {
		t.Fatalf("revoked token: %v", err)
	}
	must(t, admin, "principal", "disable", "carol")
	if _, err := runCLI(t, admin, "nope"); err == nil {
		t.Fatal("unknown command")
	}
}

func TestPurge(t *testing.T) {
	admin := serve(t)
	must(t, admin, "bootstrap")
	const leak = "pager pin 4417-otter-9"
	snap, err := admin.Create(context.Background(), api.Write{GroupID: "user.heather", ArtifactID: "notes", Version: "1.0.0-SNAPSHOT",
		Kind: "text", Summary: "Notes.", Body: "call " + leak})
	if err != nil {
		t.Fatal(err)
	}
	must(t, admin, "promote", snap.Coord, "-rev", "1", "-mac", snap.MAC)
	f := filepath.Join(t.TempDir(), "leak")
	if err := os.WriteFile(f, []byte(leak+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out := must(t, admin, "purge", "user.heather:notes:1.0.0", "-reason", "pager pin", "-leaked-file", f)
	if strings.Contains(out, leak) || !strings.Contains(out, "purge   user.heather:notes:1.0.0") || !strings.HasSuffix(out, "purged 2, deleted 0\n") {
		t.Fatalf("purge: %q", out)
	}
	e, err := admin.Get(context.Background(), "user.heather:notes:1.0.0", 0)
	if err != nil || e.Status != "purged" || e.Body != "" {
		t.Fatalf("after purge: %v %+v", err, e)
	}
}

func TestDefaultTokenFile(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("HOME", "/home/x")
	if got := defaultTokenFile(); got != "/home/x/.config/istando/token" {
		t.Fatalf("got %q", got)
	}
	t.Setenv("XDG_CONFIG_HOME", "/cfg")
	if got := defaultTokenFile(); got != "/cfg/istando/token" {
		t.Fatalf("got %q", got)
	}
}

type fakeUnlock struct {
	out    string
	err    error
	reason string
}

func (f *fakeUnlock) Unlock(_ context.Context, name, reason string) ([]byte, error) {
	f.reason = reason
	return []byte(f.out), f.err
}

func TestAdminToken(t *testing.T) {
	ctx := context.Background()
	f := &fakeUnlock{out: "ist_abc\n"}
	if tok, err := adminToken(ctx, f, "istando-admin", "purge"); err != nil || tok != "ist_abc" || f.reason != "istando purge" {
		t.Fatalf("got %q %v (reason %q)", tok, err, f.reason)
	}
	for _, tt := range []struct {
		f    *fakeUnlock
		want string
	}{
		{&fakeUnlock{err: nod.ErrDeclined}, "declined"},
		{&fakeUnlock{err: nod.ErrNoAnswer}, "no answer"},
		{&fakeUnlock{err: nod.ErrUnavailable}, "nod lock istando-admin"},
		{&fakeUnlock{out: "hunter2"}, "not an istando token"},
	} {
		if _, err := adminToken(ctx, tt.f, "istando-admin", "x"); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%+v: %v, want %q", tt.f, err, tt.want)
		}
	}
}
