// Package server is istando-server's REST API (SPEC section 11): the
// routes in package api, each a thin translation onto registry.Service.
// Every route but health authenticates its bearer token first.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"istando.dev/internal/api"
	"istando.dev/internal/registry"
)

// maxRequest bounds a request body: the largest kind body (512 KiB) plus
// metadata, with room for JSON escaping.
const maxRequest = 4 << 20

// Server serves the API over a registry.
type Server struct {
	svc  *registry.Service
	ping func(context.Context) error
	log  *slog.Logger
	mux  *http.ServeMux
}

// New returns the API handler. ping checks the database for health.
func New(svc *registry.Service, ping func(context.Context) error, log *slog.Logger) *Server {
	s := &Server{svc: svc, ping: ping, log: log, mux: http.NewServeMux()}
	s.mux.HandleFunc("GET /v1/health", s.health)
	s.route("GET /v1/kinds", s.listKinds)
	s.route("POST /v1/search", s.search)
	s.route("POST /v1/index", s.index)
	s.route("POST /v1/entries", s.create)
	s.route("GET /v1/entries/{coord}", s.get)
	s.route("PUT /v1/entries/{coord}", s.update)
	s.route("DELETE /v1/entries/{coord}", s.delete)
	s.route("GET /v1/entries/{coord}/resolution", s.resolve)
	s.route("POST /v1/entries/{coord}/promote", s.promote)
	s.route("POST /v1/entries/{coord}/deprecate", s.status(registry.Deprecate))
	s.route("POST /v1/entries/{coord}/yank", s.status(registry.Yank))
	s.route("POST /v1/entries/{coord}/unyank", s.status(registry.Unyank))
	s.route("POST /v1/entries/{coord}/tag", s.tag(true))
	s.route("POST /v1/entries/{coord}/untag", s.tag(false))
	s.route("POST /v1/entries/{coord}/relate", s.relate(true))
	s.route("POST /v1/entries/{coord}/unrelate", s.relate(false))
	s.route("POST /v1/entries/{coord}/name", s.setName)
	s.route("GET /v1/approver", s.approver)
	s.route("PUT /v1/approver", s.enrollApprover)
	s.route("POST /v1/entries/{coord}/alias", s.alias(true))
	s.route("POST /v1/entries/{coord}/unalias", s.alias(false))
	s.adminRoutes()
	s.mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, &api.Error{Code: api.CodeNotFound, Message: "no such route"})
	})
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.mux.ServeHTTP(w, r) }

// handler is an authenticated route: it returns the response value (nil
// for an empty object) and its status, or an error.
type handler func(r *http.Request, p *registry.Principal) (status int, out any, err error)

// route registers an authenticated handler and logs each request:
// route, principal, status and time, never bodies, queries or tokens.
func (s *Server) route(pattern string, h handler) {
	s.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		who, status := "", 0
		defer func() {
			s.log.Info("request", "route", pattern, "principal", who, "status", status, "ms", time.Since(start).Milliseconds())
		}()
		scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
		if !ok || !strings.EqualFold(scheme, "Bearer") {
			status = writeError(w, &api.Error{Code: api.CodeUnauthenticated, Message: "send Authorization: Bearer <token>"})
			return
		}
		p, err := s.svc.Authenticate(r.Context(), strings.TrimSpace(token))
		if err != nil {
			status = s.fail(w, err)
			return
		}
		who = p.Name
		r.Body = http.MaxBytesReader(w, r.Body, maxRequest)
		code, out, err := h(r, p)
		if err != nil {
			status = s.fail(w, err)
			return
		}
		if out == nil {
			out = struct{}{}
		}
		status = code
		writeJSON(w, code, out)
	})
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	if err := s.ping(r.Context()); err != nil {
		writeError(w, &api.Error{Code: api.CodeInternal, Message: "database unavailable"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// fail writes err as an api.Error. Registry refusals carry their own
// message; anything else is logged and reported only as internal.
func (s *Server) fail(w http.ResponseWriter, err error) int {
	var re *registry.Error
	var ae *api.Error
	switch {
	case errors.Is(err, registry.ErrUnauthenticated):
		return writeError(w, &api.Error{Code: api.CodeUnauthenticated, Message: "unauthenticated"})
	case errors.As(err, &re):
		return writeError(w, fromError(re))
	case errors.As(err, &ae):
		return writeError(w, ae)
	}
	var tooBig *http.MaxBytesError
	if errors.As(err, &tooBig) {
		return writeError(w, &api.Error{Code: api.CodeBadRequest, Message: fmt.Sprintf("request body over %d bytes", tooBig.Limit)})
	}
	s.log.Error("request failed", "err", err)
	return writeError(w, &api.Error{Code: api.CodeInternal, Message: "internal error"})
}

var statusOf = map[string]int{
	api.CodeInvalid:         http.StatusUnprocessableEntity,
	api.CodeNotFound:        http.StatusNotFound,
	api.CodeForbidden:       http.StatusForbidden,
	api.CodeConflict:        http.StatusConflict,
	api.CodeNeedsUser:       http.StatusForbidden,
	api.CodeDeclined:        http.StatusForbidden,
	api.CodeUnauthenticated: http.StatusUnauthorized,
	api.CodeBadRequest:      http.StatusBadRequest,
}

func writeError(w http.ResponseWriter, e *api.Error) int {
	status, ok := statusOf[e.Code]
	if !ok {
		status = http.StatusInternalServerError
	}
	if status == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", `Bearer realm="istando"`)
	}
	writeJSON(w, status, e)
	return status
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

// decode reads a JSON body strictly: unknown fields are an error, so a
// misspelt field doesn't silently drop. An empty body is an empty object.
func decode(r *http.Request, v any) error {
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if err := d.Decode(v); errors.Is(err, io.EOF) {
		return nil
	} else if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			return err
		}
		return &api.Error{Code: api.CodeBadRequest, Message: "request body: " + err.Error()}
	}
	if _, err := d.Token(); err != io.EOF {
		return &api.Error{Code: api.CodeBadRequest, Message: "request body: one JSON object only"}
	}
	return nil
}

func badRequest(msg string) error { return &api.Error{Code: api.CodeBadRequest, Message: msg} }

func (s *Server) listKinds(r *http.Request, p *registry.Principal) (int, any, error) {
	ks, err := s.svc.ListKinds(r.Context(), p)
	if err != nil {
		return 0, nil, err
	}
	out := &api.Kinds{Kinds: []api.Kind{}}
	for _, k := range ks {
		out.Kinds = append(out.Kinds, api.Kind{Name: k.Name, Coord: k.Coord, Summary: k.Summary,
			ContentTypes: k.ContentTypes, MinRole: k.MinRole, AgentsMayPromote: k.AgentsMayPromote})
	}
	return http.StatusOK, out, nil
}

func (s *Server) search(r *http.Request, p *registry.Principal) (int, any, error) {
	var q api.Query
	if err := decode(r, &q); err != nil {
		return 0, nil, err
	}
	res, err := s.svc.Search(r.Context(), p, registry.Query(q))
	if err != nil {
		return 0, nil, err
	}
	out := &api.Results{Hits: []api.Hit{}, Next: res.Next}
	for _, h := range res.Hits {
		out.Hits = append(out.Hits, api.Hit(h))
	}
	return http.StatusOK, out, nil
}

func (s *Server) index(r *http.Request, p *registry.Principal) (int, any, error) {
	var q api.IndexQuery
	if err := decode(r, &q); err != nil {
		return 0, nil, err
	}
	res, err := s.svc.Index(r.Context(), p, registry.IndexQuery(q))
	if err != nil {
		return 0, nil, err
	}
	out := &api.Index{Entries: []api.IndexEntry{}, Next: res.Next}
	for _, e := range res.Entries {
		out.Entries = append(out.Entries, api.IndexEntry(e))
	}
	return http.StatusOK, out, nil
}

func (s *Server) create(r *http.Request, p *registry.Principal) (int, any, error) {
	var in api.Write
	if err := decode(r, &in); err != nil {
		return 0, nil, err
	}
	out, err := s.svc.Create(r.Context(), p, toWrite(in))
	if err != nil {
		return 0, nil, err
	}
	return http.StatusCreated, fromWritten(out), nil
}

func (s *Server) get(r *http.Request, p *registry.Principal) (int, any, error) {
	var opt registry.GetOptions
	if d := r.URL.Query().Get("depth"); d != "" {
		n, err := strconv.Atoi(d)
		if err != nil {
			return 0, nil, badRequest("depth: want a number")
		}
		opt.Depth = n
	}
	e, err := s.svc.Get(r.Context(), p, r.PathValue("coord"), opt)
	if err != nil {
		return 0, nil, err
	}
	return http.StatusOK, fromEntry(e), nil
}

func (s *Server) update(r *http.Request, p *registry.Principal) (int, any, error) {
	var in api.Update
	if err := decode(r, &in); err != nil {
		return 0, nil, err
	}
	if in.BaseRev == 0 {
		return 0, nil, badRequest("baseRev is required: the revision your edit starts from")
	}
	out, err := s.svc.Update(r.Context(), p, r.PathValue("coord"), in.BaseRev, toWrite(in.Write))
	if err != nil {
		return 0, nil, err
	}
	return http.StatusOK, fromWritten(out), nil
}

func (s *Server) delete(r *http.Request, p *registry.Principal) (int, any, error) {
	b, err := queryBound(r)
	if err != nil {
		return 0, nil, err
	}
	if err := s.svc.Confirm(r.Context(), p, "delete", r.PathValue("coord"), strconv.FormatInt(b.Rev, 10), b.MAC); err != nil {
		return 0, nil, err
	}
	out, err := s.svc.Delete(r.Context(), p, r.PathValue("coord"), b)
	if err != nil {
		return 0, nil, err
	}
	return http.StatusOK, &api.Deleted{Coord: out.Coord, Dependents: out.Dependents, ApprovedBy: out.ApprovedBy}, nil
}

func queryBound(r *http.Request) (registry.Bound, error) {
	q := r.URL.Query()
	b := registry.Bound{MAC: q.Get("mac"), Reason: q.Get("reason")}
	if rev := q.Get("rev"); rev != "" {
		n, err := strconv.ParseInt(rev, 10, 64)
		if err != nil {
			return b, badRequest("rev: want a number")
		}
		b.Rev = n
	}
	return b, nil
}

func (s *Server) resolve(r *http.Request, p *registry.Principal) (int, any, error) {
	var opt registry.ResolveOptions
	if v := r.URL.Query().Get("allowYanked"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return 0, nil, badRequest("allowYanked: want true or false")
		}
		opt.AllowYanked = b
	}
	res, err := s.svc.Resolve(r.Context(), p, r.PathValue("coord"), opt)
	if err != nil {
		return 0, nil, err
	}
	out := &api.Resolution{Root: res.Root, Entries: []api.Resolved{}, Warnings: res.Warnings}
	for _, x := range res.Entries {
		out.Entries = append(out.Entries, api.Resolved(x))
	}
	return http.StatusOK, out, nil
}

func (s *Server) promote(r *http.Request, p *registry.Principal) (int, any, error) {
	var b api.Bound
	if err := decode(r, &b); err != nil {
		return 0, nil, err
	}
	coord := r.PathValue("coord")
	if err := s.svc.Confirm(r.Context(), p, "promote", registry.SheetSubject("promote", coord), strconv.FormatInt(b.Rev, 10), b.MAC); err != nil {
		return 0, nil, err
	}
	out, err := s.svc.Promote(r.Context(), p, coord, registry.Bound(b))
	if err != nil {
		return 0, nil, err
	}
	return http.StatusOK, &api.Promoted{Coord: out.Coord, From: out.From, ApprovedBy: out.ApprovedBy}, nil
}

func (s *Server) status(op string) handler {
	return func(r *http.Request, p *registry.Principal) (int, any, error) {
		var in api.StatusChange
		if err := decode(r, &in); err != nil {
			return 0, nil, err
		}
		return http.StatusOK, nil, s.svc.SetStatus(r.Context(), p, r.PathValue("coord"), op, in.Reason, in.Replacement)
	}
}

func (s *Server) tag(add bool) handler {
	return func(r *http.Request, p *registry.Principal) (int, any, error) {
		var in api.Tags
		if err := decode(r, &in); err != nil {
			return 0, nil, err
		}
		f := s.svc.Untag
		if add {
			f = s.svc.Tag
		}
		return http.StatusOK, nil, f(r.Context(), p, r.PathValue("coord"), in.Tags)
	}
}

func (s *Server) approver(r *http.Request, p *registry.Principal) (int, any, error) {
	k, err := s.svc.Approver(r.Context(), p)
	if err != nil || k == nil {
		return http.StatusOK, nil, err
	}
	return http.StatusOK, api.Approver(*k), nil
}

func (s *Server) enrollApprover(r *http.Request, p *registry.Principal) (int, any, error) {
	var in api.Enroll
	if err := decode(r, &in); err != nil {
		return 0, nil, err
	}
	k, err := s.svc.EnrollApprover(r.Context(), p, in.PublicKey)
	if err != nil {
		return 0, nil, err
	}
	return http.StatusOK, api.Approver(*k), nil
}

func (s *Server) setName(r *http.Request, p *registry.Principal) (int, any, error) {
	var in api.Name
	if err := decode(r, &in); err != nil {
		return 0, nil, err
	}
	return http.StatusOK, nil, s.svc.SetName(r.Context(), p, r.PathValue("coord"), in.Name)
}

func (s *Server) alias(add bool) handler {
	return func(r *http.Request, p *registry.Principal) (int, any, error) {
		var in api.Aliases
		if err := decode(r, &in); err != nil {
			return 0, nil, err
		}
		f := s.svc.Unalias
		if add {
			f = s.svc.Alias
		}
		return http.StatusOK, nil, f(r.Context(), p, r.PathValue("coord"), in.Aliases)
	}
}

func (s *Server) relate(add bool) handler {
	return func(r *http.Request, p *registry.Principal) (int, any, error) {
		var in api.Relation
		if err := decode(r, &in); err != nil {
			return 0, nil, err
		}
		f := s.svc.Unrelate
		if add {
			f = s.svc.Relate
		}
		return http.StatusOK, nil, f(r.Context(), p, r.PathValue("coord"), in.Relation, in.Ref)
	}
}
