package api

import (
	"context"
	"net/http"
	"net/url"
)

// Bootstrap releases the built-in kinds and relations.
func (c *Client) Bootstrap(ctx context.Context) (*Bootstrapped, error) {
	out := &Bootstrapped{}
	return out, c.do(ctx, http.MethodPost, "/v1/bootstrap", nil, struct{}{}, out)
}

// CreatePrincipal creates a user, agent or system account.
func (c *Client) CreatePrincipal(ctx context.Context, p NewPrincipal) error {
	return c.do(ctx, http.MethodPost, "/v1/principals", nil, p, nil)
}

// IssueToken issues a token for a principal.
func (c *Client) IssueToken(ctx context.Context, name string, req TokenRequest) (*Token, error) {
	out := &Token{}
	return out, c.do(ctx, http.MethodPost, "/v1/principals/"+url.PathEscape(name)+"/tokens", nil, req, out)
}

// RevokeTokens revokes every live token of a principal.
func (c *Client) RevokeTokens(ctx context.Context, name string) (*Revoked, error) {
	out := &Revoked{}
	return out, c.do(ctx, http.MethodDelete, "/v1/principals/"+url.PathEscape(name)+"/tokens", nil, nil, out)
}

// DisablePrincipal disables a principal (and a user's agents).
func (c *Client) DisablePrincipal(ctx context.Context, name string) error {
	return c.do(ctx, http.MethodPost, "/v1/principals/"+url.PathEscape(name)+"/disable", nil, struct{}{}, nil)
}

// CreateTeam creates a team.
func (c *Client) CreateTeam(ctx context.Context, name string) error {
	return c.do(ctx, http.MethodPost, "/v1/teams", nil, Team{Name: name}, nil)
}

func memberPath(team, user string) string {
	return "/v1/teams/" + url.PathEscape(team) + "/members/" + url.PathEscape(user)
}

// SetMember adds a user to a team or changes their role.
func (c *Client) SetMember(ctx context.Context, team, user, role string) error {
	return c.do(ctx, http.MethodPut, memberPath(team, user), nil, Member{Role: role}, nil)
}

// RemoveMember takes a user off a team.
func (c *Client) RemoveMember(ctx context.Context, team, user string) error {
	return c.do(ctx, http.MethodDelete, memberPath(team, user), nil, nil, nil)
}

// AssignGroup gives a new group an owner.
func (c *Client) AssignGroup(ctx context.Context, a GroupAssign) error {
	return c.do(ctx, http.MethodPost, "/v1/groups", nil, a, nil)
}

// ReassignGroup moves a group to a new owner, or reports what that would
// do when r.Confirm is false.
func (c *Client) ReassignGroup(ctx context.Context, group string, r Reassign) (*Reassignment, error) {
	out := &Reassignment{}
	return out, c.do(ctx, http.MethodPost, "/v1/groups/"+url.PathEscape(group)+"/reassign", nil, r, out)
}

// Share shares a release with every user.
func (c *Client) Share(ctx context.Context, coord string, closure bool) (*Shared, error) {
	out := &Shared{}
	return out, c.do(ctx, http.MethodPost, entryPath(coord, "share"), nil, Share{Closure: closure}, out)
}

// Purge purges a release, or returns the plan when p.Confirm is false.
func (c *Client) Purge(ctx context.Context, coord string, p Purge) (*PurgePlan, error) {
	out := &PurgePlan{}
	return out, c.do(ctx, http.MethodPost, entryPath(coord, "purge"), nil, p, out)
}

// AllowScan approves a scanner false positive on a version.
func (c *Client) AllowScan(ctx context.Context, coord string, a AllowScan) error {
	return c.do(ctx, http.MethodPost, entryPath(coord, "allow-scan"), nil, a, nil)
}
