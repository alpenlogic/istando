// Command istando-server is the Istando registry service. It is the only process
// that opens the registry's SQLite file.
//
// With no command it serves. The commands below work on the file directly,
// for setup and for confirming what agents ask for until the istando CLI
// talks to the server. Whoever can open the file is effectively an admin
// (SPEC section 6), so -as records who acted; it is not a credential.
//
//	init-admin NAME                         create the first admin, print its token
//	add-principal -as ADMIN -name N -type user|agent|system [-admin] [-user U] [-grants g1,g2]
//	issue-token -as ADMIN [-expires 720h] NAME
//	bootstrap -as ADMIN                     release the built-in kinds and relations
//	promote -as USER -rev N -mac M COORD    confirm a promotion an agent asked for
//	delete -as USER -rev N -mac M COORD     confirm a SNAPSHOT delete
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
	"strings"
	"syscall"
	"time"

	"istando.dev"
	"istando.dev/internal/mac"
	"istando.dev/internal/registry"
	"istando.dev/internal/seed"
	"istando.dev/internal/store"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "istando-server:", err)
		os.Exit(1)
	}
}

func run() error {
	dbPath := flag.String("db", "istando.db", "path to the registry database")
	keyFile := flag.String("mac-key-file", "", `content-MAC key file, lines "current|verify <key-id> <hex key>" (mode 600)`)
	listen := flag.String("listen", "127.0.0.1:8740", "address to listen on (loopback or a named bridge address; never all interfaces)")
	flag.Parse()

	if *keyFile == "" {
		return errors.New("-mac-key-file is required")
	}
	serving := flag.NArg() == 0
	if serving {
		if err := checkListen(*listen); err != nil {
			return err
		}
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

	sd, err := seed.Parse(istando.SeedFS)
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
	svc := registry.New(st, keys, sd.Envelope, seed.ReservedKinds)
	if !serving {
		return command(ctx, svc, flag.Args())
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

// checkListen refuses wildcard addresses: istando-server listens only on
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

// command runs one offline command (see the package comment).
func command(ctx context.Context, svc *registry.Service, args []string) error {
	name, args := args[0], args[1:]
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	as := fs.String("as", "", "the person acting (a user name)")
	rev := fs.Int64("rev", 0, "the SNAPSHOT revision being confirmed")
	sum := fs.String("mac", "", "the content MAC being confirmed")
	pName := fs.String("name", "", "principal name")
	pType := fs.String("type", "", "user, agent or system")
	admin := fs.Bool("admin", false, "make the user an admin")
	user := fs.String("user", "", "the user an agent belongs to")
	grants := fs.String("grants", "", "comma-separated grants, e.g. generate:toml,write:gen")
	expires := fs.Duration("expires", 0, "token lifetime (0 = no expiry)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	actor := func() (*registry.Principal, error) {
		if *as == "" {
			return nil, errors.New(name + ": -as is required")
		}
		return svc.PrincipalByName(ctx, *as)
	}
	arg := func() (string, error) {
		if fs.NArg() != 1 {
			return "", fmt.Errorf("%s: want exactly one argument", name)
		}
		return fs.Arg(0), nil
	}
	switch name {
	case "init-admin":
		n, err := arg()
		if err != nil {
			return err
		}
		tok, err := svc.InitAdmin(ctx, n)
		if err != nil {
			return err
		}
		fmt.Println(tok)
		return nil
	case "add-principal":
		p, err := actor()
		if err != nil {
			return err
		}
		np := registry.NewPrincipal{Name: *pName, Type: *pType, Admin: *admin, User: *user}
		if *grants != "" {
			np.Grants = strings.Split(*grants, ",")
		}
		return svc.CreatePrincipal(ctx, p, np)
	case "issue-token":
		p, err := actor()
		if err != nil {
			return err
		}
		n, err := arg()
		if err != nil {
			return err
		}
		var exp *time.Time
		if *expires > 0 {
			t := time.Now().Add(*expires)
			exp = &t
		}
		tok, err := svc.IssueToken(ctx, p, n, exp)
		if err != nil {
			return err
		}
		fmt.Println(tok)
		return nil
	case "bootstrap":
		p, err := actor()
		if err != nil {
			return err
		}
		released, err := svc.Bootstrap(ctx, p)
		if err != nil {
			return err
		}
		fmt.Printf("released %d built-in kinds and relations\n", len(released))
		return nil
	case "promote", "delete":
		p, err := actor()
		if err != nil {
			return err
		}
		coord, err := arg()
		if err != nil {
			return err
		}
		b := registry.Bound{Rev: *rev, MAC: *sum}
		if name == "promote" {
			out, err := svc.Promote(ctx, p, coord, b)
			if err != nil {
				return err
			}
			fmt.Println("released", out.Coord)
			return nil
		}
		out, err := svc.Delete(ctx, p, coord, b)
		if err != nil {
			return err
		}
		fmt.Println("deleted", out.Coord)
		for _, d := range out.Dependents {
			fmt.Println("  now dangling from", d)
		}
		return nil
	}
	return fmt.Errorf("unknown command %q", name)
}
