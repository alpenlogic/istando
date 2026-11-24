package syntax

import (
	"errors"
	"strings"
	"testing"
)

func TestParseYAML(t *testing.T) {
	deep := strings.Repeat("[", MaxDepth+2) + strings.Repeat("]", MaxDepth+2)
	tests := []struct {
		name, in, rule string // rule "" = accept
	}{
		{"plain mapping", "a: 1\nb: [x, y]\n", ""},
		{"comments and explicit start", "# c\n---\na: 1\n", ""},
		{"standard tag", "a: !!str 1\n", ""},
		{"date stays text", "a: 2026-11-23\n", ""},
		{"largest int64", "a: 9223372036854775807\n", ""},
		{"smallest int64", "a: -9223372036854775808\n", ""},
		{"hex int", "a: 0xff\n", ""},
		{"integer too big", "a: 99999999999999999999\n", "yaml.int-range"},
		{"quoted big number is a string", "a: \"99999999999999999999\"\n", ""},
		{"leading zero", "a: 0123\n", "yaml.int-leading-zero"},
		{"leading zero, not octal", "a: 089\n", "yaml.int-leading-zero"},
		{"signed leading zero", "a: -012\n", "yaml.int-leading-zero"},
		{"zero", "a: 0\n", ""},
		{"octal with 0o", "a: 0o17\n", ""},
		{"float with leading zero", "a: 0.5\n", ""},
		{"quoted leading zero", "a: \"0123\"\n", ""},
		{"integer too small", "a: -9223372036854775809\n", "yaml.int-range"},
		{"date as key", "2026-11-23: x\n", "yaml.key"},
		{"duplicate key", "a: 1\na: 2\n", "yaml.duplicate-key"},
		{"nested duplicate key", "a:\n  b: 1\n  b: 2\n", "yaml.duplicate-key"},
		{"anchor", "a: &x 1\nb: 2\n", "yaml.anchor"},
		{"anchor and alias", "a: &x 1\nb: *x\n", "yaml.anchor"},
		{"merge key with alias", "base: &b {x: 1}\nc:\n  <<: *b\n", "yaml.anchor"},
		{"custom tag", "a: !secret x\n", "yaml.tag"},
		{"non-string key", "1: a\n", "yaml.key"},
		{"two documents", "a: 1\n---\nb: 2\n", "yaml.multi-document"},
		{"empty", "", "yaml.empty"},
		{"syntax error", "a: [1, 2\n", "yaml.parse"},
		{"byte-order mark", "\xef\xbb\xbfa: 1\n", "text.bom"},
		{"invalid UTF-8", "a: \xff\n", "text.utf8"},
		{"NUL byte", "a: \x00\n", "text.nul"},
		{"escaped NUL", "a: \"x\\0y\"\n", "text.nul"},
		{"hex-escaped NUL", "a: \"x\\x00y\"\n", "text.nul"},
		{"escaped NUL in a key", "\"\\0\": 1\n", "text.nul"},
		{"too deep", "a: " + deep + "\n", "yaml.depth"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, err := ParseYAML([]byte(tt.in))
			if tt.rule == "" {
				if err != nil {
					t.Fatalf("rejected: %v", err)
				}
				return
			}
			var se *Error
			if !errors.As(err, &se) || se.Rule != tt.rule {
				t.Fatalf("error %v, want rule %s", err, tt.rule)
			}
		})
	}
}

func TestDateStaysText(t *testing.T) {
	_, v, err := ParseYAML([]byte("a: 2026-11-23\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got := v.(map[string]any)["a"]; got != "2026-11-23" {
		t.Fatalf("a = %#v", got)
	}
}

func TestDuplicateKeyPath(t *testing.T) {
	_, _, err := ParseYAML([]byte("a:\n  list:\n    - {k: 1, k: 2}\n"))
	var se *Error
	if !errors.As(err, &se) || se.Path != "a.list[0].k" {
		t.Fatalf("error %v, want path a.list[0].k", err)
	}
}

func TestSplitYAMLStream(t *testing.T) {
	in := "# header only\n---\na: 1\n# trailing comment\n---\nb: 2\n---   \n\n"
	docs := SplitYAMLStream([]byte(in))
	if len(docs) != 2 {
		t.Fatalf("got %d docs: %q", len(docs), docs)
	}
	if string(docs[0]) != "a: 1\n# trailing comment\n" || string(docs[1]) != "b: 2\n" {
		t.Fatalf("docs = %q", docs)
	}
	if n := len(SplitYAMLStream([]byte("a: 1\n"))); n != 1 {
		t.Fatalf("single doc split into %d", n)
	}
}
