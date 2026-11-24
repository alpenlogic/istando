package syntax

import (
	"bytes"
	"fmt"
	"math"
	"time"

	"github.com/pelletier/go-toml/v2"
)

// ParseTOML parses a TOML 1.0 document. go-toml/v2 rejects duplicate keys
// and redefined tables, as the spec requires. Dates and times become their
// RFC 3339 text, so values compare and hash as written; NaN and infinity
// are rejected because JSON can't hold them.
func ParseTOML(b []byte) (map[string]any, error) {
	if err := CheckText(b); err != nil {
		return nil, err
	}
	var m map[string]any
	if err := toml.Unmarshal(b, &m); err != nil {
		e := &Error{Rule: "toml.parse", Msg: err.Error()}
		if de, ok := err.(*toml.DecodeError); ok {
			e.Line, _ = de.Position()
			e.Path = joinKey(de.Key())
		}
		return nil, e
	}
	v, err := plainTOML(m, "", 0)
	if err != nil {
		return nil, err
	}
	return v.(map[string]any), nil
}

func joinKey(k []string) string {
	s := ""
	for _, p := range k {
		s = joinPath(s, p)
	}
	return s
}

func plainTOML(v any, path string, depth int) (any, error) {
	if depth > MaxDepth {
		return nil, &Error{Rule: "toml.depth", Path: path, Msg: fmt.Sprintf("nesting deeper than %d", MaxDepth)}
	}
	switch t := v.(type) {
	case map[string]any:
		for k, c := range t {
			p, err := plainTOML(c, joinPath(path, k), depth+1)
			if err != nil {
				return nil, err
			}
			t[k] = p
		}
	case []any:
		for i, c := range t {
			p, err := plainTOML(c, fmt.Sprintf("%s[%d]", path, i), depth+1)
			if err != nil {
				return nil, err
			}
			t[i] = p
		}
	case float64:
		if math.IsNaN(t) || math.IsInf(t, 0) {
			return nil, &Error{Rule: "toml.float", Path: path, Msg: "nan and inf are not allowed"}
		}
	case time.Time:
		return t.Format(time.RFC3339Nano), nil
	case toml.LocalDate, toml.LocalTime, toml.LocalDateTime:
		return fmt.Sprint(t), nil
	}
	return v, nil
}

// CSV is a parsed text/csv body.
type CSV struct {
	Header []string
	Rows   [][]string
	Lines  []int // the line each row starts on
}

// ParseCSV parses a text/csv body strictly: RFC 4180 quoting, comma
// delimiter, CRLF or LF line ends (not mixed, and no bare CR), a header of
// unique non-empty names, every row the header's width, no blank lines and
// nothing after one final newline. The bytes are never normalized; the MAC
// covers them as written.
func ParseCSV(b []byte) (*CSV, error) {
	if err := CheckText(b); err != nil {
		return nil, err
	}
	if len(b) == 0 {
		return nil, &Error{Rule: "csv.header", Msg: "a header row is required"}
	}
	crlf := false
	if i := bytes.IndexByte(b, '\n'); i > 0 && b[i-1] == '\r' {
		crlf = true
	}
	var (
		out    CSV
		row    []string
		field  []byte
		line   = 1
		start  = 1
		i      = 0
		quoted = false // the current field was quoted
	)
	fail := func(rule, msg string) (*CSV, error) {
		return nil, &Error{Rule: rule, Line: line, Msg: msg}
	}
	// newline reports the width of a line end at i, checking the file's
	// style, or 0 when there is none.
	newline := func() (int, error) {
		switch {
		case b[i] == '\n':
			if crlf {
				return 0, &Error{Rule: "csv.newline", Line: line, Msg: "mixed line ends: LF in a CRLF file"}
			}
			return 1, nil
		case b[i] == '\r':
			if i+1 < len(b) && b[i+1] == '\n' {
				if !crlf {
					return 0, &Error{Rule: "csv.newline", Line: line, Msg: "mixed line ends: CRLF in an LF file"}
				}
				return 2, nil
			}
			return 0, &Error{Rule: "csv.newline", Line: line, Msg: "bare CR"}
		}
		return 0, nil
	}
	endRecord := func() {
		row = append(row, string(field))
		out.Rows = append(out.Rows, row)
		out.Lines = append(out.Lines, start)
		row, field, quoted = nil, nil, false
	}
	for i < len(b) {
		c := b[i]
		switch {
		case len(field) == 0 && !quoted && c == '"':
			// Quoted field: runs to the closing quote; "" is a quote.
			quoted = true
			i++
			for {
				if i == len(b) {
					return fail("csv.quote", "unterminated quoted field")
				}
				if b[i] == '"' {
					if i+1 < len(b) && b[i+1] == '"' {
						field = append(field, '"')
						i += 2
						continue
					}
					i++
					break
				}
				n, err := newline()
				if err != nil {
					return nil, err
				}
				if n > 0 {
					field = append(field, b[i:i+n]...)
					i += n
					line++
					continue
				}
				field = append(field, b[i])
				i++
			}
			if i < len(b) && b[i] != ',' && b[i] != '\n' && b[i] != '\r' {
				return fail("csv.quote", "text after a closing quote")
			}
		case c == '"':
			return fail("csv.quote", "a quote inside an unquoted field; quote the field and double the quote")
		case c == ',':
			row = append(row, string(field))
			field, quoted = nil, false
			i++
		default:
			n, err := newline()
			if err != nil {
				return nil, err
			}
			if n == 0 {
				field = append(field, c)
				i++
				continue
			}
			if len(row) == 0 && len(field) == 0 && !quoted {
				return fail("csv.blank-line", "blank line; write an empty single cell as \"\"")
			}
			endRecord()
			i += n
			line++
			start = line
		}
	}
	if len(row) > 0 || len(field) > 0 || quoted {
		endRecord()
	}
	out.Header, out.Rows = out.Rows[0], out.Rows[1:]
	out.Lines = out.Lines[1:]
	seen := map[string]bool{}
	for j, h := range out.Header {
		switch {
		case h == "":
			return nil, &Error{Rule: "csv.header", Line: 1, Msg: fmt.Sprintf("header column %d is empty", j+1)}
		case seen[h]:
			return nil, &Error{Rule: "csv.header", Line: 1, Path: h, Msg: "duplicate header name"}
		}
		seen[h] = true
	}
	for j, r := range out.Rows {
		if len(r) != len(out.Header) {
			return nil, &Error{Rule: "csv.ragged", Line: out.Lines[j],
				Msg: fmt.Sprintf("row has %d fields, the header has %d", len(r), len(out.Header))}
		}
	}
	return &out, nil
}

// ParseMarkdown checks a text/markdown body. Markdown itself has no syntax
// to fail; a leading "---" frontmatter block must be strict YAML. It
// returns the frontmatter's value, or nil when there is none.
func ParseMarkdown(b []byte) (any, error) {
	if err := CheckText(b); err != nil {
		return nil, err
	}
	first, rest, ok := bytes.Cut(b, []byte("\n"))
	if !ok || string(bytes.TrimSuffix(first, []byte("\r"))) != "---" {
		return nil, nil
	}
	var fm []byte
	for line := range bytes.Lines(rest) {
		if t := bytes.TrimRight(line, "\r\n"); string(t) == "---" || string(t) == "..." {
			if !hasContent(fm) {
				return map[string]any{}, nil
			}
			_, v, err := ParseYAML(fm)
			if err != nil {
				if e, ok := err.(*Error); ok {
					e.Rule = "markdown.frontmatter/" + e.Rule
				}
				return nil, err
			}
			return v, nil
		}
		fm = append(fm, line...)
	}
	return nil, &Error{Rule: "markdown.frontmatter", Line: 1, Msg: "frontmatter is not closed with ---"}
}
