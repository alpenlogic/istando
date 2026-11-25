package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// maxResponse bounds what the client reads back.
const maxResponse = 16 << 20

// Client calls istando-server. It holds one token; it never logs it.
type Client struct {
	BaseURL string // e.g. http://127.0.0.1:8740
	Token   string
	HTTP    *http.Client // nil: http.DefaultClient
}

// do sends one request. in, when not nil, is the JSON body; out, when not
// nil, receives the JSON response. A refusal comes back as *Error.
func (c *Client) do(ctx context.Context, method, path string, query url.Values, in, out any) error {
	u := strings.TrimSuffix(c.BaseURL, "/") + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		e := &Error{}
		if err := json.Unmarshal(b, e); err != nil || e.Code == "" {
			return &Error{Code: CodeInternal, Message: fmt.Sprintf("istando-server answered %s", resp.Status)}
		}
		return e
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(b, out); err != nil {
		return fmt.Errorf("istando-server sent an unreadable response: %w", err)
	}
	return nil
}

func entryPath(coord string, action ...string) string {
	p := "/v1/entries/" + url.PathEscape(coord)
	for _, a := range action {
		p += "/" + a
	}
	return p
}

// Health checks the server is up and its database reachable.
func (c *Client) Health(ctx context.Context) error {
	return c.do(ctx, http.MethodGet, "/v1/health", nil, nil, nil)
}

// ListKinds is istando.list_kinds.
func (c *Client) ListKinds(ctx context.Context) (*Kinds, error) {
	out := &Kinds{}
	return out, c.do(ctx, http.MethodGet, "/v1/kinds", nil, nil, out)
}

// Search is istando.search.
func (c *Client) Search(ctx context.Context, q Query) (*Results, error) {
	out := &Results{}
	return out, c.do(ctx, http.MethodPost, "/v1/search", nil, q, out)
}

// Index is istando.get_index.
func (c *Client) Index(ctx context.Context, q IndexQuery) (*Index, error) {
	out := &Index{}
	return out, c.do(ctx, http.MethodPost, "/v1/index", nil, q, out)
}

// Get is istando.get; depth 0 means the server's default.
func (c *Client) Get(ctx context.Context, coord string, depth int) (*Entry, error) {
	var q url.Values
	if depth != 0 {
		q = url.Values{"depth": {strconv.Itoa(depth)}}
	}
	out := &Entry{}
	return out, c.do(ctx, http.MethodGet, entryPath(coord), q, nil, out)
}

// Resolve is istando.resolve.
func (c *Client) Resolve(ctx context.Context, coord string, allowYanked bool) (*Resolution, error) {
	var q url.Values
	if allowYanked {
		q = url.Values{"allowYanked": {"true"}}
	}
	out := &Resolution{}
	return out, c.do(ctx, http.MethodGet, entryPath(coord, "resolution"), q, nil, out)
}

// Create is istando.create_snapshot.
func (c *Client) Create(ctx context.Context, w Write) (*Written, error) {
	out := &Written{}
	return out, c.do(ctx, http.MethodPost, "/v1/entries", nil, w, out)
}

// Update is istando.update_snapshot.
func (c *Client) Update(ctx context.Context, coord string, u Update) (*Written, error) {
	out := &Written{}
	return out, c.do(ctx, http.MethodPut, entryPath(coord), nil, u, out)
}

// Delete is istando.delete_snapshot. An agent leaves b empty and gets
// needs-user.
func (c *Client) Delete(ctx context.Context, coord string, b Bound) (*Deleted, error) {
	q := url.Values{}
	if b.Rev != 0 {
		q.Set("rev", strconv.FormatInt(b.Rev, 10))
	}
	if b.MAC != "" {
		q.Set("mac", b.MAC)
	}
	if b.Reason != "" {
		q.Set("reason", b.Reason)
	}
	out := &Deleted{}
	return out, c.do(ctx, http.MethodDelete, entryPath(coord), q, nil, out)
}

// Promote is istando.promote.
func (c *Client) Promote(ctx context.Context, coord string, b Bound) (*Promoted, error) {
	out := &Promoted{}
	return out, c.do(ctx, http.MethodPost, entryPath(coord, "promote"), nil, b, out)
}

// Approver returns your enrolled approval key, or nil when none is
// enrolled (the server answers {} then).
func (c *Client) Approver(ctx context.Context) (*Approver, error) {
	out := &Approver{}
	if err := c.do(ctx, http.MethodGet, "/v1/approver", nil, nil, out); err != nil {
		return nil, err
	}
	if out.Fingerprint == "" {
		return nil, nil
	}
	return out, nil
}

// EnrollApprover enrolls your approval key from nod's public key line.
func (c *Client) EnrollApprover(ctx context.Context, line string) (*Approver, error) {
	out := &Approver{}
	return out, c.do(ctx, http.MethodPut, "/v1/approver", nil, Enroll{PublicKey: line}, out)
}

// Deprecate is istando.deprecate.
func (c *Client) Deprecate(ctx context.Context, coord, reason, replacement string) error {
	return c.do(ctx, http.MethodPost, entryPath(coord, "deprecate"), nil, StatusChange{Reason: reason, Replacement: replacement}, nil)
}

// Yank is istando.yank.
func (c *Client) Yank(ctx context.Context, coord, reason string) error {
	return c.do(ctx, http.MethodPost, entryPath(coord, "yank"), nil, StatusChange{Reason: reason}, nil)
}

// Unyank is istando.unyank.
func (c *Client) Unyank(ctx context.Context, coord string) error {
	return c.do(ctx, http.MethodPost, entryPath(coord, "unyank"), nil, struct{}{}, nil)
}

// Tag is istando.tag.
func (c *Client) Tag(ctx context.Context, coord string, tags []string) error {
	return c.do(ctx, http.MethodPost, entryPath(coord, "tag"), nil, Tags{Tags: tags}, nil)
}

// Untag is istando.untag.
func (c *Client) Untag(ctx context.Context, coord string, tags []string) error {
	return c.do(ctx, http.MethodPost, entryPath(coord, "untag"), nil, Tags{Tags: tags}, nil)
}

// Relate is istando.relate.
func (c *Client) Relate(ctx context.Context, subject, relation, ref string) error {
	return c.do(ctx, http.MethodPost, entryPath(subject, "relate"), nil, Relation{Relation: relation, Ref: ref}, nil)
}

// SetName is istando.set_name.
func (c *Client) SetName(ctx context.Context, subject, name string) error {
	return c.do(ctx, http.MethodPost, entryPath(subject, "name"), nil, Name{Name: name}, nil)
}

// Alias is istando.alias.
func (c *Client) Alias(ctx context.Context, subject string, aliases []string) error {
	return c.do(ctx, http.MethodPost, entryPath(subject, "alias"), nil, Aliases{Aliases: aliases}, nil)
}

// Unalias is istando.unalias.
func (c *Client) Unalias(ctx context.Context, subject string, aliases []string) error {
	return c.do(ctx, http.MethodPost, entryPath(subject, "unalias"), nil, Aliases{Aliases: aliases}, nil)
}

// Unrelate is istando.unrelate.
func (c *Client) Unrelate(ctx context.Context, subject, relation, ref string) error {
	return c.do(ctx, http.MethodPost, entryPath(subject, "unrelate"), nil, Relation{Relation: relation, Ref: ref}, nil)
}

// IsCode reports whether err is a refusal with the given code.
func IsCode(err error, code string) bool {
	var e *Error
	return errors.As(err, &e) && e.Code == code
}
