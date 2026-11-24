package validate

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/alpenlogic/htg/internal/jschema"
)

// rules is layer 3: references (R1, R2, R4) and the kind rules. R3 (the
// scanners) runs last, over every field; R7 runs first, in limits.
func (v *Validator) rules(ctx context.Context, e *Entry, k *Kind, body any, m Mode, r *Result) error {
	if err := v.references(ctx, e, k, m, r); err != nil {
		return err
	}
	md := nonNil(e.Metadata)
	switch k.Coord {
	case KindKind:
		return v.ruleK1(ctx, e, r)
	case "registry.kind:agent":
		ruleA3(e, md, r)
		return v.ruleA2(ctx, e, md, r)
	case "registry.kind:task":
		return v.ruleA2(ctx, e, md, r)
	case "registry.kind:dataset":
		return v.ruleD2(ctx, e, md, r)
	case "registry.kind:git":
		ruleG1(e, md, releasing(e, m), r)
	case "registry.kind:prompt":
		ruleP1(e, md, r)
	case "registry.kind:workflow":
		ruleW1(md, r)
	}
	return nil
}

// ruleK1: kind entries live in registry.kind (built-in definitions only)
// or registry.kind.added, names are unique across both, and a kind's own
// schemas compile.
func (v *Validator) ruleK1(ctx context.Context, e *Entry, r *Result) error {
	name := e.ArtifactID
	switch e.GroupID {
	case KindGroup:
		if !v.builtins[name] {
			r.add(Issue{Layer: "3", Rule: "K1", Path: "artifactId", Msg: fmt.Sprintf("registry.kind holds built-in kinds only; add %q in %s", name, AddedKindGroup)})
		}
	case AddedKindGroup:
		if v.builtins[name] {
			r.add(Issue{Layer: "3", Rule: "K1", Path: "artifactId", Msg: fmt.Sprintf("%q is a built-in kind name", name)})
		}
		if reserved, _ := e.Metadata["reserved"].(bool); reserved {
			r.add(Issue{Layer: "3", Rule: "K1", Path: "metadata.reserved", Msg: "added kinds are not reserved"})
		}
	default:
		r.add(Issue{Layer: "3", Rule: "K1", Path: "groupId", Msg: "kinds live in registry.kind or registry.kind.added"})
		return nil
	}
	if g, ok, err := v.reg.KindIn(ctx, name); err != nil {
		return err
	} else if ok && g != e.GroupID {
		r.add(Issue{Layer: "3", Rule: "K1", Path: "artifactId", Msg: fmt.Sprintf("a kind named %q already exists in %s", name, g)})
	}
	if _, err := ParseKind(e.GroupID, name, nonNil(e.Metadata)); err != nil {
		r.add(Issue{Layer: "3", Rule: "K1", Path: "metadata", Msg: err.Error()})
	}
	for _, key := range []string{"metadataSchema", "contentSchema"} {
		doc, ok := e.Metadata[key]
		if !ok {
			continue
		}
		if _, err := v.jc.Compile(doc, jschema.Options{KindDefinition: true}); err != nil {
			schemaIssues(err, "3", "metadata."+key, r)
		}
	}
	return nil
}

// ruleA3: an agent has exactly one system prompt, a non-empty body or a
// promptRef.
func ruleA3(e *Entry, md map[string]any, r *Result) {
	_, ref := md["promptRef"]
	body := strings.TrimSpace(string(e.Body)) != ""
	switch {
	case ref && body:
		r.add(Issue{Layer: "3", Rule: "A3", Path: "body", Msg: "an agent has one system prompt: the body or promptRef, not both"})
	case !ref && !body:
		r.add(Issue{Layer: "3", Rule: "A3", Path: "body", Msg: "an agent needs a system prompt: a non-empty body or promptRef"})
	}
}

// ruleA2: each toolRef names a tool its service release lists, and a
// task's tools are a subset of its agent's. A missing service is R1's
// finding.
func (v *Validator) ruleA2(ctx context.Context, e *Entry, md map[string]any, r *Result) error {
	tools := stringList(md["tools"])
	for i, ref := range tools {
		svc, tool, _ := strings.Cut(ref, "#")
		t, ok, err := v.reg.Resolve(ctx, svc)
		if err != nil {
			return err
		}
		if !ok || t.Kind != "registry.kind:service" {
			continue
		}
		var names []string
		list, _ := t.Metadata["tools"].([]any)
		for _, x := range list {
			if m, ok := x.(map[string]any); ok {
				if n, ok := m["name"].(string); ok {
					names = append(names, n)
				}
			}
		}
		if !slices.Contains(names, tool) {
			r.add(Issue{Layer: "3", Rule: "A2", Path: fmt.Sprintf("metadata.tools[%d]", i), Msg: fmt.Sprintf("%s (%s) has no tool %q", svc, t.Coord, tool)})
		}
	}
	agentRef, ok := md["agentRef"].(string)
	if !ok || e.Kind != "registry.kind:task" || len(tools) == 0 {
		return nil
	}
	a, ok, err := v.reg.Resolve(ctx, agentRef)
	if err != nil || !ok || a.Kind != "registry.kind:agent" {
		return err
	}
	allowed := stringList(a.Metadata["tools"])
	for i, ref := range tools {
		if !slices.Contains(allowed, ref) {
			r.add(Issue{Layer: "3", Rule: "A2", Path: fmt.Sprintf("metadata.tools[%d]", i), Msg: fmt.Sprintf("%s is not one of agent %s's tools", ref, agentRef)})
		}
	}
	return nil
}

// ruleD2: two datasets can't share a uri prefix. (D1, accessVia is a
// service, is the refField's target kind, checked by R1.)
func (v *Validator) ruleD2(ctx context.Context, e *Entry, md map[string]any, r *Result) error {
	uri, _ := md["uri"].(string)
	if uri == "" {
		return nil
	}
	others, err := v.reg.DatasetURIs(ctx, e.GroupID+":"+e.ArtifactID)
	if err != nil {
		return err
	}
	keys := make([]string, 0, len(others))
	for k := range others {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		o := others[k]
		if strings.HasPrefix(uri, o) || strings.HasPrefix(o, uri) {
			r.add(Issue{Layer: "3", Rule: "D2", Path: "metadata.uri", Msg: fmt.Sprintf("overlaps dataset %s (%s)", k, o)})
		}
	}
	return nil
}

var (
	fullSHA  = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)
	scpStyle = regexp.MustCompile(`^[a-z_][a-z0-9_-]*@[^/@:?#\s]+:[^\s@?#]+$`)
)

// ruleG1: a git uri carries no credentials, query or fragment; path is
// relative without ".."; a release pins a full commit SHA.
func ruleG1(e *Entry, md map[string]any, release bool, r *Result) {
	if uri, ok := md["uri"].(string); ok {
		if msg := gitURIProblem(uri); msg != "" {
			r.add(Issue{Layer: "3", Rule: "G1", Path: "metadata.uri", Msg: msg})
		}
	}
	if p, ok := md["path"].(string); ok {
		for _, seg := range strings.Split(p, "/") {
			if seg == ".." {
				r.add(Issue{Layer: "3", Rule: "G1", Path: "metadata.path", Msg: `path may not contain ".."`})
				break
			}
		}
		if strings.HasPrefix(p, "/") {
			r.add(Issue{Layer: "3", Rule: "G1", Path: "metadata.path", Msg: "path is relative to the repository root"})
		}
	}
	if c, ok := md["commit"].(string); ok && release && !fullSHA.MatchString(c) {
		r.add(Issue{Layer: "3", Rule: "G1", Path: "metadata.commit", Msg: "a release pins commit to a full SHA (40 or 64 hex); a SNAPSHOT may name a branch"})
	}
}

func gitURIProblem(uri string) string {
	if scpStyle.MatchString(uri) {
		return ""
	}
	u, err := url.Parse(uri)
	switch {
	case err != nil:
		return "not a valid URI"
	case u.Scheme != "https" && u.Scheme != "ssh":
		return "use https://, ssh:// or git@host:path"
	case u.User != nil && (u.Scheme == "https" || hasPassword(u)):
		return "no credentials in the uri; use credentialRef for private repositories"
	case u.RawQuery != "" || u.ForceQuery:
		return "no query string in the uri"
	case u.Fragment != "" || strings.Contains(uri, "#"):
		return "no fragment in the uri"
	}
	return ""
}

func hasPassword(u *url.URL) bool { _, ok := u.User.Password(); return ok }

var promptVar = regexp.MustCompile(`\{\{\s*([^{}]*?)\s*\}\}`)
var varName = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// ruleP1: every {{var}} in a prompt body is declared, and every required
// variable appears.
func ruleP1(e *Entry, md map[string]any, r *Result) {
	declared := map[string]bool{} // name -> required
	list, _ := md["variables"].([]any)
	for _, x := range list {
		m, _ := x.(map[string]any)
		n, _ := m["name"].(string)
		req, has := m["required"].(bool)
		declared[n] = !has || req
	}
	used := map[string]bool{}
	for _, mm := range promptVar.FindAllStringSubmatch(string(e.Body), -1) {
		n := mm[1]
		if !varName.MatchString(n) {
			r.add(Issue{Layer: "3", Rule: "P1", Path: "body", Msg: fmt.Sprintf("{{%s}} is not a variable name (lower case, digits, _)", n)})
			continue
		}
		used[n] = true
		if _, ok := declared[n]; !ok {
			r.add(Issue{Layer: "3", Rule: "P1", Path: "body", Msg: fmt.Sprintf("{{%s}} is not declared in variables", n)})
		}
	}
	names := make([]string, 0, len(declared))
	for n := range declared {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if declared[n] && !used[n] {
			r.add(Issue{Layer: "3", Rule: "P1", Path: "metadata.variables", Msg: fmt.Sprintf("required variable %q does not appear in the body", n)})
		}
	}
}

// stepRef matches steps.<id> in a CEL expression.
var stepRef = regexp.MustCompile(`\bsteps\.([a-z][a-z0-9-]*)`)

// ruleW1: steps[].after forms a DAG over existing step ids; when and
// input expressions reference only earlier steps' outputs and the
// workflow input. CEL is checked for syntax shape only in beta.1
// (balanced brackets and quotes), not compiled.
func ruleW1(md map[string]any, r *Result) {
	steps, _ := md["steps"].([]any)
	ids := map[string]int{}
	after := map[string][]string{}
	for i, x := range steps {
		s, _ := x.(map[string]any)
		id, _ := s["id"].(string)
		if _, dup := ids[id]; dup {
			r.add(Issue{Layer: "3", Rule: "W1", Path: fmt.Sprintf("metadata.steps[%d].id", i), Msg: fmt.Sprintf("duplicate step id %q", id)})
		}
		ids[id] = i
		after[id] = stringList(s["after"])
	}
	for i, x := range steps {
		s, _ := x.(map[string]any)
		id, _ := s["id"].(string)
		for _, a := range after[id] {
			if _, ok := ids[a]; !ok {
				r.add(Issue{Layer: "3", Rule: "W1", Path: fmt.Sprintf("metadata.steps[%d].after", i), Msg: fmt.Sprintf("no step %q", a)})
			}
		}
	}
	// Cycle check (depth-first, three colours).
	state := map[string]int{}
	var visit func(id string) bool
	visit = func(id string) bool {
		switch state[id] {
		case 1:
			return true
		case 2:
			return false
		}
		state[id] = 1
		for _, a := range after[id] {
			if _, ok := ids[a]; ok && visit(a) {
				return true
			}
		}
		state[id] = 2
		return false
	}
	for i, x := range steps {
		s, _ := x.(map[string]any)
		id, _ := s["id"].(string)
		if visit(id) {
			r.add(Issue{Layer: "3", Rule: "W1", Path: fmt.Sprintf("metadata.steps[%d].after", i), Msg: "steps' after lists form a cycle"})
			break
		}
	}
	// Expressions: earlier (ancestor) steps only.
	ancestors := func(id string) map[string]bool {
		seen := map[string]bool{}
		var walk func(string)
		walk = func(s string) {
			for _, a := range after[s] {
				if !seen[a] {
					seen[a] = true
					walk(a)
				}
			}
		}
		walk(id)
		return seen
	}
	for i, x := range steps {
		s, _ := x.(map[string]any)
		id, _ := s["id"].(string)
		anc := ancestors(id)
		check := func(expr, path string) {
			if msg := celShape(expr); msg != "" {
				r.add(Issue{Layer: "3", Rule: "W1", Path: path, Msg: msg})
			}
			for _, mm := range stepRef.FindAllStringSubmatch(expr, -1) {
				if !anc[mm[1]] {
					r.add(Issue{Layer: "3", Rule: "W1", Path: path, Msg: fmt.Sprintf("steps.%s is not an earlier step of %q (list it in after)", mm[1], id)})
				}
			}
		}
		if w, ok := s["when"].(string); ok {
			check(w, fmt.Sprintf("metadata.steps[%d].when", i))
		}
		in, _ := s["input"].(map[string]any)
		keys := make([]string, 0, len(in))
		for k := range in {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if expr, ok := in[k].(string); ok {
				check(expr, fmt.Sprintf("metadata.steps[%d].input.%s", i, k))
			}
		}
	}
}

// celShape is the beta.1 stand-in for compiling CEL: balanced brackets
// and closed string literals.
func celShape(expr string) string {
	var stack []byte
	pairs := map[byte]byte{')': '(', ']': '[', '}': '{'}
	for i := 0; i < len(expr); i++ {
		c := expr[i]
		switch c {
		case '"', '\'':
			j := i + 1
			for j < len(expr) && expr[j] != c {
				if expr[j] == '\\' {
					j++
				}
				j++
			}
			if j >= len(expr) {
				return "unterminated string literal"
			}
			i = j
		case '(', '[', '{':
			stack = append(stack, c)
		case ')', ']', '}':
			if len(stack) == 0 || stack[len(stack)-1] != pairs[c] {
				return fmt.Sprintf("unbalanced %q", c)
			}
			stack = stack[:len(stack)-1]
		}
	}
	if len(stack) > 0 {
		return fmt.Sprintf("unclosed %q", stack[len(stack)-1])
	}
	return ""
}
