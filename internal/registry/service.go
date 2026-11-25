// Package registry is Istando's lifecycle: who may do what (SPEC sections
// 6 and 7), and the operations on entries (SPEC section 4): create and
// update a SNAPSHOT, delete it, promote it to a release, change a
// release's status, and bootstrap the built-in kinds. Every check-then-write
// runs in one BEGIN IMMEDIATE transaction (store.Tx).
package registry

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"istando.dev/internal/mac"
	"istando.dev/internal/store"
	"istando.dev/internal/validate"
)

// timeFormat matches the schema's strftime('%Y-%m-%dT%H:%M:%fZ','now').
const timeFormat = "2006-01-02T15:04:05.000Z"

// Service runs registry operations against a store.
type Service struct {
	st   *store.Store
	keys *mac.Keyring
	v    *validate.Validator // shares compiled schemas; each write binds its own registry view

	mu    sync.Mutex
	kinds map[int64]*validate.Kind // by version pk; immutable (released or promoted) kind versions only

	approve approvals // Touch ID approvals, when an approver is set
}

// New returns a service. envelope is the parsed seed/envelope.yaml and
// builtins the built-in kind names.
func New(st *store.Store, keys *mac.Keyring, envelope any, builtins []string) *Service {
	return &Service{st: st, keys: keys, v: validate.New(envelope, nil, builtins), kinds: map[int64]*validate.Kind{}}
}

// querier is what reads need: *sql.DB or *sql.Tx.
type querier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// Code classifies an Error.
type Code string

const (
	CodeInvalid   Code = "invalid"    // the request or the entry fails validation
	CodeNotFound  Code = "not-found"  // missing, or invisible to the caller
	CodeForbidden Code = "forbidden"  // visible, but the caller may not do this
	CodeConflict  Code = "conflict"   // state changed or doesn't allow it
	CodeNeedsUser Code = "needs-user" // an agent asked for something only its user may confirm
	CodeDeclined  Code = "declined"   // the person declined a Touch ID approval, or didn't answer
)

// Error is a refused operation.
type Error struct {
	Code      Code
	Msg       string
	Issues    []validate.Issue // CodeInvalid: what failed validation
	NeedsUser *NeedsUser       // CodeNeedsUser: what the user runs
}

func (e *Error) Error() string {
	if len(e.Issues) == 0 {
		return fmt.Sprintf("%s: %s", e.Code, e.Msg)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s: %s", e.Code, e.Msg)
	for _, i := range e.Issues {
		b.WriteString("\n  ")
		b.WriteString(i.String())
	}
	return b.String()
}

// NeedsUser is what an agent gets back instead of a flat denial (SPEC
// section 6): who can confirm, and the exact command. Rev and MAC bind
// the command to the content the agent saw, so it fails if the SNAPSHOT
// changes before the user runs it.
type NeedsUser struct {
	Action     string   // promote, delete, bootstrap, …
	Coord      string   // the version it is about, if any
	Rev        int64    // the SNAPSHOT revision
	MAC        string   // its content MAC
	Tags       []string // its tags, which the release takes on
	Confirmers []string // users who may confirm
	Command    string   // what to run, e.g. istando promote g:a:1.0.0-SNAPSHOT --rev 3 --mac …
}

func invalid(msg string, issues []validate.Issue) *Error {
	return &Error{Code: CodeInvalid, Msg: msg, Issues: issues}
}

func notFound(coord string) *Error { return &Error{Code: CodeNotFound, Msg: coord + " not found"} }

// audit writes an audit row. detail is JSON and never holds content or
// secrets.
func audit(ctx context.Context, tx *sql.Tx, actor int64, onBehalfOf any, action, target string, detail map[string]any) error {
	var d any
	if detail != nil {
		b, err := json.Marshal(detail)
		if err != nil {
			return err
		}
		d = string(b)
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO audit (actor_pk, on_behalf_of_pk, action, target, detail) VALUES (?, ?, ?, ?, ?)`,
		actor, onBehalfOf, action, target, d)
	return err
}
