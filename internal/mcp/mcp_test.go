package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"istando.dev"
	"istando.dev/internal/api"
	"istando.dev/internal/mac"
	"istando.dev/internal/registry"
	"istando.dev/internal/seed"
	"istando.dev/internal/server"
	"istando.dev/internal/store"
)

// agentClient serves a bootstrapped registry and returns a client for
// heather's agent, helper.
func agentClient(t *testing.T) *api.Client {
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
	if _, err := svc.InitAdmin(ctx, "heather"); err != nil {
		t.Fatal(err)
	}
	admin, err := svc.PrincipalByName(ctx, "heather")
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.CreatePrincipal(ctx, admin, registry.NewPrincipal{Name: "helper", Type: registry.Agent, User: "heather"}); err != nil {
		t.Fatal(err)
	}
	token, err := svc.IssueToken(ctx, admin, "helper", registry.TokenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Bootstrap(ctx, admin); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(server.New(svc, st.DB.PingContext, slog.New(slog.NewTextHandler(io.Discard, nil))))
	t.Cleanup(ts.Close)
	return &api.Client{BaseURL: ts.URL, Token: token}
}

type reply struct {
	ID     json.RawMessage `json:"id"`
	Result struct {
		ProtocolVersion string `json:"protocolVersion"`
		Tools           []struct {
			Name        string         `json:"name"`
			InputSchema map[string]any `json:"inputSchema"`
		} `json:"tools"`
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	} `json:"result"`
	Error *rpcError `json:"error"`
}

// session sends lines to a fresh server and returns its replies in order.
func session(t *testing.T, c *api.Client, lines ...string) []reply {
	t.Helper()
	var out bytes.Buffer
	if err := Serve(context.Background(), strings.NewReader(strings.Join(lines, "\n")), &out, c, "test"); err != nil {
		t.Fatal(err)
	}
	var replies []reply
	d := json.NewDecoder(&out)
	for d.More() {
		var r reply
		if err := d.Decode(&r); err != nil {
			t.Fatal(err)
		}
		replies = append(replies, r)
	}
	return replies
}

func callLine(id int, name string, args any) string {
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/call",
		"params": map[string]any{"name": name, "arguments": args}})
	return string(b)
}

func TestProtocol(t *testing.T) {
	c := agentClient(t)
	r := session(t, c,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":4,"method":"resources/list"}`,
		`not json`,
		callLine(5, "nope", map[string]any{}),
	)
	if len(r) != 6 {
		t.Fatalf("want 6 replies (the notification gets none), got %d", len(r))
	}
	if r[0].Result.ProtocolVersion != "2025-03-26" {
		t.Fatalf("initialize: %+v", r[0])
	}
	var names []string
	for _, tl := range r[1].Result.Tools {
		names = append(names, tl.Name)
		if tl.InputSchema["type"] != "object" {
			t.Fatalf("%s schema: %v", tl.Name, tl.InputSchema)
		}
	}
	want := "search get_index get resolve list_kinds create_snapshot update_snapshot delete_snapshot promote deprecate yank unyank tag untag relate unrelate set_name alias unalias"
	if strings.Join(names, " ") != want {
		t.Fatalf("tools: %v", names)
	}
	if r[2].Error != nil || r[3].Error.Code != errMethodNotFound || r[4].Error.Code != errParse || r[5].Error.Code != errInvalidParams {
		t.Fatalf("errors: %+v %+v %+v %+v", r[2].Error, r[3].Error, r[4].Error, r[5].Error)
	}
}

func TestTools(t *testing.T) {
	c := agentClient(t)
	w := map[string]any{"groupId": "user.heather", "artifactId": "notes", "version": "1.0.0-SNAPSHOT", "kind": "text", "summary": "Notes.", "body": "first"}
	upd := map[string]any{"coord": "user.heather:notes:1.0.0-SNAPSHOT", "baseRev": 1}
	for k, v := range w {
		upd[k] = v
	}
	upd["body"] = "second"
	r := session(t, c,
		callLine(1, "list_kinds", nil),
		callLine(2, "create_snapshot", w),
		callLine(3, "update_snapshot", upd),
		callLine(4, "get", map[string]any{"coord": "user.heather:notes:1.0.0-SNAPSHOT"}),
		callLine(5, "promote", map[string]any{"coord": "user.heather:notes:1.0.0-SNAPSHOT"}),
		callLine(6, "get", map[string]any{"coord": "user.heather:notes:1.0.0-SNAPSHOT", "depht": 2}),
		callLine(7, "get", map[string]any{"coord": "user.heather:missing:1.0.0"}),
		callLine(8, "get_index", map[string]any{"all": true}),
	)
	text := func(i int) string { return r[i].Result.Content[0].Text }
	for i := 0; i < 4; i++ {
		if r[i].Error != nil || r[i].Result.IsError {
			t.Fatalf("call %d: %+v %s", i+1, r[i].Error, text(i))
		}
	}
	var got api.Entry
	if err := json.Unmarshal([]byte(text(3)), &got); err != nil || got.Body != "second" || got.Rev != 2 {
		t.Fatalf("get: %v %s", err, text(3))
	}
	var e api.Error
	if err := json.Unmarshal([]byte(text(4)), &e); err != nil || !r[4].Result.IsError || e.Code != api.CodeNeedsUser ||
		e.NeedsUser == nil || !strings.HasPrefix(e.NeedsUser.Command, "istando promote user.heather:notes:1.0.0-SNAPSHOT --rev 2 --mac ") {
		t.Fatalf("promote: %v %s", err, text(4))
	}
	if !r[5].Result.IsError || !strings.Contains(text(5), "depht") {
		t.Fatalf("misspelt argument: %s", text(5))
	}
	if !r[6].Result.IsError || !strings.Contains(text(6), `"not-found"`) {
		t.Fatalf("missing: %s", text(6))
	}
	var idx api.Index
	if err := json.Unmarshal([]byte(text(7)), &idx); err != nil || r[7].Result.IsError ||
		!slices.ContainsFunc(idx.Entries, func(e api.IndexEntry) bool {
			return e.Coord == "user.heather:notes:1.0.0-SNAPSHOT" && e.Name == "notes" && e.Summary == "Notes."
		}) {
		t.Fatalf("get_index: %v %s", err, text(7))
	}
}

func TestUnavailable(t *testing.T) {
	r := session(t, &api.Client{BaseURL: "http://127.0.0.1:1", Token: "ist_x"}, callLine(1, "list_kinds", nil))
	if !r[0].Result.IsError || !strings.Contains(r[0].Result.Content[0].Text, "unavailable") {
		t.Fatalf("server down: %+v", r[0])
	}
}

// Review follow-ups (milestone 6).
func TestFraming(t *testing.T) {
	c := agentClient(t)
	r := session(t, c,
		`[{"jsonrpc":"2.0","id":1,"method":"ping"}]`,
		`{"id":2,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"get","arguments":["x"]}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"get","arguments":{"coord":"a:b:1.0.0","depth":"2"}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/list"}`,
	)
	if r[0].Error == nil || r[0].Error.Code != errInvalidRequest || r[1].Error == nil || r[1].Error.Code != errInvalidRequest {
		t.Fatalf("batch / missing jsonrpc: %+v %+v", r[0].Error, r[1].Error)
	}
	if !strings.Contains(r[2].Result.Content[0].Text, "arguments must be an object") {
		t.Fatalf("array arguments: %s", r[2].Result.Content[0].Text)
	}
	if !strings.Contains(r[3].Result.Content[0].Text, "depth must be an integer") {
		t.Fatalf("wrong type: %s", r[3].Result.Content[0].Text)
	}
	var b bytes.Buffer
	json.NewEncoder(&b).Encode(r[4].Result.Tools)
	if !strings.Contains(b.String(), `"name":"get"`) {
		t.Fatal("tools/list")
	}
}
