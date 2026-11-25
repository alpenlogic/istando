package registry

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"istando.dev/nod"
)

// Touch ID approvals (nod). When an agent asks for something a person must
// confirm (promote, delete), and its user has enrolled an approval key,
// the server shows that person the system sheet on its Mac and, if they
// approve, carries the action out as them. The approval is a signature by
// a Secure Enclave key that signs only with the person's Touch ID or login
// password, verified here against the enrolled public key; the request is
// bound to the exact revision and content MAC, as a person's bound
// confirmation is. Without an approver, or without an enrolled key, the
// agent gets "needs user" with the command, as before.

// Approver asks a person to approve a request. nod.Helper is the real one.
type Approver interface {
	Ask(ctx context.Context, req nod.Request) (*nod.Approval, error)
}

// approvalTTL is how long the sheet waits for an answer.
const approvalTTL = 2 * time.Minute

// MaxReasonChars bounds the agent's reason shown on the sheet.
const MaxReasonChars = nod.MaxReasonChars

type approvals struct {
	approver Approver
	mu       sync.Mutex // one sheet at a time
}

// SetApprover turns Touch ID approvals on (nil turns them off).
func (s *Service) SetApprover(a Approver) { s.approve.approver = a }

// ApproverKey is a user's enrolled key, as shown to them.
type ApproverKey struct {
	User        string
	PublicKey   string
	Fingerprint string
	EnrolledAt  string
}

// EnrollApprover sets p's approval key from the line nod enroll printed.
// Only a person, with their own token, enrolls a key. Replacing a key
// needs an approval from the current one, so a stolen token can't swap in
// a key someone else controls; a lost key is reset on the server's host
// (ResetApprover).
func (s *Service) EnrollApprover(ctx context.Context, p *Principal, line string) (*ApproverKey, error) {
	if p.Type != User {
		return nil, &Error{Code: CodeForbidden, Msg: "only a person enrolls their own approval key"}
	}
	key, err := nod.ParsePublicKey(line)
	if err != nil {
		return nil, invalid(err.Error(), nil)
	}
	old, err := approverKey(ctx, s.st.DB, p.PK)
	if err != nil {
		return nil, err
	}
	if old != nil {
		if old.Fingerprint() == key.Fingerprint() {
			return s.Approver(ctx, p)
		}
		// The current key approves its replacement.
		if _, err := s.ask(ctx, p, p, old, "replace approval key", "with "+key.Fingerprint(), nod.Digest("enroll", key.String()), ""); err != nil {
			return nil, err
		}
	}
	err = s.st.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO approver_key (user_pk, public_key, fingerprint) VALUES (?, ?, ?)
			ON CONFLICT (user_pk) DO UPDATE SET public_key = excluded.public_key, fingerprint = excluded.fingerprint,
			  enrolled_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')`, p.PK, key.String(), key.Fingerprint()); err != nil {
			return err
		}
		return audit(ctx, tx, p.PK, nil, "approver.enroll", p.Name, map[string]any{"fingerprint": key.Fingerprint()})
	})
	if err != nil {
		return nil, err
	}
	return s.Approver(ctx, p)
}

// Approver shows p's enrolled key, if any (nil when none).
func (s *Service) Approver(ctx context.Context, p *Principal) (*ApproverKey, error) {
	u := p.person()
	out := &ApproverKey{User: u.Name}
	err := s.st.DB.QueryRowContext(ctx, `SELECT public_key, fingerprint, enrolled_at FROM approver_key WHERE user_pk = ?`, u.PK).
		Scan(&out.PublicKey, &out.Fingerprint, &out.EnrolledAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return out, err
}

// ResetApprover removes a user's approval key. It is for the server's
// host (istando-server approver-reset), when a key is lost with its Mac:
// over the API, removing a key would let a stolen token disable approvals.
func (s *Service) ResetApprover(ctx context.Context, user string) error {
	u, err := s.PrincipalByName(ctx, user)
	if err != nil {
		return err
	}
	return s.st.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM approver_key WHERE user_pk = ?`, u.PK); err != nil {
			return err
		}
		return audit(ctx, tx, u.PK, nil, "approver.reset", u.Name, nil)
	})
}

func approverKey(ctx context.Context, q querier, userPK int64) (*nod.PublicKey, error) {
	var line string
	err := q.QueryRowContext(ctx, `SELECT public_key FROM approver_key WHERE user_pk = ?`, userPK).Scan(&line)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return nod.ParsePublicKey(line)
}

// viaApproval turns an agent's "needs user" into a Touch ID request to
// its user. It returns the user to act as once they approved, or nil when
// approvals don't apply (no approver, not an agent, the user isn't a
// confirmer or has no key, or the sheet can't be shown): the caller then
// returns the original "needs user".
func (s *Service) viaApproval(ctx context.Context, p *Principal, needs error, verb, reason string) (*Principal, error) {
	var e *Error
	if s.approve.approver == nil || p.Type != Agent || !errors.As(needs, &e) || e.Code != CodeNeedsUser || e.NeedsUser == nil {
		return nil, nil
	}
	nu := e.NeedsUser
	if nu.Coord == "" || !slices.Contains(nu.Confirmers, p.User.Name) {
		return nil, nil
	}
	key, err := approverKey(ctx, s.st.DB, p.User.PK)
	if err != nil || key == nil {
		return nil, err
	}
	digest := nod.Digest(verb, nu.Coord, strconv.FormatInt(nu.Rev, 10), nu.MAC, strings.Join(nu.Tags, ","))
	user, err := s.ask(ctx, p, p.User, key, verb, sheetSubject(verb, nu.Coord), digest, reason)
	if errors.Is(err, nod.ErrUnavailable) {
		return nil, nil
	}
	return user, err
}

// sheetSubject names what the person approves. A promotion reads as the
// release it makes: "your approval to promote finance:routing to
// 1.0.0.RELEASE". The request stays bound to the SNAPSHOT's revision and
// MAC through its digest.
func sheetSubject(verb, coord string) string {
	if verb != "promote" {
		return coord
	}
	g, a, v, ok := splitCoord(coord)
	rel, snap := strings.CutSuffix(v, "-SNAPSHOT")
	s := g + ":" + a + " to " + rel + ".RELEASE"
	if !ok || !snap || len([]rune(s)) > nod.MaxFieldChars {
		return coord
	}
	return s
}

// ask shows the sheet to user's key and verifies the answer. requester is
// who asks (an agent, or the user themself when replacing a key).
func (s *Service) ask(ctx context.Context, requester, user *Principal, key *nod.PublicKey, action, subject, digest, reason string) (*Principal, error) {
	if s.approve.approver == nil {
		return nil, &Error{Code: CodeConflict, Msg: "Touch ID approvals are not set up on this server (istando-server -approve-helper)"}
	}
	reason = strings.TrimSpace(reason)
	if n := len([]rune(reason)); n > MaxReasonChars {
		return nil, invalid(fmt.Sprintf("reason is %d characters; the limit is %d", n, MaxReasonChars), nil)
	}
	req := nod.Request{V: nod.Version, ID: nod.NewID(), Service: "istando", Requester: requester.Name,
		Action: action, Subject: subject, Digest: digest, Reason: reason, Expires: time.Now().Add(approvalTTL)}
	if err := req.Check(time.Now()); err != nil {
		return nil, invalid(err.Error(), nil)
	}
	s.approve.mu.Lock()
	a, err := s.approve.approver.Ask(ctx, req)
	s.approve.mu.Unlock()
	switch {
	case errors.Is(err, nod.ErrNoAnswer):
		s.auditApproval(ctx, requester, user, req, "unanswered", "")
		return nil, &Error{Code: CodeDeclined, Msg: fmt.Sprintf("%s didn't answer within %s", user.Name, approvalTTL)}
	case errors.Is(err, nod.ErrDeclined):
		s.auditApproval(ctx, requester, user, req, "declined", "")
		return nil, &Error{Code: CodeDeclined, Msg: user.Name + " declined"}
	case err != nil:
		return nil, err
	}
	if err := nod.Verify(key, a, req, time.Now()); err != nil {
		s.auditApproval(ctx, requester, user, req, "invalid", key.Fingerprint())
		return nil, &Error{Code: CodeForbidden, Msg: "the approval did not verify: " + err.Error()}
	}
	s.auditApproval(ctx, requester, user, req, "approved", key.Fingerprint())
	u, err := s.PrincipalByName(ctx, user.Name)
	if err != nil {
		return nil, err
	}
	return u, nil
}

func (s *Service) auditApproval(ctx context.Context, requester, user *Principal, req nod.Request, outcome, fingerprint string) {
	_ = s.st.Tx(ctx, func(tx *sql.Tx) error {
		return audit(ctx, tx, requester.PK, user.PK, "approval."+outcome, req.Subject, map[string]any{
			"action": req.Action, "id": req.ID, "fingerprint": fingerprint})
	})
}

// Confirm is the Touch ID gate for a person's own token: once a user has
// enrolled an approval key, the actions that need them in person (promote,
// delete, purge, administration) also need the sheet, so a token read by
// someone else can't do them. Agents and system principals pass through
// (their own rules apply); users without a key pass through as before.
// It fails closed: with a key enrolled, an action that can't show the
// sheet is refused. Commands run on the server's host don't come here.
func (s *Service) Confirm(ctx context.Context, p *Principal, action, subject string, payload ...string) error {
	if p.Type != User {
		return nil
	}
	key, err := approverKey(ctx, s.st.DB, p.PK)
	if err != nil || key == nil {
		return err
	}
	if s.approve.approver == nil {
		return &Error{Code: CodeConflict, Msg: p.Name + " confirms this with Touch ID, but this server can't show the sheet (istando-server -approve-helper)"}
	}
	requester := &Principal{PK: p.PK, Type: User} // no name: the sheet names no requester
	_, err = s.ask(ctx, requester, p, key, action, subject, nod.Digest(append([]string{action, subject}, payload...)...), "")
	if errors.Is(err, nod.ErrUnavailable) {
		return &Error{Code: CodeConflict, Msg: p.Name + " confirms this with Touch ID, and the sheet can't be shown: " + err.Error()}
	}
	return err
}

// SheetSubject is what the sheet names for an action on coord.
func SheetSubject(action, coord string) string { return sheetSubject(action, coord) }
