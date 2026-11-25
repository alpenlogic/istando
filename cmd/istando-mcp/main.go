// Command istando-mcp gives one agent session Istando's MCP tools over
// stdio (SPEC section 11). It is a thin shim: it holds the session's
// agent token and translates each tool call into a REST request to
// istando-server. It never opens the database and caches nothing.
//
//	istando-mcp -server http://127.0.0.1:8740 -token-file ~/.config/istando/agent-token
//
// The token file holds one token and must not be readable by group or
// others. ISTANDO_SERVER, ISTANDO_TOKEN_FILE and ISTANDO_CA_FILE (the
// certificate to trust for an https server) set the defaults.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"istando.dev/internal/api"
	"istando.dev/internal/mcp"
)

// version is the shim's version, reported in serverInfo.
const version = "0.1.0-beta.1"

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "istando-mcp:", err)
		os.Exit(1)
	}
}

func run() error {
	server := flag.String("server", envOr("ISTANDO_SERVER", "http://127.0.0.1:8740"), "istando-server base URL")
	tokenFile := flag.String("token-file", os.Getenv("ISTANDO_TOKEN_FILE"), "file holding the agent token (mode 600)")
	caFile := flag.String("ca-file", os.Getenv("ISTANDO_CA_FILE"), "PEM certificate to trust for an https server")
	flag.Parse()

	token, err := api.ReadTokenFile(*tokenFile)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	hc, err := api.HTTPClient(*caFile, 3*time.Minute) // a Touch ID approval waits up to 2 minutes
	if err != nil {
		return err
	}
	c := &api.Client{BaseURL: *server, Token: token, HTTP: hc}
	return mcp.Serve(ctx, os.Stdin, os.Stdout, c, version)
}

func envOr(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}
