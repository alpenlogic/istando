// Package api is Istando's REST API as it travels: the JSON request and
// response types, and a client. The API mirrors the MCP tools one to one
// (SPEC section 11). It imports nothing that touches the database, so
// istando-mcp and the istando CLI can use it without linking the store.
//
//	GET    /v1/health                         liveness (no token)
//	GET    /v1/kinds                          istando.list_kinds
//	POST   /v1/search                Query    istando.search
//	POST   /v1/index                 IndexQuery istando.get_index
//	POST   /v1/entries               Write    istando.create_snapshot
//	GET    /v1/entries/{coord}?depth=N        istando.get
//	PUT    /v1/entries/{coord}       Update   istando.update_snapshot
//	DELETE /v1/entries/{coord}?rev=N&mac=M    istando.delete_snapshot
//	GET    /v1/entries/{coord}/resolution?allowYanked=true   istando.resolve
//	POST   /v1/entries/{coord}/promote    Bound          istando.promote
//	POST   /v1/entries/{coord}/deprecate  StatusChange   istando.deprecate
//	POST   /v1/entries/{coord}/yank       StatusChange   istando.yank
//	POST   /v1/entries/{coord}/unyank                    istando.unyank
//	POST   /v1/entries/{coord}/tag        Tags           istando.tag
//	POST   /v1/entries/{coord}/untag      Tags           istando.untag
//	POST   /v1/entries/{coord}/relate     Relation       istando.relate
//	POST   /v1/entries/{coord}/unrelate   Relation       istando.unrelate
//	POST   /v1/entries/{coord}/name       Name           istando.set_name
//	POST   /v1/entries/{coord}/alias      Aliases        istando.alias
//	POST   /v1/entries/{coord}/unalias    Aliases        istando.unalias
//	GET    /v1/approver                                  your Touch ID approval key (null when none)
//	PUT    /v1/approver               Enroll             enroll it (people only; replacing asks the current key)
//
// Every request except health carries "Authorization: Bearer ist_…". A
// refusal is an Error with an HTTP status that matches its code.
package api

import (
	"fmt"
	"strings"
)

// Error codes: the registry's, plus the transport's own.
const (
	CodeInvalid         = "invalid"         // 422: the request or the entry fails validation
	CodeNotFound        = "not-found"       // 404: missing, or invisible to the caller
	CodeForbidden       = "forbidden"       // 403: visible, but the caller may not do this
	CodeConflict        = "conflict"        // 409: state changed or doesn't allow it
	CodeNeedsUser       = "needs-user"      // 403: a person confirms it; see NeedsUser
	CodeDeclined        = "declined"        // 403: the person declined a Touch ID approval, or didn't answer
	CodeUnauthenticated = "unauthenticated" // 401: bad, expired or revoked token
	CodeBadRequest      = "bad-request"     // 400: malformed JSON or parameters
	CodeInternal        = "internal"        // 500
)

// Error is a refused request.
type Error struct {
	Code      string     `json:"code"`
	Message   string     `json:"message"`
	Issues    []Issue    `json:"issues,omitempty"`
	NeedsUser *NeedsUser `json:"needsUser,omitempty"`
}

func (e *Error) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s: %s", e.Code, e.Message)
	for _, i := range e.Issues {
		b.WriteString("\n  ")
		b.WriteString(i.String())
	}
	if n := e.NeedsUser; n != nil && n.Command != "" {
		fmt.Fprintf(&b, "\n  a person runs: %s", n.Command)
		if len(n.Confirmers) > 0 {
			fmt.Fprintf(&b, " (one of: %s)", strings.Join(n.Confirmers, ", "))
		}
	}
	return b.String()
}

// Issue is one validation finding (DESIGN section 7).
type Issue struct {
	Layer   string `json:"layer"`
	Rule    string `json:"rule"`
	Path    string `json:"path,omitempty"`
	Line    int    `json:"line,omitempty"`
	Offset  int    `json:"offset,omitempty"`
	Scanner string `json:"scanner,omitempty"`
	Message string `json:"message"`
	Warning bool   `json:"warning,omitempty"`
}

func (i Issue) String() string {
	s := "layer " + i.Layer + " " + i.Rule
	if i.Path != "" {
		s += " at " + i.Path
	}
	if i.Warning {
		s += " (warning)"
	}
	return s + ": " + i.Message
}

// NeedsUser is what an agent gets instead of a flat denial: who can
// confirm, and the exact command, bound to the revision and MAC the
// agent saw.
type NeedsUser struct {
	Action     string   `json:"action"`
	Coord      string   `json:"coord,omitempty"`
	Rev        int64    `json:"rev,omitempty"`
	MAC        string   `json:"mac,omitempty"`
	Tags       []string `json:"tags,omitempty"`
	Confirmers []string `json:"confirmers,omitempty"`
	Command    string   `json:"command,omitempty"`
}

// Related is a manual edge requested in a write.
type Related struct {
	Ref      string `json:"ref"`
	Relation string `json:"relation"`
}

// Write is a SNAPSHOT as the caller sends it. Bodies are text: every
// kind's content type is.
type Write struct {
	GroupID     string         `json:"groupId"`
	ArtifactID  string         `json:"artifactId"`
	Version     string         `json:"version"`
	Kind        string         `json:"kind"`
	Summary     string         `json:"summary,omitempty"`
	Tags        []string       `json:"tags,omitempty"`
	Related     []Related      `json:"related,omitempty"`
	Metadata    map[string]any `json:"metadata,omitempty"`
	ContentType string         `json:"contentType,omitempty"`
	Body        string         `json:"body,omitempty"`
}

// Update is an update_snapshot request: the revision the caller based its
// edit on, and the whole new SNAPSHOT.
type Update struct {
	BaseRev int64 `json:"baseRev"`
	Write
}

// Written is the outcome of a SNAPSHOT write.
type Written struct {
	Coord    string  `json:"coord"`
	Rev      int64   `json:"rev"`
	MAC      string  `json:"mac"`
	Warnings []Issue `json:"warnings,omitempty"`
}

// Bound names the SNAPSHOT content a person confirmed. An agent's
// promote leaves it empty and gets needs-user.
type Bound struct {
	Rev int64  `json:"rev,omitempty"`
	MAC string `json:"mac,omitempty"`
	// Reason is an agent's own words, shown on the Touch ID sheet as theirs.
	Reason string `json:"reason,omitempty"`
}

// Promoted is the outcome of a promotion.
type Promoted struct {
	Coord      string `json:"coord"`
	From       string `json:"from"`
	ApprovedBy string `json:"approvedBy,omitempty"` // approved with Touch ID
}

// Deleted is the outcome of a SNAPSHOT delete.
type Deleted struct {
	Coord      string   `json:"coord"`
	Dependents []string `json:"dependents,omitempty"`
	ApprovedBy string   `json:"approvedBy,omitempty"` // approved with Touch ID
}

// Approver is a person's enrolled Touch ID approval key (nod).
type Approver struct {
	User        string `json:"user"`
	PublicKey   string `json:"publicKey"`
	Fingerprint string `json:"fingerprint"`
	EnrolledAt  string `json:"enrolledAt"`
}

// Enroll is an approver enroll request: the line nod enroll printed.
type Enroll struct {
	PublicKey string `json:"publicKey"`
}

// StatusChange is a deprecate or yank request.
type StatusChange struct {
	Reason      string `json:"reason"`
	Replacement string `json:"replacement,omitempty"` // deprecate only
}

// Tags is a tag or untag request.
type Tags struct {
	Tags []string `json:"tags"`
}

// Name is a set_name request; the path's coordinate is the artifact
// (groupId:artifactId). An empty name clears it.
type Name struct {
	Name string `json:"name"`
}

// Aliases is an alias or unalias request on the path's artifact.
type Aliases struct {
	Aliases []string `json:"aliases"`
}

// Relation is a relate or unrelate request; the subject is the path's
// coordinate (any coordinate of the artifact).
type Relation struct {
	Relation string `json:"relation"`
	Ref      string `json:"ref"`
}

// Kind is a kind as list_kinds reports it.
type Kind struct {
	Name             string   `json:"name"`
	Coord            string   `json:"coord"`
	Summary          string   `json:"summary,omitempty"`
	ContentTypes     []string `json:"contentTypes"`
	MinRole          string   `json:"minRole"`
	AgentsMayPromote bool     `json:"agentsMayPromote"`
}

// Kinds is the list_kinds response.
type Kinds struct {
	Kinds []Kind `json:"kinds"`
}

// Query is a search (DESIGN sections 2-5).
type Query struct {
	GroupID    string   `json:"groupId,omitempty"`
	ArtifactID string   `json:"artifactId,omitempty"`
	Kind       []string `json:"kind,omitempty"`
	Version    string   `json:"version,omitempty"`
	All        bool     `json:"all,omitempty"`
	// IncludeSnapshots is accepted and ignored, so search tools from
	// before the current-versions default keep working.
	IncludeSnapshots bool     `json:"includeSnapshots,omitempty"`
	Status           string   `json:"status,omitempty"`
	TagsAll          []string `json:"tagsAll,omitempty"`
	TagsAny          []string `json:"tagsAny,omitempty"`
	TagsNone         []string `json:"tagsNone,omitempty"`
	Text             string   `json:"text,omitempty"`
	Audience         []string `json:"audience,omitempty"`
	Latest           bool     `json:"latest,omitempty"`
	LatestMatching   bool     `json:"latestMatching,omitempty"`
	Limit            int      `json:"limit,omitempty"`
	Cursor           string   `json:"cursor,omitempty"`
}

// Hit is one search result.
type Hit struct {
	Coord      string   `json:"coord"`
	Kind       string   `json:"kind"`
	Version    string   `json:"version"`
	State      string   `json:"state"`
	Status     string   `json:"status"`
	Audience   string   `json:"audience"`
	Summary    string   `json:"summary,omitempty"`
	Tags       []string `json:"tags,omitempty"`
	Author     string   `json:"author,omitempty"`
	Promoter   string   `json:"promoter,omitempty"`
	ReleasedAt string   `json:"releasedAt,omitempty"`
	Related    int      `json:"related"`
}

// Results is a page of hits; Next is empty on the last page.
type Results struct {
	Hits []Hit  `json:"hits"`
	Next string `json:"next,omitempty"`
}

// IndexQuery asks for the index: by default each artifact's newest
// active release, plus its newest SNAPSHOT when that is newer.
type IndexQuery struct {
	GroupID    string   `json:"groupId,omitempty"`
	ArtifactID string   `json:"artifactId,omitempty"`
	Kind       []string `json:"kind,omitempty"`
	Text       string   `json:"text,omitempty"`
	Status     string   `json:"status,omitempty"`
	All        bool     `json:"all,omitempty"`
	Tombstones bool     `json:"tombstones,omitempty"`
	Limit      int      `json:"limit,omitempty"`
	Cursor     string   `json:"cursor,omitempty"`
}

// IndexEntry is one line of the index. Status is empty when active.
type IndexEntry struct {
	Coord   string   `json:"coord"`
	Name    string   `json:"name"`
	Aliases []string `json:"aliases,omitempty"`
	Summary string   `json:"summary,omitempty"`
	Status  string   `json:"status,omitempty"`
}

// Index is a page of the index; Next is empty on the last page.
type Index struct {
	Entries []IndexEntry `json:"entries"`
	Next    string       `json:"next,omitempty"`
}

// Entry is a stored version as the caller sees it, with its provenance
// and neighborhood.
type Entry struct {
	Coord        string         `json:"coord"`
	ResolvedFrom string         `json:"resolvedFrom,omitempty"`
	Name         string         `json:"name,omitempty"`
	Aliases      []string       `json:"aliases,omitempty"`
	Kind         string         `json:"kind"`
	State        string         `json:"state"`
	Status       string         `json:"status"`
	StatusReason string         `json:"statusReason,omitempty"`
	ReplacedBy   string         `json:"replacedBy,omitempty"`
	Shared       bool           `json:"shared,omitempty"`
	Summary      string         `json:"summary,omitempty"`
	Tags         []string       `json:"tags,omitempty"`
	Metadata     map[string]any `json:"metadata,omitempty"`
	ContentType  string         `json:"contentType,omitempty"`
	Body         string         `json:"body,omitempty"`
	Rev          int64          `json:"rev,omitempty"`
	MAC          string         `json:"mac,omitempty"`
	Author       string         `json:"author,omitempty"`
	Promoter     string         `json:"promoter,omitempty"`
	ReleasedAt   string         `json:"releasedAt,omitempty"`
	PurgedBy     string         `json:"purgedBy,omitempty"`
	PurgedAt     string         `json:"purgedAt,omitempty"`
	// Neighbors lists edges, not distinct entries.
	Neighbors []Neighbor `json:"neighbors,omitempty"`
	Truncated bool       `json:"truncated,omitempty"`
	// Problems, on a SNAPSHOT: what fails or warns if checked now.
	Problems []Issue `json:"problems,omitempty"`
}

// Neighbor is an entry one or more edges away.
type Neighbor struct {
	Depth     int      `json:"depth"`
	From      string   `json:"from"`
	Relation  string   `json:"relation"`
	Direction string   `json:"direction"`
	Origin    string   `json:"origin"`
	Field     string   `json:"field,omitempty"`
	Coord     string   `json:"coord"`
	Dangling  bool     `json:"dangling,omitempty"`
	Kind      string   `json:"kind,omitempty"`
	Summary   string   `json:"summary,omitempty"`
	Tags      []string `json:"tags,omitempty"`
	Status    string   `json:"status,omitempty"`
}

// Resolved is one entry in a resolution.
type Resolved struct {
	Coord   string   `json:"coord"`
	Kind    string   `json:"kind"`
	Status  string   `json:"status"`
	Via     []string `json:"via,omitempty"`
	Field   string   `json:"field,omitempty"`
	Written string   `json:"written,omitempty"`
}

// Resolution is the transitive closure of an entry's dependencies.
type Resolution struct {
	Root     string     `json:"root"`
	Entries  []Resolved `json:"entries"`
	Warnings []string   `json:"warnings,omitempty"`
}

// People-only routes (milestone 7). An agent's token gets needs-user or
// forbidden on every one of them.
//
//	POST   /v1/bootstrap                                       Bootstrapped
//	POST   /v1/principals                  NewPrincipal
//	POST   /v1/principals/{name}/tokens    TokenRequest        Token
//	DELETE /v1/principals/{name}/tokens                        Revoked
//	POST   /v1/principals/{name}/disable
//	POST   /v1/teams                       Team
//	PUT    /v1/teams/{team}/members/{user} Member
//	DELETE /v1/teams/{team}/members/{user}
//	POST   /v1/groups                      GroupAssign
//	POST   /v1/groups/{group}/reassign     Reassign            Reassignment
//	POST   /v1/entries/{coord}/share       Share               Shared
//	POST   /v1/entries/{coord}/purge       Purge               PurgePlan
//	POST   /v1/entries/{coord}/allow-scan  AllowScan

// Bootstrapped lists what bootstrap released.
type Bootstrapped struct {
	Released []string `json:"released"`
}

// NewPrincipal creates a user, an agent (of a user) or a system account.
type NewPrincipal struct {
	Name   string   `json:"name"`
	Type   string   `json:"type"`
	Admin  bool     `json:"admin,omitempty"`
	User   string   `json:"user,omitempty"`
	Grants []string `json:"grants,omitempty"`
}

// TokenRequest issues a token; ExpiresAt (RFC 3339) is optional.
type TokenRequest struct {
	ExpiresAt string `json:"expiresAt,omitempty"`
	// NoAdmin: the token carries none of the principal's admin rights.
	NoAdmin bool `json:"noAdmin,omitempty"`
}

// Token is a new token, shown once.
type Token struct {
	Token string `json:"token"`
}

// Revoked counts revoked tokens.
type Revoked struct {
	Revoked int64 `json:"revoked"`
}

// Team names a new team.
type Team struct {
	Name string `json:"name"`
}

// Member sets a team member's role: member or maintainer.
type Member struct {
	Role string `json:"role"`
}

// GroupAssign gives a new group an owner: a user or a team.
type GroupAssign struct {
	Group string `json:"group"`
	User  string `json:"user,omitempty"`
	Team  string `json:"team,omitempty"`
}

// Reassign moves a group to a new owner. Without Confirm nothing changes
// and the response says what would; Confirm carries that response's
// Digest, and a report that has changed since is refused.
type Reassign struct {
	User    string `json:"user,omitempty"`
	Team    string `json:"team,omitempty"`
	Confirm string `json:"confirm,omitempty"`
}

// Reassignment is what a group reassignment changes or breaks.
type Reassignment struct {
	Group    string   `json:"group"`
	From     string   `json:"from"`
	To       string   `json:"to"`
	Affected []string `json:"affected,omitempty"`
	Breaks   []Issue  `json:"breaks,omitempty"`
	Existing int      `json:"existing,omitempty"` // R5 breaks already there among the same entries
	Digest   string   `json:"digest"`
	Applied  bool     `json:"applied"`
}

// Share shares a release with every user; Closure shares what it
// references too.
type Share struct {
	Closure bool `json:"closure,omitempty"`
}

// Shared lists what was shared.
type Shared struct {
	Shared []string `json:"shared"`
}

// Purge removes released content for good. Leaked is matched in memory
// and never stored, logged or echoed. Without Confirm nothing changes and
// the response is the plan; Confirm carries the plan's Digest.
type Purge struct {
	Reason  string `json:"reason"`
	Scope   string `json:"scope,omitempty"` // version, later, artifact or all
	Leaked  string `json:"leaked,omitempty"`
	Confirm string `json:"confirm,omitempty"`
}

// PurgePlan is what a purge removes.
type PurgePlan struct {
	Purged     []string `json:"purged,omitempty"`
	Deleted    []string `json:"deleted,omitempty"`
	Dependents []string `json:"dependents,omitempty"`
	Unnamed    []string `json:"unnamed,omitempty"`
	Digest     string   `json:"digest"`
	Applied    bool     `json:"applied"`
}

// AllowScan approves a scanner false positive: the span that triggered
// rule at path. The span is held in memory only.
type AllowScan struct {
	Path string `json:"path"`
	Rule string `json:"rule"`
	Span string `json:"span"`
}
