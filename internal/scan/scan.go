// Package scan finds credentials and card numbers (PANs) in stored text
// (rule R3). A hit names the rule, the field path and the character
// offset, never the value: nothing here may print or log a flagged span.
package scan

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/alpenlogic/htg/internal/mac"
)

// Hit is one flagged span.
type Hit struct {
	Rule   string // e.g. "secret.prefix", "pan"
	Path   string // field path, e.g. "metadata.notes" or "body"
	Offset int    // character (not byte) offset of the span in the field
	span   string // never exported, printed or logged
}

func (h Hit) Error() string {
	return fmt.Sprintf("scan %s at %s, character %d: %s", h.Rule, h.Path, h.Offset, ruleText[h.Rule])
}

// SpanMAC returns the HMAC of the flagged span, the only form in which it
// may be stored (scan_allow).
func (h Hit) SpanMAC(k *mac.Keyring) (sum, keyID string) {
	return k.Sum([]byte(h.span))
}

var ruleText = map[string]string{
	"secret.prefix":     "looks like an API key or token",
	"secret.pem":        "a PEM private key block",
	"secret.jwt":        "looks like a JSON Web Token",
	"secret.assignment": "a password or secret assigned in plain text",
	"secret.entropy":    "a long random-looking string, possibly a credential",
	"pan":               "looks like a payment card number",
}

var (
	prefixRE = regexp.MustCompile(`(?:^|[^A-Za-z0-9_-])(` +
		`sk-(?:proj-|ant-)?[A-Za-z0-9_-]{20,}` +
		`|(?:AKIA|ASIA)[0-9A-Z]{16}` +
		`|gh[pousr]_[A-Za-z0-9]{36,}` +
		`|github_pat_[A-Za-z0-9_]{22,}` +
		`|xox[abposr]-[A-Za-z0-9-]{10,}` +
		`|glpat-[A-Za-z0-9_-]{20,}` +
		`|AIza[0-9A-Za-z_-]{35}` +
		`|(?:sk|rk)_live_[0-9A-Za-z]{16,})`)
	pemRE        = regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----`)
	jwtRE        = regexp.MustCompile(`(?:^|[^A-Za-z0-9_-])(eyJ[A-Za-z0-9_-]{8,}\.eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,})`)
	assignRE     = regexp.MustCompile(`(?i)(?:^|[^a-z0-9_])(?:password|passwd|pwd|passphrase|secret|api[_-]?key|access[_-]?token|auth[_-]?token|client[_-]?secret)["']?\s*[:=]\s*("[^"\s]{4,}"|'[^'\s]{4,}'|[^\s"',;{}\[\]]{4,})`)
	secretKeyRE  = regexp.MustCompile(`(?i)^(password|passwd|pwd|passphrase|secret|api[_-]?key|access[_-]?token|auth[_-]?token|client[_-]?secret)$`)
	tokenRE      = regexp.MustCompile(`[A-Za-z0-9+/=_-]{32,}`)
	uuidRE       = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	secretRefRE  = regexp.MustCompile(`secret://[a-z0-9][a-z0-9/_-]*`)
	digitsRE     = regexp.MustCompile(`[0-9]+`)
	groupedPanRE = regexp.MustCompile(`[0-9]{4}(?:[ -][0-9]{4}){2,3}(?:[ -][0-9]{1,3})?`)
	timeFieldRE  = regexp.MustCompile(`(At|_at|_ms|Ms)$|^epoch|^Epoch`)
)

// placeholders are assignment values that name a secret rather than hold
// one.
var placeholders = map[string]bool{
	"true": true, "false": true, "null": true, "none": true, "string": true,
	"required": true, "optional": true, "redacted": true,
}

// hashFields hold MACs or digests: high entropy by design.
var hashFields = map[string]bool{"content_mac": true, "span_mac": true, "commit": true}

// Text scans one string field. path is its field path; its last segment
// decides the exemptions (hash fields, JSON Schema patterns, timestamps).
func Text(path, s string) []Hit {
	var hits []Hit
	var spans [][2]int // byte ranges already flagged
	add := func(rule string, start, end int) {
		hits = append(hits, Hit{Rule: rule, Path: path, Offset: utf8.RuneCountInString(s[:start]), span: s[start:end]})
		spans = append(spans, [2]int{start, end})
	}
	flagged := func(start, end int) bool {
		for _, r := range spans {
			if start < r[1] && r[0] < end {
				return true
			}
		}
		return false
	}
	last := lastSegment(path)
	// Blank secret:// references (keeping offsets): they name a secret
	// held elsewhere and are never a hit.
	s = secretRefRE.ReplaceAllStringFunc(s, func(r string) string { return strings.Repeat(" ", len(r)) })

	for _, m := range prefixRE.FindAllStringSubmatchIndex(s, -1) {
		add("secret.prefix", m[2], m[3])
	}
	for _, m := range pemRE.FindAllStringIndex(s, -1) {
		add("secret.pem", m[0], m[1])
	}
	for _, m := range jwtRE.FindAllStringSubmatchIndex(s, -1) {
		add("secret.jwt", m[2], m[3])
	}
	for _, m := range assignRE.FindAllStringSubmatchIndex(s, -1) {
		if !placeholder(s[m[2]:m[3]]) {
			add("secret.assignment", m[2], m[3])
		}
	}
	if !hashFields[last] && last != "pattern" {
		for _, m := range tokenRE.FindAllStringIndex(s, -1) {
			if t := s[m[0]:m[1]]; !flagged(m[0], m[1]) && !uuidRE.MatchString(strings.ToLower(t)) && randomLooking(t) {
				add("secret.entropy", m[0], m[1])
			}
		}
	}
	hits = append(hits, pans(s, timeFieldRE.MatchString(last), add)...)
	return dedupe(hits)
}

// Value scans a decoded value (metadata, a parsed body) field by field.
// Keys are scanned too, and a key named like a password with a plain
// string value is a hit on its own.
func Value(path string, v any) []Hit {
	var hits []Hit
	switch t := v.(type) {
	case string:
		hits = Text(path, t)
	case json.Number:
		hits = Text(path, string(t))
	case int, int64, uint64, float64:
		hits = Text(path, fmt.Sprint(t))
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			p := k
			if path != "" {
				p = path + "." + k
			}
			if lastSegment(path) != "patternProperties" {
				hits = append(hits, Text(p+"{key}", k)...)
			}
			if s, ok := t[k].(string); ok && secretKeyRE.MatchString(k) && !placeholder(s) && len(s) >= 4 {
				hits = append(hits, Hit{Rule: "secret.assignment", Path: p, span: s})
			}
			hits = append(hits, Value(p, t[k])...)
		}
	case []any:
		for i, c := range t {
			hits = append(hits, Value(fmt.Sprintf("%s[%d]", path, i), c)...)
		}
	}
	return dedupe(hits)
}

func placeholder(v string) bool {
	v = strings.Trim(v, `"'`)
	lv := strings.ToLower(v)
	switch {
	case placeholders[lv],
		strings.HasPrefix(v, "secret://"),
		strings.HasPrefix(v, "${"), strings.HasPrefix(v, "$("), strings.HasPrefix(v, "{{"),
		strings.HasPrefix(v, "<"), strings.HasPrefix(v, "%"),
		strings.Trim(lv, "*x.") == "":
		return true
	}
	return false
}

// randomLooking applies the entropy rule (Shannon entropy ≥ 4.0 bits per
// character) to a token of 32 or more characters. A token must also mix
// letters and digits, which keeps long kebab-case names and English words
// out.
func randomLooking(t string) bool {
	var letter, digit bool
	counts := map[rune]int{}
	for _, r := range t {
		counts[r]++
		switch {
		case r >= '0' && r <= '9':
			digit = true
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z':
			letter = true
		}
	}
	if !letter || !digit {
		return false
	}
	h, n := 0.0, float64(len(t))
	for _, c := range counts {
		p := float64(c) / n
		h -= p * math.Log2(p)
	}
	return h >= 4.0
}

// pans finds card numbers: 13–19 digits, contiguous or in 4-digit groups
// split by one consistent space or dash, that pass Luhn and start with a
// card prefix (2–6). Runs inside longer digit runs are not flagged, nor
// 13-digit values in timestamp-named fields, nor 13-digit epoch
// milliseconds starting 17 or 18.
func pans(s string, timeField bool, add func(string, int, int)) []Hit {
	check := func(start, end int, digits string) {
		if (start > 0 && isDigit(s[start-1])) || (end < len(s) && isDigit(s[end])) {
			return
		}
		n := len(digits)
		switch {
		case n < 13 || n > 19,
			digits[0] < '2' || digits[0] > '6',
			n == 13 && (timeField || strings.HasPrefix(digits, "17") || strings.HasPrefix(digits, "18")),
			!luhn(digits):
			return
		}
		add("pan", start, end)
	}
	for _, m := range digitsRE.FindAllStringIndex(s, -1) {
		check(m[0], m[1], s[m[0]:m[1]])
	}
	for _, m := range groupedPanRE.FindAllStringIndex(s, -1) {
		g := s[m[0]:m[1]]
		sep := g[4]
		if strings.Count(g, string(sep)) != strings.Count(g, " ")+strings.Count(g, "-") {
			continue // mixed separators
		}
		check(m[0], m[1], strings.ReplaceAll(g, string(sep), ""))
	}
	return nil
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func luhn(d string) bool {
	sum := 0
	for i := len(d) - 1; i >= 0; i-- {
		n, _ := strconv.Atoi(d[i : i+1])
		if (len(d)-i)%2 == 0 {
			n *= 2
			if n > 9 {
				n -= 9
			}
		}
		sum += n
	}
	return sum%10 == 0
}

func lastSegment(path string) string {
	if i := strings.LastIndexAny(path, ".]"); i >= 0 {
		path = path[i+1:]
	}
	return path
}

// dedupe drops repeated hits on the same span (a token can match the
// prefix and entropy rules at once); the more specific rule wins.
func dedupe(hits []Hit) []Hit {
	type key struct {
		path        string
		offset, len int
	}
	seen := map[key]bool{}
	out := hits[:0]
	for _, h := range hits {
		k := key{h.Path, h.Offset, len(h.span)}
		if !seen[k] {
			seen[k] = true
			out = append(out, h)
		}
	}
	return out
}
