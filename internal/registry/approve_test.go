package registry

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"strings"
	"testing"

	"istando.dev/nod"
)

// fakeApprover answers like the nod helper, with a software key in place
// of the Secure Enclave.
type fakeApprover struct {
	key    *ecdsa.PrivateKey
	answer error              // nod.ErrDeclined, nod.ErrUnavailable, or nil to sign
	tamper func(*nod.Request) // changes what is signed
	asked  []nod.Request
}

func (f *fakeApprover) Ask(_ context.Context, req nod.Request) (*nod.Approval, error) {
	f.asked = append(f.asked, req)
	if f.answer != nil {
		return nil, f.answer
	}
	if f.tamper != nil {
		f.tamper(&req)
	}
	raw, err := req.Marshal()
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(raw)
	sig, err := ecdsa.SignASN1(rand.Reader, f.key, sum[:])
	if err != nil {
		return nil, err
	}
	return &nod.Approval{Request: raw, Signature: sig}, nil
}

func newKey(t *testing.T) (*ecdsa.PrivateKey, string) {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k, (&nod.PublicKey{Key: &k.PublicKey, Label: "heather@test"}).String()
}

func TestApprovals(t *testing.T) {
	e := newEnv(t, true)
	heather, helper := e.as("heather"), e.as("helper")
	promote := func(coord string, reason string) (*Promoted, error) {
		return e.svc.Promote(e.ctx, helper, coord, Bound{Reason: reason})
	}

	// No approver: needs user, as before.
	s1 := e.create("helper", text("user.heather", "a", "1.0.0-SNAPSHOT", "a"))
	_, err := promote(s1.Coord, "")
	wantCode(t, err, CodeNeedsUser)

	k, line := newKey(t)
	f := &fakeApprover{key: k}
	e.svc.SetApprover(f)

	// Approver set but no key enrolled: still needs user, nobody asked.
	_, err = promote(s1.Coord, "")
	wantCode(t, err, CodeNeedsUser)
	if len(f.asked) != 0 {
		t.Fatal("asked without a key")
	}

	// Only a person enrolls, and only their own key.
	_, err = e.svc.EnrollApprover(e.ctx, helper, line)
	wantCode(t, err, CodeForbidden)
	wantCode(t, func() error { _, err := e.svc.EnrollApprover(e.ctx, heather, "ssh-ed25519 AAAA"); return err }(), CodeInvalid)
	ak, err := e.svc.EnrollApprover(e.ctx, heather, line)
	if err != nil || ak.Fingerprint == "" {
		t.Fatalf("enroll: %+v %v", ak, err)
	}
	if got, _ := e.svc.Approver(e.ctx, helper); got == nil || got.Fingerprint != ak.Fingerprint {
		t.Fatalf("agent sees its user's key: %+v", got)
	}

	// Approved: the release happens as heather.
	pr, err := promote(s1.Coord, "ready for review")
	if err != nil || pr.ApprovedBy != "heather" || pr.Coord != "user.heather:a:1.0.0" {
		t.Fatalf("approved: %+v %v", pr, err)
	}
	q := f.asked[len(f.asked)-1]
	if q.Requester != "helper" || q.Action != "promote" || q.Subject != "user.heather:a to 1.0.0.RELEASE" || q.Reason != "ready for review" || q.Service != "istando" {
		t.Fatalf("request: %+v", q)
	}

	// Declined.
	s2 := e.create("helper", text("user.heather", "b", "1.0.0-SNAPSHOT", "b"))
	f.answer = nod.ErrDeclined
	_, err = promote(s2.Coord, "")
	if e := wantCode(t, err, CodeDeclined); e.Msg != "heather declined" {
		t.Fatalf("declined: %v", e.Msg)
	}
	f.answer = nod.ErrNoAnswer
	_, err = promote(s2.Coord, "")
	if e := wantCode(t, err, CodeDeclined); !strings.Contains(e.Msg, "didn't answer within") {
		t.Fatalf("no answer: %v", e.Msg)
	}

	// Can't show the sheet: falls back to needs user.
	f.answer = nod.ErrUnavailable
	_, err = promote(s2.Coord, "")
	wantCode(t, err, CodeNeedsUser)

	// A signature over a different request, or by another key, is refused.
	f.answer = nil
	f.tamper = func(r *nod.Request) { r.Subject = "user.heather:other:1.0.0" }
	_, err = promote(s2.Coord, "")
	wantCode(t, err, CodeForbidden)
	f.tamper = nil
	other, _ := newKey(t)
	f.key = other
	_, err = promote(s2.Coord, "")
	wantCode(t, err, CodeForbidden)
	f.key = k

	// A reason over the limit is refused before asking.
	long := make([]rune, MaxReasonChars+1)
	for i := range long {
		long[i] = 'x'
	}
	_, err = promote(s2.Coord, string(long))
	wantCode(t, err, CodeInvalid)

	// Delete goes the same way.
	d, err := e.svc.Delete(e.ctx, helper, s2.Coord, Bound{Reason: "superseded"})
	if err != nil || d.ApprovedBy != "heather" {
		t.Fatalf("delete: %+v %v", d, err)
	}
	if q := f.asked[len(f.asked)-1]; q.Action != "delete" || q.Reason != "superseded" {
		t.Fatalf("delete request: %+v", q)
	}

	// Replacing the key needs the current key's approval.
	k2, line2 := newKey(t)
	f.answer = nod.ErrDeclined
	_, err = e.svc.EnrollApprover(e.ctx, heather, line2)
	wantCode(t, err, CodeDeclined)
	f.answer = nil
	if ak2, err := e.svc.EnrollApprover(e.ctx, heather, line2); err != nil || ak2.Fingerprint == ak.Fingerprint {
		t.Fatalf("replace: %+v %v", ak2, err)
	}
	if q := f.asked[len(f.asked)-1]; q.Action != "replace approval key" || q.Requester != "heather" {
		t.Fatalf("replace request: %+v", q)
	}
	f.key = k2
	s3 := e.create("helper", text("user.heather", "c", "1.0.0-SNAPSHOT", "c"))
	if _, err := promote(s3.Coord, ""); err != nil {
		t.Fatalf("with the new key: %v", err)
	}

	// The host resets a lost key; then needs user again.
	if err := e.svc.ResetApprover(e.ctx, "heather"); err != nil {
		t.Fatal(err)
	}
	s4 := e.create("helper", text("user.heather", "d", "1.0.0-SNAPSHOT", "d"))
	_, err = promote(s4.Coord, "")
	wantCode(t, err, CodeNeedsUser)
}
