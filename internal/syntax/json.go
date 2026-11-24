package syntax

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// ParseJSON parses exactly one RFC 8259 JSON value strictly and returns it
// with objects as map[string]any, arrays as []any and numbers as
// json.Number. It rejects duplicate object keys, lone surrogates, trailing
// data and nesting deeper than MaxDepth. encoding/json is not used because
// it keeps the last duplicate key and replaces lone surrogates silently.
func ParseJSON(b []byte) (any, error) {
	if err := CheckText(b); err != nil {
		return nil, err
	}
	p := &jsonParser{b: b, line: 1}
	p.space()
	if p.i == len(b) {
		return nil, p.fail("json.empty", "", "no value")
	}
	v, err := p.value("", 0)
	if err != nil {
		return nil, err
	}
	p.space()
	if p.i != len(b) {
		return nil, p.fail("json.trailing-data", "", "data after the JSON value")
	}
	return v, nil
}

type jsonParser struct {
	b    []byte
	i    int
	line int
}

func (p *jsonParser) fail(rule, path, msg string) error {
	return &Error{Rule: rule, Path: path, Line: p.line, Msg: msg}
}

func (p *jsonParser) space() {
	for p.i < len(p.b) {
		switch p.b[p.i] {
		case '\n':
			p.line++
		case ' ', '\t', '\r':
		default:
			return
		}
		p.i++
	}
}

func (p *jsonParser) value(path string, depth int) (any, error) {
	if depth > MaxDepth {
		return nil, p.fail("json.depth", path, fmt.Sprintf("nesting deeper than %d", MaxDepth))
	}
	if p.i == len(p.b) {
		return nil, p.fail("json.parse", path, "unexpected end of input")
	}
	switch c := p.b[p.i]; {
	case c == '{':
		return p.object(path, depth)
	case c == '[':
		return p.array(path, depth)
	case c == '"':
		return p.str(path)
	case c == '-' || (c >= '0' && c <= '9'):
		return p.number(path)
	case p.literal("true"):
		return true, nil
	case p.literal("false"):
		return false, nil
	case p.literal("null"):
		return nil, nil
	case c == '/':
		return nil, p.fail("json.comment", path, "comments are not allowed")
	default:
		return nil, p.fail("json.parse", path, fmt.Sprintf("unexpected %q", c))
	}
}

func (p *jsonParser) literal(s string) bool {
	if strings.HasPrefix(string(p.b[p.i:min(len(p.b), p.i+len(s))]), s) {
		p.i += len(s)
		return true
	}
	return false
}

func (p *jsonParser) object(path string, depth int) (any, error) {
	p.i++ // {
	m := map[string]any{}
	p.space()
	if p.i < len(p.b) && p.b[p.i] == '}' {
		p.i++
		return m, nil
	}
	for {
		p.space()
		if p.i == len(p.b) || p.b[p.i] != '"' {
			if p.i < len(p.b) && p.b[p.i] == '}' {
				return nil, p.fail("json.trailing-comma", path, "trailing comma")
			}
			return nil, p.fail("json.parse", path, "expected a string key")
		}
		k, err := p.str(path)
		if err != nil {
			return nil, err
		}
		kp := joinPath(path, k)
		if _, dup := m[k]; dup {
			return nil, p.fail("json.duplicate-key", kp, "duplicate key")
		}
		p.space()
		if p.i == len(p.b) || p.b[p.i] != ':' {
			return nil, p.fail("json.parse", kp, "expected ':'")
		}
		p.i++
		p.space()
		v, err := p.value(kp, depth+1)
		if err != nil {
			return nil, err
		}
		m[k] = v
		p.space()
		if p.i == len(p.b) {
			return nil, p.fail("json.parse", path, "unexpected end of input")
		}
		switch p.b[p.i] {
		case ',':
			p.i++
		case '}':
			p.i++
			return m, nil
		default:
			return nil, p.fail("json.parse", path, "expected ',' or '}'")
		}
	}
}

func (p *jsonParser) array(path string, depth int) (any, error) {
	p.i++ // [
	a := []any{}
	p.space()
	if p.i < len(p.b) && p.b[p.i] == ']' {
		p.i++
		return a, nil
	}
	for {
		p.space()
		if p.i < len(p.b) && p.b[p.i] == ']' {
			return nil, p.fail("json.trailing-comma", path, "trailing comma")
		}
		v, err := p.value(fmt.Sprintf("%s[%d]", path, len(a)), depth+1)
		if err != nil {
			return nil, err
		}
		a = append(a, v)
		p.space()
		if p.i == len(p.b) {
			return nil, p.fail("json.parse", path, "unexpected end of input")
		}
		switch p.b[p.i] {
		case ',':
			p.i++
		case ']':
			p.i++
			return a, nil
		default:
			return nil, p.fail("json.parse", path, "expected ',' or ']'")
		}
	}
}

func (p *jsonParser) str(path string) (string, error) {
	p.i++ // opening quote
	var sb strings.Builder
	for {
		if p.i == len(p.b) {
			return "", p.fail("json.parse", path, "unterminated string")
		}
		c := p.b[p.i]
		switch {
		case c == '"':
			p.i++
			return sb.String(), nil
		case c < 0x20:
			return "", p.fail("json.parse", path, "control character in string")
		case c == '\\':
			r, err := p.escape(path)
			if err != nil {
				return "", err
			}
			sb.WriteRune(r)
		default:
			// CheckText has already rejected invalid UTF-8.
			r, n := utf8.DecodeRune(p.b[p.i:])
			sb.WriteRune(r)
			p.i += n
		}
	}
}

func (p *jsonParser) escape(path string) (rune, error) {
	if p.i+1 >= len(p.b) {
		return 0, p.fail("json.parse", path, "unterminated escape")
	}
	c := p.b[p.i+1]
	p.i += 2
	switch c {
	case '"', '\\', '/':
		return rune(c), nil
	case 'b':
		return '\b', nil
	case 'f':
		return '\f', nil
	case 'n':
		return '\n', nil
	case 'r':
		return '\r', nil
	case 't':
		return '\t', nil
	case 'u':
		r1, ok := p.hex4()
		if !ok {
			return 0, p.fail("json.parse", path, "bad \\u escape")
		}
		switch {
		case utf16.IsSurrogate(r1) && r1 < 0xDC00:
			if p.i+1 < len(p.b) && p.b[p.i] == '\\' && p.b[p.i+1] == 'u' {
				p.i += 2
				r2, ok := p.hex4()
				if ok && r2 >= 0xDC00 && r2 <= 0xDFFF {
					return utf16.DecodeRune(r1, r2), nil
				}
			}
			return 0, p.fail("json.surrogate", path, "lone surrogate in string")
		case utf16.IsSurrogate(r1):
			return 0, p.fail("json.surrogate", path, "lone surrogate in string")
		case r1 == 0:
			// "No NUL" holds for values, not only for raw bytes.
			return 0, p.fail("text.nul", path, "NUL character not allowed")
		}
		return r1, nil
	}
	return 0, p.fail("json.parse", path, fmt.Sprintf("bad escape \\%c", c))
}

func (p *jsonParser) hex4() (rune, bool) {
	if p.i+4 > len(p.b) {
		return 0, false
	}
	n, err := strconv.ParseUint(string(p.b[p.i:p.i+4]), 16, 32)
	if err != nil {
		return 0, false
	}
	p.i += 4
	return rune(n), true
}

func (p *jsonParser) number(path string) (any, error) {
	start := p.i
	digits := func() int {
		n := 0
		for p.i < len(p.b) && p.b[p.i] >= '0' && p.b[p.i] <= '9' {
			p.i++
			n++
		}
		return n
	}
	if p.b[p.i] == '-' {
		p.i++
	}
	if p.i < len(p.b) && p.b[p.i] == '0' {
		p.i++
	} else if digits() == 0 {
		return nil, p.fail("json.parse", path, "bad number")
	}
	if p.i < len(p.b) && p.b[p.i] == '.' {
		p.i++
		if digits() == 0 {
			return nil, p.fail("json.parse", path, "bad number")
		}
	}
	if p.i < len(p.b) && (p.b[p.i] == 'e' || p.b[p.i] == 'E') {
		p.i++
		if p.i < len(p.b) && (p.b[p.i] == '+' || p.b[p.i] == '-') {
			p.i++
		}
		if digits() == 0 {
			return nil, p.fail("json.parse", path, "bad number")
		}
	}
	if p.i < len(p.b) && p.b[p.i] >= '0' && p.b[p.i] <= '9' {
		return nil, p.fail("json.parse", path, "leading zero in number")
	}
	return json.Number(p.b[start:p.i]), nil
}

func joinPath(path, key string) string {
	if path == "" {
		return key
	}
	return path + "." + key
}
