// Package mcp is istando-mcp's protocol side: an MCP server over stdio
// (newline-delimited JSON-RPC 2.0) whose tools are istando-server's REST
// routes, one to one (SPEC section 11). It holds one agent's client and
// nothing else: no database, and no cache, so a purge or yank shows on
// the next call. Requests run one at a time, in order: a slow call holds
// up the next one, and notifications/cancelled is ignored. That suits one
// agent session.
package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"istando.dev/internal/api"
)

// ProtocolVersion is the MCP revision this server speaks when the client
// asks for one it doesn't know.
const ProtocolVersion = "2025-06-18"

var knownVersions = map[string]bool{"2024-11-05": true, "2025-03-26": true, "2025-06-18": true}

// maxLine bounds one JSON-RPC message: a write's largest body plus room.
const maxLine = 4 << 20

type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// JSON-RPC error codes.
const (
	errParse          = -32700
	errInvalidRequest = -32600
	errMethodNotFound = -32601
	errInvalidParams  = -32602
)

// Serve answers MCP messages from r on w until r ends or ctx is done.
// Requests are handled one at a time, in order.
func Serve(ctx context.Context, r io.Reader, w io.Writer, c *api.Client, version string) error {
	in := bufio.NewReaderSize(r, 64<<10)
	out := json.NewEncoder(w)
	for ctx.Err() == nil {
		line, err := readLine(in)
		if errors.Is(err, errTooLarge) {
			if err := out.Encode(&response{JSONRPC: "2.0", ID: json.RawMessage("null"),
				Error: &rpcError{errInvalidRequest, fmt.Sprintf("message over %d bytes", maxLine)}}); err != nil {
				return err
			}
			continue
		}
		if errors.Is(err, io.EOF) && len(line) == 0 {
			return nil
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		resp := handle(ctx, line, c, version)
		if resp == nil {
			continue // a notification
		}
		if err := out.Encode(resp); err != nil {
			return err
		}
	}
	return ctx.Err()
}

var errTooLarge = errors.New("message too large")

// readLine reads one message. An oversized one is skipped to its end and
// reported as errTooLarge; a last line without a newline comes back with
// io.EOF.
func readLine(in *bufio.Reader) ([]byte, error) {
	var line []byte
	for {
		chunk, err := in.ReadSlice('\n')
		line = append(line, chunk...)
		if len(line) > maxLine {
			for errors.Is(err, bufio.ErrBufferFull) {
				_, err = in.ReadSlice('\n')
			}
			return nil, errTooLarge
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return line, err
		}
	}
}

func handle(ctx context.Context, line []byte, c *api.Client, version string) *response {
	if t := bytes.TrimSpace(line); len(t) > 0 && t[0] == '[' {
		return &response{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{errInvalidRequest, "batches are not supported"}}
	}
	var req request
	if err := json.Unmarshal(line, &req); err != nil {
		return &response{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{errParse, "parse error"}}
	}
	if req.JSONRPC != "2.0" {
		id := req.ID
		if len(id) == 0 {
			id = json.RawMessage("null")
		}
		return &response{JSONRPC: "2.0", ID: id, Error: &rpcError{errInvalidRequest, `want "jsonrpc": "2.0"`}}
	}
	if len(req.ID) == 0 {
		return nil // notifications (initialized, cancelled) need no answer
	}
	resp := &response{JSONRPC: "2.0", ID: req.ID}
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		json.Unmarshal(req.Params, &p)
		v := p.ProtocolVersion
		if !knownVersions[v] {
			v = ProtocolVersion
		}
		resp.Result = map[string]any{
			"protocolVersion": v,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "istando", "version": version},
			"instructions":    instructions,
		}
	case "ping":
		resp.Result = map[string]any{}
	case "tools/list":
		list := make([]map[string]any, 0, len(tools))
		for _, t := range tools {
			entry := map[string]any{"name": t.name, "description": t.desc, "inputSchema": t.schema}
			if t.hints != nil {
				entry["annotations"] = t.hints
			}
			list = append(list, entry)
		}
		resp.Result = map[string]any{"tools": list}
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			resp.Error = &rpcError{errInvalidParams, "params: " + err.Error()}
			break
		}
		t, ok := toolByName[p.Name]
		if !ok {
			resp.Error = &rpcError{errInvalidParams, "no tool named " + p.Name}
			break
		}
		resp.Result = call(ctx, t, c, p.Arguments)
	default:
		resp.Error = &rpcError{errMethodNotFound, "method not found: " + req.Method}
	}
	return resp
}

// call runs a tool. Every outcome is a tool result, so the agent reads
// refusals (validation issues, needs-user commands) as data.
func call(ctx context.Context, t *tool, c *api.Client, args json.RawMessage) map[string]any {
	if len(args) == 0 || string(args) == "null" {
		args = json.RawMessage("{}")
	}
	out, err := t.run(ctx, c, args)
	if err != nil {
		var e *api.Error
		if !errors.As(err, &e) {
			e = &api.Error{Code: "unavailable", Message: "istando-server: " + err.Error()}
		}
		return result(e, true)
	}
	if out == nil {
		out = map[string]any{"ok": true}
	}
	return result(out, false)
}

func result(v any, isError bool) map[string]any {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		b = []byte(fmt.Sprintf(`{"code":"internal","message":%q}`, err.Error()))
		isError = true
	}
	return map[string]any{"content": []map[string]any{{"type": "text", "text": string(b)}}, "isError": isError}
}

// decode reads tool arguments strictly: a misspelt field is an error the
// agent sees, not a silently dropped value.
func decode(args json.RawMessage, v any) error {
	if t := bytes.TrimSpace(args); len(t) == 0 || t[0] != '{' {
		return &api.Error{Code: api.CodeBadRequest, Message: "arguments must be an object"}
	}
	d := json.NewDecoder(bytes.NewReader(args))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		var te *json.UnmarshalTypeError
		if errors.As(err, &te) {
			return &api.Error{Code: api.CodeBadRequest, Message: fmt.Sprintf("arguments: %s must be %s", te.Field, jsonType(te.Type.Kind().String()))}
		}
		return &api.Error{Code: api.CodeBadRequest, Message: "arguments: " + err.Error()}
	}
	return nil
}

// jsonType names a Go kind the way a JSON Schema does.
func jsonType(kind string) string {
	switch {
	case strings.HasPrefix(kind, "int"), strings.HasPrefix(kind, "uint"):
		return "an integer"
	case kind == "bool":
		return "a boolean"
	case kind == "slice":
		return "an array"
	case kind == "map", kind == "struct":
		return "an object"
	}
	return "a " + kind
}

const instructions = `Istando is a registry of reusable entries (tasks, prompts, schemas, services, agents, …) addressed as groupId:artifactId:version.
- Find with search, read with get (it brings the entry's neighborhood), and resolve dependencies with resolve.
- Write SNAPSHOTs with create_snapshot and update_snapshot (pass the rev you read as baseRev). list_kinds says what kinds exist.
- You never release on your own: promote and delete_snapshot return needs-user with the exact command for your user to run. Pass that on; don't retry.
- A refusal comes back as JSON with a code, a message and any validation issues. Fix the issues it names; don't work around the rules.`
