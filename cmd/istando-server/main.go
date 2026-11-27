// Command istando-server is the Istando registry service. It is the only process
// that opens the registry's SQLite file.
//
// With no command it serves the REST API (package api lists the routes);
// people use the istando CLI against it. The commands below work on the
// file directly: init-admin creates the first admin before any token
// exists, and the rest are for recovery when the server can't run.
// Whoever can open the file is effectively an admin (SPEC section 6), so
// -as records who acted; it is not a credential.
//
//	init-admin NAME                         create the first admin, print its token
//	add-principal -as ADMIN -name N -type user|agent|system [-admin] [-user U] [-grants g1,g2]
//	issue-token -as ADMIN [-expires 720h] NAME
//	bootstrap -as ADMIN                     release the built-in kinds and relations
//	promote -as USER -rev N -mac M COORD    confirm a promotion an agent asked for
//	delete -as USER -rev N -mac M COORD     confirm a SNAPSHOT delete
//	approver-reset USER                     remove a user's Touch ID approval key (lost Mac)
//
// With -approve-helper, an agent's promote or delete that needs its user
// shows the Touch ID sheet (nod) on this Mac instead, when the user has
// enrolled a key. The server must run in the user's GUI session (a
// LaunchAgent) for the sheet to appear.
package main

import (
	"context"
	"crypto/tls"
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
	"istando.dev/internal/server"
	"istando.dev/internal/store"
	"istando.dev/nod"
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
	var listen listenFlag
	flag.Var(&listen, "listen", "IP:port to serve on; repeat for more (default 127.0.0.1:8740). Non-loopback addresses need TLS")
	certFile := flag.String("tls-cert", "", "TLS certificate (PEM) for non-loopback listeners")
	tlsKeyFile := flag.String("tls-key", "", "TLS private key (PEM) for non-loopback listeners")
	approveHelper := flag.String("approve-helper", "", "path to the nod helper; turns on Touch ID approvals")
	approveLabel := flag.String("approve-label", "default", "which nod key the helper signs with")
	flag.Parse()

	if *keyFile == "" {
		return errors.New("-mac-key-file is required")
	}
	serving := flag.NArg() == 0
	var listeners []listener
	if serving {
		if (*certFile == "") != (*tlsKeyFile == "") {
			return errors.New("-tls-cert and -tls-key go together")
		}
		var err error
		if listeners, err = planListeners(listen, *certFile != ""); err != nil {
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
	if n, err := svc.Reindex(ctx); err != nil {
		return err
	} else if n > 0 {
		slog.Info("search text reindexed", "versions", n)
	}
	if n, err := svc.AttachEdges(ctx); err != nil {
		return err
	} else if n > 0 {
		slog.Info("waiting edges attached", "edges", n)
	}
	if *approveHelper != "" {
		if _, err := os.Stat(*approveHelper); err != nil {
			return fmt.Errorf("-approve-helper: %w", err)
		}
		svc.SetApprover(nod.Helper{Path: *approveHelper, Label: *approveLabel})
		slog.Info("Touch ID approvals on", "helper", *approveHelper, "label", *approveLabel)
	}
	if !serving {
		return command(ctx, svc, flag.Args())
	}

	srv := &http.Server{Handler: server.New(svc, st.DB.PingContext, slog.Default()), ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout: time.Minute, IdleTimeout: 2 * time.Minute}
	if *certFile != "" {
		if srv.TLSConfig, err = tlsConfig(*certFile, *tlsKeyFile); err != nil {
			return err
		}
	}
	// Bind every listener before serving any, so a bad address fails
	// the start rather than leaving a partial server.
	var lns []net.Listener
	for _, l := range listeners {
		ln, err := net.Listen("tcp", l.addr)
		if err != nil {
			for _, o := range lns {
				o.Close()
			}
			return err
		}
		if l.tls {
			ln = tls.NewListener(ln, srv.TLSConfig)
		}
		lns = append(lns, ln)
		slog.Info("listening", "addr", l.addr, "tls", l.tls)
	}
	errs := make(chan error, len(lns))
	for _, ln := range lns {
		go func() { errs <- srv.Serve(ln) }()
	}
	select {
	case <-ctx.Done():
	case err := <-errs:
		if !errors.Is(err, http.ErrServerClosed) {
			srv.Close()
			return err
		}
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return srv.Shutdown(shutdown)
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
		tok, err := svc.IssueToken(ctx, p, n, registry.TokenOptions{Expires: exp})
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
	case "approver-reset":
		u, err := arg()
		if err != nil {
			return err
		}
		if err := svc.ResetApprover(ctx, u); err != nil {
			return err
		}
		fmt.Println("removed the approval key of", u, "; they enroll a new one with istando approver enroll")
		return nil
	}
	return fmt.Errorf("unknown command %q", name)
}
