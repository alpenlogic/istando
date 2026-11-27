// Command istando is the people's side of Istando (SPEC sections 6-8):
// reviewing and confirming what agents ask for, and administration. It
// talks to istando-server over REST with the user's own token, which
// must never be an agent's.
//
//	istando [-server URL] [-token-file F] [-admin] COMMAND [ARGS]
//
// ISTANDO_SERVER, ISTANDO_TOKEN_FILE and ISTANDO_CA_FILE set the defaults; the token file
// defaults to ~/.config/istando/token ($XDG_CONFIG_HOME when set) and must be mode 600. Run istando
// help for the commands.
//
// -admin uses the admin token kept behind nod (nod lock istando-admin)
// instead of the token file, which then holds an everyday token without
// admin rights. ISTANDO_ADMIN_SECRET names the locked secret and
// ISTANDO_NOD the nod binary.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"istando.dev/internal/api"
	"istando.dev/nod"
)

const usage = `usage: istando [-server URL] [-token-file F] [-ca-file PEM] [-admin] COMMAND [ARGS]

  -admin  use your admin token, unlocked with Touch ID (nod unlock
          istando-admin), instead of the everyday token in the token file

Reading
  get COORD [-depth N]                     an entry and its neighborhood, as JSON
  search [WORDS] [-kind K] [-group G] [-all] [-status S]
  resolve COORD [-allow-yanked]            exact versions it depends on

Confirming what an agent asked for (paste the command it printed)
  promote COORD -rev N -mac M              release a SNAPSHOT you reviewed
  delete COORD -rev N -mac M               delete a SNAPSHOT you reviewed

Touch ID approvals (nod): agents' requests show the sheet on your Mac instead
  approver                                 your enrolled key
  approver enroll [-label L] [-nod PATH]   enroll the key nod enroll made

Releases
  deprecate COORD -reason R [-replacement C]
  yank COORD -reason R
  unyank COORD
  share COORD [-closure]                   admin: show a release to every user
  purge COORD -reason R [-scope S] [-leaked-file F|-]
                                           admin: remove released content for good

Administration (admin, except team members for a team's maintainer)
  bootstrap                                release the built-in kinds and relations
  principal add -name N -type user|agent|system [-admin] [-user U] [-grants G1,G2]
  principal disable NAME
  token issue NAME [-expires 720h] [-no-admin]
                                           prints the token once; -no-admin
                                           for an admin's everyday token
  token revoke NAME
  team create NAME
  team set TEAM USER -role member|maintainer
  team remove TEAM USER
  group assign GROUP (-user U | -team T)
  group reassign GROUP (-user U | -team T)
  allow-scan COORD -path P -rule R         approve a scanner false positive; span on stdin
`

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "istando:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	global := flag.NewFlagSet("istando", flag.ContinueOnError)
	global.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	server := global.String("server", envOr("ISTANDO_SERVER", "http://127.0.0.1:8740"), "istando-server base URL")
	tokenFile := global.String("token-file", envOr("ISTANDO_TOKEN_FILE", defaultTokenFile()), "file holding your user token (mode 600)")
	caFile := global.String("ca-file", os.Getenv("ISTANDO_CA_FILE"), "PEM certificate to trust for an https server")
	admin := global.Bool("admin", false, "use the admin token kept behind nod")
	if err := global.Parse(args); err != nil {
		return err
	}
	if global.NArg() == 0 || global.Arg(0) == "help" {
		fmt.Print(usage)
		return nil
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var token string
	var err error
	if *admin {
		token, err = adminToken(ctx, nod.Helper{Path: envOr("ISTANDO_NOD", "nod")},
			envOr("ISTANDO_ADMIN_SECRET", "istando-admin"), global.Arg(0))
	} else {
		token, err = api.ReadTokenFile(*tokenFile)
	}
	if err != nil {
		return err
	}
	hc, err := api.HTTPClient(*caFile, 5*time.Minute)
	if err != nil {
		return err
	}
	c := &api.Client{BaseURL: *server, Token: token, HTTP: hc}
	cmd := &command{ctx: ctx, c: c, out: os.Stdout, confirm: ttyConfirm}
	return cmd.dispatch(global.Args())
}

// unlocker is nod.Helper's Unlock, so tests can stand in for it.
type unlocker interface {
	Unlock(ctx context.Context, name, reason string) ([]byte, error)
}

// adminToken unlocks the admin token kept behind nod, for one command.
// The window says what nod lock fixed ("istando needs your approval to
// use your admin token") with the command as the reason. The token stays
// in memory.
func adminToken(ctx context.Context, u unlocker, secret, command string) (string, error) {
	b, err := u.Unlock(ctx, secret, "istando "+command)
	switch {
	case errors.Is(err, nod.ErrNoAnswer):
		return "", errors.New("-admin: no answer to the Touch ID window")
	case errors.Is(err, nod.ErrDeclined):
		return "", errors.New("-admin: declined")
	case err != nil:
		return "", fmt.Errorf("-admin: %w (lock your admin token first: nod lock %s --service istando --action \"use your admin token\")", err, secret)
	}
	token := strings.TrimSpace(string(b))
	for i := range b {
		b[i] = 0
	}
	if !strings.HasPrefix(token, "ist_") {
		return "", fmt.Errorf("-admin: the secret %q is not an istando token", secret)
	}
	return token, nil
}

func envOr(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

// defaultTokenFile is $XDG_CONFIG_HOME/istando/token, else
// ~/.config/istando/token, on every platform: the README's setup writes
// it there (os.UserConfigDir is ~/Library/Application Support on macOS).
func defaultTokenFile() string {
	dir := os.Getenv("XDG_CONFIG_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, "istando", "token")
}

type command struct {
	ctx context.Context
	c   *api.Client
	out io.Writer
	// confirm asks a person to type want back; ttyConfirm by default.
	confirm func(prompt, want string) error
}

// flags parses args with flags and positional arguments in any order,
// and wants exactly n positional arguments.
func flags(fs *flag.FlagSet, args []string, n int) ([]string, error) {
	fs.SetOutput(io.Discard)
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, fmt.Errorf("%s: %w", fs.Name(), err)
		}
		if fs.NArg() == 0 {
			break
		}
		pos = append(pos, fs.Arg(0))
		args = fs.Args()[1:]
	}
	if n >= 0 && len(pos) != n {
		return nil, fmt.Errorf("%s: want %d argument(s), got %d (istando help)", fs.Name(), n, len(pos))
	}
	return pos, nil
}

func (c *command) printf(format string, a ...any) { fmt.Fprintf(c.out, format, a...) }

func (c *command) json(v any) error {
	e := json.NewEncoder(c.out)
	e.SetIndent("", "  ")
	return e.Encode(v)
}

func (c *command) dispatch(args []string) error {
	name, args := args[0], args[1:]
	switch name {
	case "get":
		fs := flag.NewFlagSet(name, flag.ContinueOnError)
		depth := fs.Int("depth", 0, "")
		pos, err := flags(fs, args, 1)
		if err != nil {
			return err
		}
		e, err := c.c.Get(c.ctx, pos[0], *depth)
		if err != nil {
			return err
		}
		return c.json(e)
	case "search":
		fs := flag.NewFlagSet(name, flag.ContinueOnError)
		kind := fs.String("kind", "", "")
		group := fs.String("group", "", "")
		all := fs.Bool("all", false, "")
		status := fs.String("status", "", "")
		pos, err := flags(fs, args, -1)
		if err != nil {
			return err
		}
		q := api.Query{Text: strings.Join(pos, " "), GroupID: *group, All: *all, Status: *status}
		if *kind != "" {
			q.Kind = []string{*kind}
		}
		res, err := c.c.Search(c.ctx, q)
		if err != nil {
			return err
		}
		for _, h := range res.Hits {
			c.printf("%-50s %-10s %s\n", h.Coord, h.Status, h.Summary)
		}
		if res.Next != "" {
			c.printf("(more results; narrow the search)\n")
		}
		return nil
	case "resolve":
		fs := flag.NewFlagSet(name, flag.ContinueOnError)
		allow := fs.Bool("allow-yanked", false, "")
		pos, err := flags(fs, args, 1)
		if err != nil {
			return err
		}
		r, err := c.c.Resolve(c.ctx, pos[0], *allow)
		if err != nil {
			return err
		}
		for _, e := range r.Entries {
			line := e.Coord
			if e.Written != "" {
				line += "  (from " + e.Written + ")"
			}
			if e.Status != "active" {
				line += "  [" + e.Status + "]"
			}
			c.printf("%s\n", line)
		}
		for _, w := range r.Warnings {
			c.printf("warning: %s\n", w)
		}
		return nil
	case "promote", "delete":
		fs := flag.NewFlagSet(name, flag.ContinueOnError)
		rev := fs.Int64("rev", 0, "")
		mac := fs.String("mac", "", "")
		pos, err := flags(fs, args, 1)
		if err != nil {
			return err
		}
		if *rev == 0 || *mac == "" {
			return fmt.Errorf("%s: -rev and -mac name the content you reviewed; get the entry to see them", name)
		}
		b := api.Bound{Rev: *rev, MAC: *mac}
		if name == "promote" {
			out, err := c.c.Promote(c.ctx, pos[0], b)
			if err != nil {
				return err
			}
			c.printf("released %s\n", out.Coord)
			return nil
		}
		out, err := c.c.Delete(c.ctx, pos[0], b)
		if err != nil {
			return err
		}
		c.printf("deleted %s\n", out.Coord)
		for _, d := range out.Dependents {
			c.printf("  now dangling from %s\n", d)
		}
		return nil
	case "deprecate", "yank":
		fs := flag.NewFlagSet(name, flag.ContinueOnError)
		reason := fs.String("reason", "", "")
		repl := fs.String("replacement", "", "")
		pos, err := flags(fs, args, 1)
		if err != nil {
			return err
		}
		if name == "yank" {
			if *repl != "" {
				return errors.New("yank: a yank keeps the replacement a deprecation named; deprecate first to set one")
			}
			err = c.c.Yank(c.ctx, pos[0], *reason)
		} else {
			err = c.c.Deprecate(c.ctx, pos[0], *reason, *repl)
		}
		if err != nil {
			return err
		}
		c.printf("%s %s\n", map[string]string{"deprecate": "deprecated", "yank": "yanked"}[name], pos[0])
		return nil
	case "unyank":
		pos, err := flags(flag.NewFlagSet(name, flag.ContinueOnError), args, 1)
		if err != nil {
			return err
		}
		if err := c.c.Unyank(c.ctx, pos[0]); err != nil {
			return err
		}
		c.printf("un-yanked %s\n", pos[0])
		return nil
	case "share":
		fs := flag.NewFlagSet(name, flag.ContinueOnError)
		closure := fs.Bool("closure", false, "")
		pos, err := flags(fs, args, 1)
		if err != nil {
			return err
		}
		out, err := c.c.Share(c.ctx, pos[0], *closure)
		if err != nil {
			return err
		}
		for _, s := range out.Shared {
			c.printf("shared %s\n", s)
		}
		return nil
	case "purge":
		return c.purge(args)
	case "bootstrap":
		if _, err := flags(flag.NewFlagSet(name, flag.ContinueOnError), args, 0); err != nil {
			return err
		}
		out, err := c.c.Bootstrap(c.ctx)
		if err != nil {
			return err
		}
		c.printf("released %d built-in kinds and relations\n", len(out.Released))
		return nil
	case "principal":
		return c.principal(args)
	case "token":
		return c.token(args)
	case "approver":
		return c.approver(args)
	case "team":
		return c.team(args)
	case "group":
		return c.group(args)
	case "allow-scan":
		fs := flag.NewFlagSet(name, flag.ContinueOnError)
		path := fs.String("path", "", "")
		rule := fs.String("rule", "", "")
		pos, err := flags(fs, args, 1)
		if err != nil {
			return err
		}
		span, err := readSecret("-")
		if err != nil {
			return err
		}
		if err := c.c.AllowScan(c.ctx, pos[0], api.AllowScan{Path: *path, Rule: *rule, Span: span}); err != nil {
			return err
		}
		c.printf("approved %s at %s on %s\n", *rule, *path, pos[0])
		return nil
	}
	return fmt.Errorf("unknown command %q (istando help)", name)
}

// purge shows the plan first, then asks on the terminal for the
// coordinate to be typed back; there is no flag to skip that, so nothing
// without a terminal (an agent's shell) can confirm a purge. The confirm
// carries the plan's digest, so the server applies only what was shown.
// The leaked text comes from a file or stdin, never a flag, so it stays
// out of shell history and process listings; it is never printed.
func (c *command) purge(args []string) error {
	fs := flag.NewFlagSet("purge", flag.ContinueOnError)
	reason := fs.String("reason", "", "")
	scope := fs.String("scope", "", "")
	leakedFile := fs.String("leaked-file", "", "")
	pos, err := flags(fs, args, 1)
	if err != nil {
		return err
	}
	coord := pos[0]
	req := api.Purge{Reason: *reason, Scope: *scope}
	if *leakedFile != "" {
		if req.Leaked, err = readSecret(*leakedFile); err != nil {
			return err
		}
	}
	plan, err := c.c.Purge(c.ctx, coord, req)
	if err != nil {
		return err
	}
	c.printf("purge would remove:\n")
	for _, p := range plan.Purged {
		c.printf("  purge   %s\n", p)
	}
	for _, d := range plan.Deleted {
		c.printf("  delete  %s\n", d)
	}
	for _, d := range plan.Dependents {
		c.printf("  breaks  %s (depends on it)\n", d)
	}
	for _, n := range plan.Unnamed {
		c.printf("  unname  %s (its name or an alias holds the leaked text)\n", n)
	}
	if err := c.confirm("This cannot be undone. Type "+coord+" to purge: ", coord); err != nil {
		return err
	}
	req.Confirm = plan.Digest
	if plan, err = c.c.Purge(c.ctx, coord, req); err != nil {
		return err
	}
	c.printf("purged %d, deleted %d\n", len(plan.Purged), len(plan.Deleted))
	return nil
}

// readSecret reads a file, or stdin for "-", dropping one trailing
// newline.
func readSecret(path string) (string, error) {
	var b []byte
	var err error
	if path == "-" {
		b, err = io.ReadAll(io.LimitReader(os.Stdin, 1<<20))
	} else {
		b, err = os.ReadFile(path)
	}
	if err != nil {
		return "", err
	}
	s := strings.TrimSuffix(strings.TrimSuffix(string(b), "\n"), "\r")
	if s == "" {
		return "", errors.New("the text is empty")
	}
	return s, nil
}

// ttyConfirm asks on the terminal (not stdin, which may carry the leaked
// text) for want to be typed back.
func ttyConfirm(prompt, want string) error {
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return errors.New("no terminal to confirm on; a person runs this command")
	}
	defer tty.Close()
	fmt.Fprint(tty, prompt)
	line, err := bufio.NewReader(tty).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if strings.TrimSpace(line) != want {
		return errors.New("not confirmed; nothing changed")
	}
	return nil
}

func (c *command) principal(args []string) error {
	if len(args) == 0 {
		return errors.New("principal: add or disable")
	}
	switch args[0] {
	case "add":
		fs := flag.NewFlagSet("principal add", flag.ContinueOnError)
		name := fs.String("name", "", "")
		typ := fs.String("type", "", "")
		admin := fs.Bool("admin", false, "")
		user := fs.String("user", "", "")
		grants := fs.String("grants", "", "")
		if _, err := flags(fs, args[1:], 0); err != nil {
			return err
		}
		np := api.NewPrincipal{Name: *name, Type: *typ, Admin: *admin, User: *user}
		if *grants != "" {
			np.Grants = strings.Split(*grants, ",")
		}
		if err := c.c.CreatePrincipal(c.ctx, np); err != nil {
			return err
		}
		c.printf("added %s %s\n", *typ, *name)
		return nil
	case "disable":
		pos, err := flags(flag.NewFlagSet("principal disable", flag.ContinueOnError), args[1:], 1)
		if err != nil {
			return err
		}
		if err := c.c.DisablePrincipal(c.ctx, pos[0]); err != nil {
			return err
		}
		c.printf("disabled %s\n", pos[0])
		return nil
	}
	return fmt.Errorf("principal %s: add or disable", args[0])
}

func (c *command) token(args []string) error {
	if len(args) == 0 {
		return errors.New("token: issue or revoke")
	}
	switch args[0] {
	case "issue":
		fs := flag.NewFlagSet("token issue", flag.ContinueOnError)
		expires := fs.Duration("expires", 0, "")
		noAdmin := fs.Bool("no-admin", false, "")
		pos, err := flags(fs, args[1:], 1)
		if err != nil {
			return err
		}
		req := api.TokenRequest{NoAdmin: *noAdmin}
		if *expires > 0 {
			req.ExpiresAt = time.Now().Add(*expires).UTC().Format(time.RFC3339)
		}
		tok, err := c.c.IssueToken(c.ctx, pos[0], req)
		if err != nil {
			return err
		}
		// The token goes to stdout alone, so it can be redirected
		// straight into a mode-600 file.
		c.printf("%s\n", tok.Token)
		return nil
	case "revoke":
		pos, err := flags(flag.NewFlagSet("token revoke", flag.ContinueOnError), args[1:], 1)
		if err != nil {
			return err
		}
		out, err := c.c.RevokeTokens(c.ctx, pos[0])
		if err != nil {
			return err
		}
		c.printf("revoked %d token(s) of %s\n", out.Revoked, pos[0])
		return nil
	}
	return fmt.Errorf("token %s: issue or revoke", args[0])
}

func (c *command) team(args []string) error {
	if len(args) == 0 {
		return errors.New("team: create, set or remove")
	}
	switch args[0] {
	case "create":
		pos, err := flags(flag.NewFlagSet("team create", flag.ContinueOnError), args[1:], 1)
		if err != nil {
			return err
		}
		if err := c.c.CreateTeam(c.ctx, pos[0]); err != nil {
			return err
		}
		c.printf("created team %s\n", pos[0])
		return nil
	case "set":
		fs := flag.NewFlagSet("team set", flag.ContinueOnError)
		role := fs.String("role", "member", "")
		pos, err := flags(fs, args[1:], 2)
		if err != nil {
			return err
		}
		if err := c.c.SetMember(c.ctx, pos[0], pos[1], *role); err != nil {
			return err
		}
		c.printf("%s is a %s of %s\n", pos[1], *role, pos[0])
		return nil
	case "remove":
		pos, err := flags(flag.NewFlagSet("team remove", flag.ContinueOnError), args[1:], 2)
		if err != nil {
			return err
		}
		if err := c.c.RemoveMember(c.ctx, pos[0], pos[1]); err != nil {
			return err
		}
		c.printf("removed %s from %s\n", pos[1], pos[0])
		return nil
	}
	return fmt.Errorf("team %s: create, set or remove", args[0])
}

func (c *command) group(args []string) error {
	if len(args) == 0 {
		return errors.New("group: assign or reassign")
	}
	fs := flag.NewFlagSet("group "+args[0], flag.ContinueOnError)
	user := fs.String("user", "", "")
	team := fs.String("team", "", "")
	pos, err := flags(fs, args[1:], 1)
	if err != nil {
		return err
	}
	switch args[0] {
	case "assign":
		if err := c.c.AssignGroup(c.ctx, api.GroupAssign{Group: pos[0], User: *user, Team: *team}); err != nil {
			return err
		}
		c.printf("assigned %s\n", pos[0])
		return nil
	case "reassign":
		req := api.Reassign{User: *user, Team: *team}
		r, err := c.c.ReassignGroup(c.ctx, pos[0], req)
		if err != nil {
			return err
		}
		c.printf("%s: %s -> %s, %d version(s) change audience\n", r.Group, r.From, r.To, len(r.Affected))
		for _, b := range r.Breaks {
			c.printf("  breaks: %s\n", b.Message)
		}
		if r.Existing > 0 {
			c.printf("  (%d break(s) already there among these entries)\n", r.Existing)
		}
		if err := c.confirm("Type "+pos[0]+" to reassign: ", pos[0]); err != nil {
			return err
		}
		req.Confirm = r.Digest
		if _, err := c.c.ReassignGroup(c.ctx, pos[0], req); err != nil {
			return err
		}
		c.printf("reassigned %s\n", pos[0])
		return nil
	}
	return fmt.Errorf("group %s: assign or reassign", args[0])
}

// approver shows or enrolls your Touch ID approval key. enroll reads the
// public key from nod (nod pubkey), so nothing is pasted by hand.
func (c *command) approver(args []string) error {
	if len(args) == 0 {
		k, err := c.c.Approver(c.ctx)
		if err != nil {
			return err
		}
		if k == nil {
			c.printf("no approval key enrolled; run nod enroll, then istando approver enroll\n")
			return nil
		}
		c.printf("%s %s (enrolled %s)\n", k.User, k.Fingerprint, k.EnrolledAt)
		return nil
	}
	if args[0] != "enroll" {
		return errors.New("approver: no command, or enroll")
	}
	fs := flag.NewFlagSet("approver enroll", flag.ContinueOnError)
	label := fs.String("label", "default", "the nod key label")
	nodPath := fs.String("nod", "nod", "path to the nod helper")
	if _, err := flags(fs, args[1:], 0); err != nil {
		return err
	}
	out, err := exec.CommandContext(c.ctx, *nodPath, "pubkey", "--label", *label).Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return fmt.Errorf("nod pubkey: %s", strings.TrimSpace(string(ee.Stderr)))
		}
		return fmt.Errorf("nod pubkey: %w", err)
	}
	k, err := c.c.EnrollApprover(c.ctx, strings.TrimSpace(string(out)))
	if err != nil {
		return err
	}
	c.printf("enrolled %s for %s\n", k.Fingerprint, k.User)
	return nil
}
