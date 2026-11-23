// Command htg-server is the HTG registry service. It is the only process
// that opens the registry's SQLite file.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/heather7532/htg"
	"github.com/heather7532/htg/internal/mac"
	"github.com/heather7532/htg/internal/seed"
	"github.com/heather7532/htg/internal/store"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "htg-server:", err)
		os.Exit(1)
	}
}

func run() error {
	dbPath := flag.String("db", "htg.db", "path to the registry database")
	keyFile := flag.String("mac-key-file", "", `content-MAC key file, lines "current|verify <key-id> <hex key>" (mode 600)`)
	listen := flag.String("listen", "127.0.0.1:8740", "address to listen on (loopback or a named bridge address; never all interfaces)")
	flag.Parse()

	if *keyFile == "" {
		return errors.New("-mac-key-file is required")
	}
	if err := checkListen(*listen); err != nil {
		return err
	}
	keys, err := mac.LoadKeyFile(*keyFile)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	st, err := store.Open(ctx, *dbPath)
	if err != nil {
		return err
	}
	defer st.Close()

	sd, err := seed.Parse(htg.SeedFS)
	if err != nil {
		return err
	}
	res, err := seed.Load(ctx, st, keys, sd)
	if err != nil {
		return err
	}
	slog.Info("seed loaded", "created", len(res.Created), "updated", len(res.Updated),
		"unchanged", len(res.Unchanged), "promoted", len(res.Promoted))
	for _, c := range res.Promoted {
		slog.Warn("seed text differs from a promoted entry; left unchanged", "coord", c)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/health", func(w http.ResponseWriter, r *http.Request) {
		if err := st.DB.PingContext(r.Context()); err != nil {
			http.Error(w, "database unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintln(w, `{"status":"ok"}`)
	})
	srv := &http.Server{Addr: *listen, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(shutdown)
	}()
	slog.Info("listening", "addr", *listen)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// checkListen refuses wildcard addresses: htg-server listens only on
// loopback and the addresses sandboxes use.
func checkListen(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("-listen: %w", err)
	}
	if host == "" {
		return fmt.Errorf("-listen %q: name a host; all interfaces is not allowed", addr)
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsUnspecified() {
		return fmt.Errorf("-listen %q: all interfaces is not allowed", addr)
	}
	return nil
}
