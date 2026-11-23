// Package syntax holds the strict content parsers (validation layer 1b).
// When a format allows something ambiguous, they reject it.
package syntax

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"
)

// MaxDepth is the nesting limit for every structured content type.
const MaxDepth = 64

// Error is a syntax rejection. Path is the field path when one applies.
type Error struct {
	Rule string // e.g. "yaml.anchor", "yaml.duplicate-key"
	Path string
	Line int
	Msg  string
}

func (e *Error) Error() string {
	s := e.Rule
	if e.Path != "" {
		s += " at " + e.Path
	}
	if e.Line > 0 {
		s += fmt.Sprintf(" (line %d)", e.Line)
	}
	return s + ": " + e.Msg
}

// standardTags are the YAML 1.2 core-schema tags. Anything else is a custom
// tag and is rejected.
var standardTags = map[string]bool{
	"!!str": true, "!!int": true, "!!float": true, "!!bool": true,
	"!!null": true, "!!map": true, "!!seq": true,
}

// CheckText applies the rules shared by every content type: valid UTF-8, no
// byte-order mark, no NUL bytes.
func CheckText(b []byte) error {
	switch {
	case bytes.HasPrefix(b, []byte("\xef\xbb\xbf")):
		return &Error{Rule: "text.bom", Msg: "byte-order mark not allowed"}
	case !utf8.Valid(b):
		return &Error{Rule: "text.utf8", Msg: "not valid UTF-8"}
	case bytes.IndexByte(b, 0) >= 0:
		return &Error{Rule: "text.nul", Msg: "NUL byte not allowed"}
	}
	return nil
}

// ParseYAML parses exactly one YAML document strictly and returns its root
// node and its value (maps as map[string]any). It rejects anchors, aliases,
// custom tags, duplicate keys, non-string keys, nesting deeper than MaxDepth
// and more than one document.
func ParseYAML(b []byte) (*yaml.Node, any, error) {
	if err := CheckText(b); err != nil {
		return nil, nil, err
	}
	dec := yaml.NewDecoder(bytes.NewReader(b))
	var doc yaml.Node
	if err := dec.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, nil, &Error{Rule: "yaml.empty", Msg: "no document"}
		}
		return nil, nil, &Error{Rule: "yaml.parse", Msg: err.Error()}
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, nil, &Error{Rule: "yaml.multi-document", Msg: "exactly one document allowed"}
	}
	if err := checkNode(&doc, "", 0); err != nil {
		return nil, nil, err
	}
	var v any
	if err := doc.Decode(&v); err != nil {
		return nil, nil, &Error{Rule: "yaml.parse", Msg: err.Error()}
	}
	return &doc, v, nil
}

func checkNode(n *yaml.Node, path string, depth int) error {
	if depth > MaxDepth {
		return &Error{Rule: "yaml.depth", Path: path, Line: n.Line, Msg: fmt.Sprintf("nesting deeper than %d", MaxDepth)}
	}
	if n.Anchor != "" || n.Kind == yaml.AliasNode {
		return &Error{Rule: "yaml.anchor", Path: path, Line: n.Line, Msg: "anchors and aliases are not allowed"}
	}
	if n.Kind == yaml.ScalarNode && n.Tag == "!!timestamp" {
		// Keep dates as written: they are compared and hashed as text.
		n.Tag = "!!str"
	}
	if n.Kind != yaml.DocumentNode && n.Tag != "" && !standardTags[n.Tag] {
		return &Error{Rule: "yaml.tag", Path: path, Line: n.Line, Msg: "custom tags are not allowed"}
	}
	switch n.Kind {
	case yaml.DocumentNode:
		for _, c := range n.Content {
			if err := checkNode(c, path, depth); err != nil {
				return err
			}
		}
	case yaml.SequenceNode:
		for i, c := range n.Content {
			if err := checkNode(c, fmt.Sprintf("%s[%d]", path, i), depth+1); err != nil {
				return err
			}
		}
	case yaml.MappingNode:
		seen := make(map[string]bool, len(n.Content)/2)
		for i := 0; i+1 < len(n.Content); i += 2 {
			k := n.Content[i]
			if k.Kind != yaml.ScalarNode || k.Tag != "!!str" {
				return &Error{Rule: "yaml.key", Path: path, Line: k.Line, Msg: "keys must be strings"}
			}
			p := k.Value
			if path != "" {
				p = path + "." + k.Value
			}
			if seen[k.Value] {
				return &Error{Rule: "yaml.duplicate-key", Path: p, Line: k.Line, Msg: "duplicate key"}
			}
			seen[k.Value] = true
			if err := checkNode(k, p, depth+1); err != nil {
				return err
			}
			if err := checkNode(n.Content[i+1], p, depth+1); err != nil {
				return err
			}
		}
	}
	return nil
}

// SplitYAMLStream splits a multi-document YAML file on "---" separator lines
// and returns each document's text as written. Chunks holding only comments
// or blank lines are dropped. Used for seed files only; entries themselves
// are always single documents.
func SplitYAMLStream(b []byte) [][]byte {
	var docs [][]byte
	var cur []byte
	flush := func() {
		if hasContent(cur) {
			docs = append(docs, cur)
		}
		cur = nil
	}
	for line := range bytes.Lines(b) {
		if t := bytes.TrimRight(line, " \t\r\n"); bytes.Equal(t, []byte("---")) {
			flush()
			continue
		}
		cur = append(cur, line...)
	}
	flush()
	return docs
}

func hasContent(b []byte) bool {
	for line := range bytes.Lines(b) {
		t := bytes.TrimSpace(line)
		if len(t) > 0 && t[0] != '#' {
			return true
		}
	}
	return false
}
