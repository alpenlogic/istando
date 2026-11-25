package server

import (
	"net/http"
	"time"

	"istando.dev/internal/api"
	"istando.dev/internal/registry"
)

// adminRoutes are the people-only routes (milestone 7). The service
// refuses agents on each; none of their bodies is ever logged.
func (s *Server) adminRoutes() {
	s.route("POST /v1/bootstrap", s.bootstrap)
	s.route("POST /v1/principals", s.createPrincipal)
	s.route("POST /v1/principals/{name}/tokens", s.issueToken)
	s.route("DELETE /v1/principals/{name}/tokens", s.revokeTokens)
	s.route("POST /v1/principals/{name}/disable", s.disable)
	s.route("POST /v1/teams", s.createTeam)
	s.route("PUT /v1/teams/{team}/members/{user}", s.setMember)
	s.route("DELETE /v1/teams/{team}/members/{user}", s.removeMember)
	s.route("POST /v1/groups", s.assignGroup)
	s.route("POST /v1/groups/{group}/reassign", s.reassignGroup)
	s.route("POST /v1/entries/{coord}/share", s.share)
	s.route("POST /v1/entries/{coord}/purge", s.purge)
	s.route("POST /v1/entries/{coord}/allow-scan", s.allowScan)
}

func (s *Server) bootstrap(r *http.Request, p *registry.Principal) (int, any, error) {
	if err := decode(r, &struct{}{}); err != nil {
		return 0, nil, err
	}
	released, err := s.svc.Bootstrap(r.Context(), p)
	if err != nil {
		return 0, nil, err
	}
	if released == nil {
		released = []string{}
	}
	return http.StatusOK, &api.Bootstrapped{Released: released}, nil
}

func (s *Server) createPrincipal(r *http.Request, p *registry.Principal) (int, any, error) {
	var in api.NewPrincipal
	if err := decode(r, &in); err != nil {
		return 0, nil, err
	}
	err := s.svc.CreatePrincipal(r.Context(), p, registry.NewPrincipal{Name: in.Name, Type: in.Type, Admin: in.Admin, User: in.User, Grants: in.Grants})
	return http.StatusCreated, nil, err
}

func (s *Server) issueToken(r *http.Request, p *registry.Principal) (int, any, error) {
	var in api.TokenRequest
	if err := decode(r, &in); err != nil {
		return 0, nil, err
	}
	var exp *time.Time
	if in.ExpiresAt != "" {
		t, err := time.Parse(time.RFC3339, in.ExpiresAt)
		if err != nil {
			return 0, nil, badRequest("expiresAt: want RFC 3339, e.g. 2027-01-01T00:00:00Z")
		}
		exp = &t
	}
	tok, err := s.svc.IssueToken(r.Context(), p, r.PathValue("name"), exp)
	if err != nil {
		return 0, nil, err
	}
	return http.StatusCreated, &api.Token{Token: tok}, nil
}

func (s *Server) revokeTokens(r *http.Request, p *registry.Principal) (int, any, error) {
	n, err := s.svc.RevokeTokens(r.Context(), p, r.PathValue("name"))
	if err != nil {
		return 0, nil, err
	}
	return http.StatusOK, &api.Revoked{Revoked: n}, nil
}

func (s *Server) disable(r *http.Request, p *registry.Principal) (int, any, error) {
	if err := decode(r, &struct{}{}); err != nil {
		return 0, nil, err
	}
	return http.StatusOK, nil, s.svc.DisablePrincipal(r.Context(), p, r.PathValue("name"))
}

func (s *Server) createTeam(r *http.Request, p *registry.Principal) (int, any, error) {
	var in api.Team
	if err := decode(r, &in); err != nil {
		return 0, nil, err
	}
	return http.StatusCreated, nil, s.svc.CreateTeam(r.Context(), p, in.Name)
}

func (s *Server) setMember(r *http.Request, p *registry.Principal) (int, any, error) {
	var in api.Member
	if err := decode(r, &in); err != nil {
		return 0, nil, err
	}
	return http.StatusOK, nil, s.svc.SetMember(r.Context(), p, r.PathValue("team"), r.PathValue("user"), in.Role)
}

func (s *Server) removeMember(r *http.Request, p *registry.Principal) (int, any, error) {
	return http.StatusOK, nil, s.svc.RemoveMember(r.Context(), p, r.PathValue("team"), r.PathValue("user"))
}

func (s *Server) assignGroup(r *http.Request, p *registry.Principal) (int, any, error) {
	var in api.GroupAssign
	if err := decode(r, &in); err != nil {
		return 0, nil, err
	}
	return http.StatusCreated, nil, s.svc.AssignGroup(r.Context(), p, in.Group, registry.GroupOwner{User: in.User, Team: in.Team})
}

func (s *Server) reassignGroup(r *http.Request, p *registry.Principal) (int, any, error) {
	var in api.Reassign
	if err := decode(r, &in); err != nil {
		return 0, nil, err
	}
	out, err := s.svc.ReassignGroup(r.Context(), p, r.PathValue("group"), registry.GroupOwner{User: in.User, Team: in.Team}, in.Confirm)
	if err != nil {
		return 0, nil, err
	}
	return http.StatusOK, &api.Reassignment{Group: out.Group, From: out.From, To: out.To, Affected: out.Affected,
		Breaks: fromIssues(out.Breaks), Existing: out.Existing, Digest: out.Digest, Applied: out.Applied}, nil
}

func (s *Server) share(r *http.Request, p *registry.Principal) (int, any, error) {
	var in api.Share
	if err := decode(r, &in); err != nil {
		return 0, nil, err
	}
	shared, err := s.svc.Share(r.Context(), p, r.PathValue("coord"), in.Closure)
	if err != nil {
		return 0, nil, err
	}
	return http.StatusOK, &api.Shared{Shared: shared}, nil
}

// purge carries the most sensitive body Istando handles: the leaked text.
// It goes to the service and nowhere else; the request log never holds
// bodies, and the service never echoes it.
func (s *Server) purge(r *http.Request, p *registry.Principal) (int, any, error) {
	var in api.Purge
	if err := decode(r, &in); err != nil {
		return 0, nil, err
	}
	plan, err := s.svc.Purge(r.Context(), p, registry.PurgeRequest{Coord: r.PathValue("coord"), Reason: in.Reason, Scope: in.Scope,
		Leaked: in.Leaked, Confirm: in.Confirm})
	in.Leaked = ""
	if err != nil {
		return 0, nil, err
	}
	return http.StatusOK, &api.PurgePlan{Purged: plan.Purged, Deleted: plan.Deleted, Dependents: plan.Dependents,
		Unnamed: plan.Unnamed, Digest: plan.Digest, Applied: plan.Applied}, nil
}

func (s *Server) allowScan(r *http.Request, p *registry.Principal) (int, any, error) {
	var in api.AllowScan
	if err := decode(r, &in); err != nil {
		return 0, nil, err
	}
	return http.StatusOK, nil, s.svc.AllowScan(r.Context(), p, r.PathValue("coord"), in.Path, in.Rule, in.Span)
}
