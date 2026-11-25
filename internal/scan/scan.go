// Package scan finds credentials and card numbers (PANs) in stored text
// (rule R3). A hit names the rule, the field path and the character
// offset, never the value: nothing here may print or log a flagged span.
package scan

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"istando.dev/internal/mac"
)

// Hit is one flagged span.
type Hit struct {
	Rule   string // e.g. "secret.prefix", "pan"
	Path   string // field path, e.g. "metadata.notes" or "body"
	Offset int    // character (not byte) offset of the span in the field
	span   string // never exported, printed or logged
	// The text around the span on its line, masked (see context). It goes
	// only to the author, in the refusal; never into logs.
	before, after string
}

// Message is Error plus the masked text around the span, for the author:
// `near "export TOKEN=[flagged] ./run"`. Logs use Error, without it.
func (h Hit) Message() string {
	if h.before == "" && h.after == "" {
		return h.Error()
	}
	return fmt.Sprintf("%s, near %q", h.Error(), h.before+"[flagged]"+h.after)
}

func (h Hit) Error() string {
	return fmt.Sprintf("scan %s at %s, character %d: %s", h.Rule, h.Path, h.Offset, ruleText[h.Rule])
}

// GoString keeps %#v (and %#v of any struct holding a Hit) from printing
// the span.
func (h Hit) GoString() string { return h.Error() }

// LogValue keeps log/slog from printing the span.
func (h Hit) LogValue() slog.Value { return slog.StringValue(h.Error()) }

// SpanMAC returns the HMAC of the flagged span, the only form in which it
// may be stored (scan_allow).
func (h Hit) SpanMAC(k *mac.Keyring) (sum, keyID string) {
	return k.Sum([]byte(h.span))
}

// MatchesMAC reports whether the flagged span has MAC sum under key keyID,
// the form an allow marker stores. A marker whose key has left the keyring
// never matches (proposal 005).
func (h Hit) MatchesMAC(k *mac.Keyring, keyID, sum string) bool {
	return k.Verify(keyID, sum, []byte(h.span))
}

var ruleText = map[string]string{
	"secret.prefix":     "looks like an API key or token",
	"secret.pem":        "a PEM private key block",
	"secret.jwt":        "looks like a JSON Web Token",
	"secret.assignment": "a password or secret assigned in plain text",
	"secret.entropy":    "a long random-looking string, possibly a credential",
	"secret.hex":        "a long random-looking hex string, possibly a key",
	"secret.url":        "a password in a URL",
	"secret.webhook":    "a webhook URL, which is itself the credential",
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
	// Webhook URLs whose path is the credential.
	webhookRE = regexp.MustCompile(`(?i)(?:` +
		`hooks\.slack\.com/(?:services|workflows|triggers)/[A-Za-z0-9/_-]{16,}` +
		`|(?:discord|discordapp)\.com/api/webhooks/[0-9]+/[A-Za-z0-9_-]{16,}` +
		`|[a-z0-9-]+\.webhook\.office\.com/webhookb2/[A-Za-z0-9@/_-]{16,}` +
		`|hooks\.zapier\.com/hooks/catch/[0-9]+/[A-Za-z0-9]+` +
		`|chat\.googleapis\.com/v1/spaces/[A-Za-z0-9_-]+/messages\?[^\s"']*key=[A-Za-z0-9_-]{16,})`)
	pemRE       = regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY(?: BLOCK)?-----`)
	urlPassRE   = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.-]*://[^\s:/@]+:([^\s/@]+)@`)
	hexRE       = regexp.MustCompile(`^[0-9a-fA-F]+$`)
	hexLabelRE  = regexp.MustCompile(`(?i)(sha-?(1|224|256|384|512)?|md5|digest|checksum|commit|hash|rev(ision)?)[\s:=#"'-]*$`)
	jwtRE       = regexp.MustCompile(`(?:^|[^A-Za-z0-9_-])(eyJ[A-Za-z0-9_-]{8,}\.eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,})`)
	assignRE    = regexp.MustCompile(`(?i)(?:^|[^a-z0-9_])(?:password|passwd|pwd|passphrase|secret|api[_-]?key|access[_-]?token|auth[_-]?token|client[_-]?secret)["']?\s*[:=]\s*("[^"\s]{4,}"|'[^'\s]{4,}'|[^\s"',;{}\[\]]{4,})`)
	secretKeyRE = regexp.MustCompile(`(?i)^(password|passwd|pwd|passphrase|secret|api[_-]?key|access[_-]?token|auth[_-]?token|client[_-]?secret)$`)
	tokenRE     = regexp.MustCompile(`[A-Za-z0-9+/=_-]{32,}`)
	plainSegRE  = regexp.MustCompile(`^(?:[a-z0-9._-]*|[A-Z0-9._-]*|[A-Z][a-z0-9]*|\{[A-Za-z0-9_]+\})$`)
	uuidRE      = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	// References to a secret held elsewhere: secret://engine/path#field,
	// also 1Password op:// and vault://, with <placeholders> allowed. No
	// ':' or '@' after the scheme, so a password in a URL is still found.
	secretRefRE  = regexp.MustCompile(`(?:secret|vault|op)://[A-Za-z0-9<{$][^\s"'` + "`" + `(),;:@]*`)
	digitsRE     = regexp.MustCompile(`[0-9]+`)
	groupedPanRE = regexp.MustCompile(`[0-9]{4}(?:[ .-][0-9]{4}){2,3}(?:[ .-][0-9]{1,3})?`)
	amexPanRE    = regexp.MustCompile(`[0-9]{4}[ .-][0-9]{6}[ .-][0-9]{4,5}`) // 4-6-5 and 4-6-4
	envRefRE     = regexp.MustCompile(`^\$[A-Za-z_][A-Za-z0-9_]*$`)
	timeFieldRE  = regexp.MustCompile(`(At|_at|_ms|Ms)$|^epoch|^Epoch`)
)

// placeholders are assignment values that name a secret rather than hold
// one.
var placeholders = map[string]bool{
	"true": true, "false": true, "null": true, "none": true, "string": true,
	"required": true, "optional": true, "redacted": true,
	"changeme": true, "change-me": true, "changeit": true, "example": true,
	"placeholder": true, "your-api-key": true, "your_api_key": true,
}

// hashFields hold MACs or digests: high entropy by design.
var hashFields = map[string]bool{"content_mac": true, "span_mac": true, "commit": true}

// digestField matches other field names that hold digests.
var digestField = regexp.MustCompile(`(?i)(sha1|sha256|sha384|sha512|digest|checksum|integrity|hash|_mac$)`)

// opaqueField matches field names whose values are random by design and
// not credentials: identifiers, cursors and URLs (record ids, request ids,
// pagination cursors, next-page links in API examples). The entropy and
// hex rules skip them; the specific rules (prefixes, JWTs, PEM blocks,
// assignments, passwords in URLs) still apply.
var (
	opaqueField      = regexp.MustCompile(`(?i)^(id|ids|uuid|guid|etag|cursor|next|prev|previous|href|url|uri|link)$|[_-](id|ids|uuid|cursor|url|uri|link)$`)
	opaqueFieldCamel = regexp.MustCompile(`[a-z0-9](Id|Ids|ID|Uuid|Cursor|Url|URL|Uri|URI|Link)$`)
)

// credentialish matches field names that hold credentials even when they
// end like an id: session_id, api_key_id, auth_token_url, sessionId.
var credentialish = regexp.MustCompile(`(?i)session|token|secret|key|auth|pass|cred|sig|nonce|cookie`)

// opaque reports whether a field's values are random by design.
func opaque(field string) bool {
	if credentialish.MatchString(field) {
		return false
	}
	return opaqueField.MatchString(field) || opaqueFieldCamel.MatchString(field)
}

// Text scans one string field. path is its field path; its last segment
// decides the exemptions (hash fields, JSON Schema patterns, timestamps).
func Text(path, s string) []Hit {
	var hits []Hit
	var spans [][2]int // byte ranges already flagged
	orig := s
	add := func(rule string, start, end int) {
		before, after := context(orig, start, end)
		hits = append(hits, Hit{Rule: rule, Path: path, Offset: utf8.RuneCountInString(s[:start]), span: s[start:end],
			before: before, after: after})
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
	// A reference followed by ':' or '@' is a URL with credentials in it,
	// left for the URL rule.
	if refs := secretRefRE.FindAllStringIndex(s, -1); refs != nil {
		b := []byte(s)
		for _, m := range refs {
			if m[1] < len(s) && (s[m[1]] == ':' || s[m[1]] == '@') {
				continue
			}
			for i := m[0]; i < m[1]; i++ {
				b[i] = ' '
			}
		}
		s = string(b)
	}

	for _, m := range prefixRE.FindAllStringSubmatchIndex(s, -1) {
		add("secret.prefix", m[2], m[3])
	}
	for _, m := range webhookRE.FindAllStringIndex(s, -1) {
		add("secret.webhook", m[0], m[1])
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
	for _, m := range urlPassRE.FindAllStringSubmatchIndex(s, -1) {
		if !flagged(m[2], m[3]) && !placeholder(s[m[2]:m[3]]) {
			add("secret.url", m[2], m[3])
		}
	}
	if !hashFields[last] && !digestField.MatchString(last) && last != "pattern" && !opaque(strings.TrimSuffix(last, "{key}")) {
		for _, m := range tokenRE.FindAllStringIndex(s, -1) {
			t := s[m[0]:m[1]]
			switch {
			case flagged(m[0], m[1]), uuidRE.MatchString(strings.ToLower(t)), pathLike(t):
			case hexRE.MatchString(t):
				// Hex tops out at 4.0 bits per character, so it gets its
				// own threshold. A digest or commit label just before it
				// ("sha256:", "commit ") exempts it.
				if entropy(t) >= 3.5 && !hexLabelRE.MatchString(s[max(0, m[0]-16):m[0]]) {
					add("secret.hex", m[0], m[1])
				}
			case randomLooking(t):
				add("secret.entropy", m[0], m[1])
			}
		}
	}
	hits = append(hits, pans(s, timeFieldRE.MatchString(last), add)...)
	return dedupe(hits)
}

// contextRunes is how much text a refusal shows on each side of a span.
const contextRunes = 20

// maskRE finds what is masked in the context: anything token-like of 12
// or more characters, which a credential or its remainder would be.
var maskRE = regexp.MustCompile(`[A-Za-z0-9+/=_.~-]{12,}`)

// context returns up to contextRunes of s on each side of [start,end),
// within the span's line. A token cut by the window is dropped rather
// than shown in part, and long token-like runs are masked, so the context
// never carries a credential: only the words around it.
func context(s string, start, end int) (before, after string) {
	b := s[:start]
	if i := strings.LastIndexByte(b, '\n'); i >= 0 {
		b = b[i+1:]
	}
	if r := []rune(b); len(r) > contextRunes {
		b = string(r[len(r)-contextRunes:])
		if i := strings.IndexAny(b, " \t"); i >= 0 {
			b = b[i:] // drop the cut token
		} else {
			b = ""
		}
	}
	a := s[end:]
	if i := strings.IndexByte(a, '\n'); i >= 0 {
		a = a[:i]
	}
	if r := []rune(a); len(r) > contextRunes {
		a = string(r[:contextRunes])
		if i := strings.LastIndexAny(a, " \t"); i >= 0 {
			a = a[:i]
		} else {
			a = ""
		}
	}
	mask := func(t string) string { return maskRE.ReplaceAllString(t, "…") }
	return strings.TrimLeft(mask(b), " \t"), strings.TrimRight(mask(a), " \t")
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
		// A reference to a secret held elsewhere.
		strings.HasPrefix(v, "secret://"), strings.HasPrefix(v, "vault://"), strings.HasPrefix(v, "op://"),
		strings.HasPrefix(lv, "env:"), strings.HasPrefix(lv, "file:"),
		// Something that fetches it: $VAR, ${VAR}, $(cmd), `cmd`, a template.
		envRefRE.MatchString(v), strings.HasPrefix(v, "${"), strings.HasPrefix(v, "$("),
		strings.HasPrefix(v, "`"), strings.HasPrefix(v, "{{"),
		strings.HasPrefix(v, "<"), strings.HasPrefix(v, "%"),
		strings.Trim(lv, "*x.") == "":
		return true
	}
	return false
}

// pathLike reports whether a token is a URL or file path rather than one
// random string: it has a '/' and every segment between slashes is plain
// (lowercase, uppercase, Capitalized, or a {template} variable), e.g.
// com/v2/aggs/ticker/AAPL/range/1/day/2020-01-03. Base64 also uses '/',
// but its segments mix cases at random, so it still counts as a token.
func pathLike(t string) bool {
	if !strings.Contains(t, "/") {
		return false
	}
	for _, seg := range strings.Split(t, "/") {
		if !plainSegRE.MatchString(seg) {
			return false
		}
	}
	return true
}

// randomLooking applies the entropy rule (Shannon entropy ≥ 4.0 bits per
// character) to a token of 32 or more characters. A token must also mix
// letters and digits, which keeps long kebab-case names and English words
// out.
func randomLooking(t string) bool {
	var letter, digit bool
	for _, r := range t {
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
	return entropy(t) >= 4.0
}

// entropy is the Shannon entropy of t in bits per character.
func entropy(t string) float64 {
	counts := map[rune]int{}
	for _, r := range t {
		counts[r]++
	}
	h, n := 0.0, float64(utf8.RuneCountInString(t))
	for _, c := range counts {
		p := float64(c) / n
		h -= p * math.Log2(p)
	}
	return h
}

// pans finds card numbers: 13–19 digits, contiguous, in 4-digit groups or
// the 4-6-5 (and 4-6-4) grouping, split by one consistent space, dash or
// dot, that pass Luhn and start with a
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
	for _, re := range []*regexp.Regexp{groupedPanRE, amexPanRE} {
		for _, m := range re.FindAllStringIndex(s, -1) {
			g := s[m[0]:m[1]]
			sep := g[4]
			if strings.Count(g, string(sep)) != strings.Count(g, " ")+strings.Count(g, "-")+strings.Count(g, ".") {
				continue // mixed separators
			}
			check(m[0], m[1], strings.ReplaceAll(g, string(sep), ""))
		}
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

// Strings lists every string in a decoded value, keys included.
func Strings(v any) []string {
	var out []string
	var walk func(any)
	walk = func(v any) {
		switch t := v.(type) {
		case string:
			out = append(out, t)
		case map[string]any:
			for k, c := range t {
				out = append(out, k)
				walk(c)
			}
		case []any:
			for _, c := range t {
				walk(c)
			}
		}
	}
	walk(v)
	return out
}

// Outside keeps the hits from a raw-text scan whose span lies outside
// every given value. A body is scanned both as text (for what parsing
// drops, such as comments) and value by value (where field names decide
// exemptions); a span found inside a parsed value was judged there, with
// its field name, so the raw hit on it is a duplicate or a false positive
// the field's exemption already cleared.
func Outside(raw []Hit, values []string) []Hit {
	out := raw[:0]
	for _, h := range raw {
		inside := false
		for _, v := range values {
			if strings.Contains(v, h.span) {
				inside = true
				break
			}
		}
		if !inside {
			out = append(out, h)
		}
	}
	return out
}
