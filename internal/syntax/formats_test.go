package syntax

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

// wantRule fails the test unless err matches rule ("" = no error).
func wantRule(t *testing.T, err error, rule string) {
	t.Helper()
	if rule == "" {
		if err != nil {
			t.Fatalf("rejected: %v", err)
		}
		return
	}
	var se *Error
	if !errors.As(err, &se) || se.Rule != rule {
		t.Fatalf("error %v, want rule %s", err, rule)
	}
}

func TestParseJSON(t *testing.T) {
	deep := strings.Repeat("[", MaxDepth+2) + strings.Repeat("]", MaxDepth+2)
	tests := []struct {
		name, in, rule string
	}{
		// The DESIGN section 7 table.
		{"duplicate key", `{"a":1,"a":2}`, "json.duplicate-key"},
		{"trailing comma", `{"a":1,}`, "json.trailing-comma"},
		{"NaN", `{"a":NaN}`, "json.parse"},
		{"trailing data", `{"a":1} {"b":2}`, "json.trailing-data"},
		{"comment", "// c\n{\"a\":1}", "json.comment"},
		{"lone surrogate", `"\ud800"`, "json.surrogate"},
		// More.
		{"object", `{"a":[1,-2.5e3,true,false,null,"x"],"b":{}}`, ""},
		{"surrogate pair", `"😀"`, ""},
		{"lone low surrogate", `"\udc00"`, "json.surrogate"},
		{"high then non-low", `"\ud800A"`, "json.surrogate"},
		{"array trailing comma", `[1,]`, "json.trailing-comma"},
		{"single quotes", `{'a':1}`, "json.parse"},
		{"Infinity", `[Infinity]`, "json.parse"},
		{"leading zero", `[01]`, "json.parse"},
		{"bare dot", `[1.]`, "json.parse"},
		{"plus sign", `[+1]`, "json.parse"},
		{"control char", "\"a\tb\"", "json.parse"},
		{"bad escape", `"\x"`, "json.parse"},
		{"nested duplicate", `{"a":{"b":1,"b":1}}`, "json.duplicate-key"},
		{"empty", ``, "json.empty"},
		{"whitespace only", " \n", "json.empty"},
		{"unterminated", `{"a":1`, "json.parse"},
		{"too deep", deep, "json.depth"},
		{"byte-order mark", "\xef\xbb\xbf{}", "text.bom"},
		{"scalar root", `42`, ""},
		{"escaped NUL", `{"a":"x\u0000y"}`, "text.nul"},
		{"escaped NUL in a key", `{"\u0000":1}`, "text.nul"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParseJSON([]byte(tt.in))
			wantRule(t, err, tt.rule)
		})
	}
}

func TestParseJSONValues(t *testing.T) {
	v, err := ParseJSON([]byte(`{"n":12345678901234567890,"s":"é😀","a":[null]}`))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"n": json.Number("12345678901234567890"), "s": "é😀", "a": []any{nil}}
	if !reflect.DeepEqual(v, want) {
		t.Fatalf("got %#v", v)
	}
	_, err = ParseJSON([]byte("{\n\"a\":{\"b\":1,\n\"b\":2}}"))
	var se *Error
	if !errors.As(err, &se) || se.Path != "a.b" || se.Line != 3 {
		t.Fatalf("error %#v, want path a.b line 3", err)
	}
}

func TestParseTOML(t *testing.T) {
	tests := []struct {
		name, in, rule string
	}{
		{"duplicate key", "a = 1\na = 2\n", "toml.parse"},
		{"table redefined", "[t]\nx = 1\n[t]\ny = 2\n", "toml.parse"},
		{"plain", "a = 1\n[t]\nb = \"x\"\nd = 2026-11-23\n", ""},
		{"nan", "a = nan\n", "toml.float"},
		{"inf", "a = -inf\n", "toml.float"},
		{"syntax error", "a = \n", "toml.parse"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParseTOML([]byte(tt.in))
			wantRule(t, err, tt.rule)
		})
	}
	m, err := ParseTOML([]byte("d = 2026-11-23\nt = 2026-11-23T10:00:00Z\n"))
	if err != nil {
		t.Fatal(err)
	}
	if m["d"] != "2026-11-23" || m["t"] != "2026-11-23T10:00:00Z" {
		t.Fatalf("dates: %#v", m)
	}
}

func TestParseCSV(t *testing.T) {
	tests := []struct {
		name, in, rule string
	}{
		// The DESIGN section 7 CSV table.
		{"unquoted field with a quote", "a,b\nx\"y,1\n", "csv.quote"},
		{"bare CR", "a,b\r1,2\n", "csv.newline"},
		{"ragged row", "a,b\n1,2,3\n", "csv.ragged"},
		{"duplicate header", "a,a\n1,2\n", "csv.header"},
		{"empty header name", "a,\n1,2\n", "csv.header"},
		{"semicolon file is one column", "a;b\n1;2\n", ""},
		{"semicolon rows of any width are one column", "a;b\n1;2;3\n", ""},
		{"byte-order mark", "\xef\xbb\xbfa\n1\n", "text.bom"},
		// More.
		{"LF", "a,b\n1,2\n", ""},
		{"CRLF", "a,b\r\n1,2\r\n", ""},
		{"no final newline", "a,b\n1,2", ""},
		{"header only", "a,b\n", ""},
		{"quoted with comma, quote and newline", "a,b\n\"x,\"\"y\"\"\nz\",2\n", ""},
		{"empty cells", "a,b,c\n,,\n", ""},
		{"quoted empty single cell", "a\n\"\"\n", ""},
		{"mixed: LF in CRLF file", "a,b\r\n1,2\n", "csv.newline"},
		{"mixed: CRLF in LF file", "a,b\n1,2\r\n", "csv.newline"},
		{"mixed inside quotes", "a\r\n\"x\ny\"\r\n", "csv.newline"},
		{"blank line in the middle", "a\n1\n\n2\n", "csv.blank-line"},
		{"two final newlines", "a,b\n1,2\n\n", "csv.blank-line"},
		{"text after closing quote", "a,b\n\"x\"y,1\n", "csv.quote"},
		{"unterminated quote", "a,b\n\"x,1\n", "csv.quote"},
		{"empty body", "", "csv.header"},
		{"short row", "a,b\n1\n", "csv.ragged"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParseCSV([]byte(tt.in))
			wantRule(t, err, tt.rule)
		})
	}
}

func TestParseCSVValues(t *testing.T) {
	c, err := ParseCSV([]byte("name,note\r\nx,\"a,\"\"b\"\"\r\nc\"\r\ny,\r\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := CSV{
		Header: []string{"name", "note"},
		Rows:   [][]string{{"x", "a,\"b\"\r\nc"}, {"y", ""}},
		Lines:  []int{2, 4},
	}
	if !reflect.DeepEqual(*c, want) {
		t.Fatalf("got %#v", *c)
	}
}

func TestParseMarkdown(t *testing.T) {
	tests := []struct {
		name, in, rule string
	}{
		{"no frontmatter", "# Title\n\ntext\n", ""},
		{"frontmatter", "---\ntitle: x\n---\n# T\n", ""},
		{"empty frontmatter", "---\n---\nbody\n", ""},
		{"rule line later is not frontmatter", "text\n---\na: &x 1\n", ""},
		{"frontmatter with anchor", "---\na: &x 1\n---\n", "markdown.frontmatter/yaml.anchor"},
		{"frontmatter duplicate key", "---\na: 1\na: 2\n---\n", "markdown.frontmatter/yaml.duplicate-key"},
		{"unclosed frontmatter", "---\na: 1\n", "markdown.frontmatter"},
		{"NUL", "a\x00", "text.nul"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParseMarkdown([]byte(tt.in))
			wantRule(t, err, tt.rule)
		})
	}
}
