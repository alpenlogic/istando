package scan

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"istando.dev/internal/mac"
)

// Test values are assembled at run time so the repository itself holds no
// credential-shaped strings for other scanners to flag.
var (
	awsKey   = "AKIA" + "IOSFODNN7EXAMPLE"
	ghToken  = "ghp_" + strings.Repeat("a1B2c3D4e5", 4)
	skKey    = "sk-" + "proj-" + "Zx9Qw8Er7Ty6Ui5Op4As3Df2"
	jwt      = "eyJ" + "hbGciOiJIUzI1NiJ9" + ".eyJ" + "zdWIiOiIxMjM0NTY3ODkwIn0" + ".dozjgNryP4J3jVmNHl0w5N_XgL0n3I9PlFUP0THsR8U"
	pem      = "-----BEGIN " + "RSA PRIVATE KEY-----\nMIIB\n-----END RSA PRIVATE KEY-----"
	random40 = "q8ZtR3vXk9Lm2Wp7Yb4Nc6Hd1Jf5Gs0Ae8Ui3Ko7"
	hexKey   = "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"
	pgp      = "-----BEGIN " + "PGP PRIVATE KEY BLOCK-----"
)

func TestText(t *testing.T) {
	tests := []struct {
		name, path, in string
		rules          []string // in order; nil = no hit
	}{
		// Credentials.
		{"aws key", "body", "key " + awsKey + " here", []string{"secret.prefix"}},
		{"github token", "body", ghToken, []string{"secret.prefix"}},
		{"sk- key", "metadata.notes", "use " + skKey, []string{"secret.prefix"}},
		{"pem block", "body", pem, []string{"secret.pem"}},
		{"jwt", "body", "Authorization: Bearer " + jwt, []string{"secret.jwt"}},
		{"password assignment", "body", "db password=hunter2x now", []string{"secret.assignment"}},
		{"quoted api key", "body", `api_key: "Q1w2E3r4"`, []string{"secret.assignment"}},
		{"high entropy", "body", "token " + random40, []string{"secret.entropy"}},
		// References to a secret, not values (discobot, the OpenBao skill).
		{"secret ref with placeholder", "body", "point at a secret with a `secret://<principal>/massive#api_key` reference", nil},
		{"secret ref with field", "body", "refer to secrets as secret://lori/massive#api_key", nil},
		{"command substitution", "body", `MASSIVE_API_KEY="$(bao kv get -field=api_key <principal>/massive)" ./fetcher`, nil},
		{"api key from a command", "body", "api_key=$(bao kv get -field=api_key lori/massive)", nil},
		{"api key from a variable", "body", "api_key=$MASSIVE_KEY", nil},
		{"api key from backticks", "body", "api_key: `bao kv get -field=api_key x`", nil},
		{"stdin", "body", "pbpaste | bao kv put <principal>/gmail api_key=-", nil},
		{"1password ref", "body", "password=op://vault/item/password", nil},
		{"env ref", "body", "password=env:DB_PASS", nil},
		{"dummy", "body", "password: changeme", nil},
		// The literal values beside them are still found.
		{"literal beside a ref", "body", "secret://lori/massive#api_key and api_key=Q1w2E3r4t5", []string{"secret.assignment"}},
		{"password in a vault url", "body", "vault://admin:Tr0ub4dor3xyz@vault.internal/x", []string{"secret.url"}},
		{"dollar inside a literal", "body", "password=hunt$er2x", []string{"secret.assignment"}},
		// Real-data false positives (discobot, Massive OpenAPI).
		{"url path", "body",
			"https://api.massive.com/v2/aggs/ticker/AAPL/range/1/day/2020-01-03/2020-01-10?cursor=x", nil},
		{"templated path", "body", "/v2/aggs/grouped/locale/us/market/stocks/{date}/{stocksTicker}/prev", nil},
		{"base64 with slashes is still a token", "body", "key " + "q8ZtR3vX/k9Lm2Wp7Yb4/Nc6Hd1Jf5Gs0Ae8Ui3Ko7", []string{"secret.entropy"}},
		{"request id field", "body.example.request_id", "6a7e466379af0a71039d60cc78e72282", nil},
		{"camel id field", "body.example.requestId", random40, nil},
		{"cursor field", "body.example.cursor", random40, nil},
		{"next url field", "body.example.next_url", "https://api.massive.com/v3/reference/dividends?cursor=" + random40, nil},
		{"id field keeps specific rules", "body.example.id", awsKey, []string{"secret.prefix"}},
		{"paid is not an id", "body.paid", random40, []string{"secret.entropy"}},
		{"recordings is not an id", "body.recordings", random40, []string{"secret.entropy"}},
		{"prevent is not an id", "body.prevent", random40, []string{"secret.entropy"}},
		// discobot's probes of the relaxed rules.
		{"slack webhook in a url field", "body.webhook_url", "https://hooks.slack.com/services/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", []string{"secret.webhook"}},
		{"discord webhook", "body", "https://discord.com/api/webhooks/123456789012345678/q8ZtR3vXk9Lm2Wp7Yb4Nc6Hd1Jf5", []string{"secret.webhook"}},
		{"session id is a credential", "body.session_id", random40, []string{"secret.entropy"}},
		{"api key id is a credential", "body.apiKeyId", random40, []string{"secret.entropy"}},
		{"token url is not exempt", "body.token_url", "https://x.example/" + random40, []string{"secret.entropy"}},
		// Cards.
		{"visa", "body", "card 4111111111111111 ok", []string{"pan"}},
		{"grouped with spaces", "body", "4111 1111 1111 1111", []string{"pan"}},
		{"grouped with dashes", "body", "5500-0000-0000-0004", []string{"pan"}},
		{"in a csv row", "body", "name,card\nx,4111111111111111\n", []string{"pan"}},
		{"amex grouping", "body", "card 3782 822463 10005", []string{"pan"}},
		{"dotted groups", "body", "4111.1111.1111.1111", []string{"pan"}},
		{"connection string", "metadata.uri", "postgres://app:Tr0ub4dor3xyz@db.internal:5432/prod", []string{"secret.url"}},
		{"pgp private key", "body", pgp, []string{"secret.pem"}},
		{"hex key", "body", "key " + hexKey, []string{"secret.hex"}},

		// False positives that must not be flagged.
		{"task- is not sk-", "body", "ask-me-anything-for-the-team-today", nil},
		{"placeholder password", "body", "password: ${DB_PASSWORD}", nil},
		{"schema password field", "body", `password: { type: string }`, nil},
		{"secret ref", "body", "api_key: secret://lori/mail/token", nil},
		{"redacted password", "body", "password=********", nil},
		{"uuid", "body", "id 3f2b8c1e-9d4a-4f6b-8e2c-1a7d5b9c0e3f", nil},
		{"long kebab name", "body", "registry-kind-definition-for-long-running-workflows", nil},
		{"English sentence", "summary", "Defines a kind of registry entry and its rules.", nil},
		{"git sha in commit field", "metadata.commit", "9fceb02d0ae598e95dc970b74767f19372d61af8a", nil},
		{"mac field", "content_mac", random40, nil},
		{"schema pattern", "body.properties.id.pattern", random40, nil},
		{"secret ref with entropy", "metadata.credentialRef", "secret://" + strings.ToLower(random40), nil},
		{"fails luhn", "body", "4111111111111112", nil},
		{"wrong prefix", "body", "7111111111111114", nil},
		{"part of a longer run", "body", "94111111111111111", nil},
		{"too short", "body", "411111111111", nil},
		{"epoch millis", "body", "at 1763856000000", nil},
		{"13 digits in a timestamp field", "metadata.createdAt", "4222222222222", nil},
		{"mixed separators", "body", "4111 1111-1111 1111", nil},
		{"phone number", "body", "+1 555 867 5309", nil},
		{"url with placeholder password", "metadata.uri", "postgres://app:${DB_PASS}@db/prod", nil},
		{"url with user only", "metadata.uri", "ssh://git@github.com/x/y.git", nil},
		{"labelled sha256", "body", "sha256:" + hexKey, nil},
		{"commit in prose", "body", "fixed in commit 9fceb02d0ae598e95dc970b74767f19372d61af8", nil},
		{"digest field", "metadata.checksum", random40, nil},
		{"sha256 field", "metadata.files[0].sha256", hexKey, nil},
		{"low-entropy hex", "body", strings.Repeat("ab", 20), nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hits := Text(tt.path, tt.in)
			var got []string
			for _, h := range hits {
				got = append(got, h.Rule)
			}
			if strings.Join(got, ",") != strings.Join(tt.rules, ",") {
				t.Fatalf("rules %v, want %v", got, tt.rules)
			}
		})
	}
}

func TestHitNeverHoldsValueInText(t *testing.T) {
	hits := Text("metadata.notes", "x "+awsKey)
	if len(hits) != 1 {
		t.Fatalf("hits %v", hits)
	}
	h := hits[0]
	if h.Offset != 2 || h.Path != "metadata.notes" {
		t.Fatalf("hit %+v", h)
	}
	for _, s := range []string{h.Error(), h.Rule, h.Path} {
		if strings.Contains(s, "IOSFODNN") {
			t.Fatalf("value leaked: %q", s)
		}
	}
}

// A span never reaches text through any formatting path, including %#v of
// a struct holding hits and log/slog.
func TestSpanNeverFormatted(t *testing.T) {
	hits := Text("body", awsKey)
	holder := struct{ Hits []Hit }{hits}
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	log.Info("scan", "hit", hits[0], "hits", hits)
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("scan", "hit", hits[0])
	out := fmt.Sprintf("%v %+v %#v %s %q %v %+v %#v", hits[0], hits[0], hits[0], hits[0], hits[0], holder, holder, holder) + buf.String()
	if strings.Contains(out, "IOSFODNN") {
		t.Fatalf("span leaked:\n%s", out)
	}
}

func TestOffsetIsInCharacters(t *testing.T) {
	hits := Text("body", "ééé 4111111111111111")
	if len(hits) != 1 || hits[0].Offset != 4 {
		t.Fatalf("hits %+v", hits)
	}
}

func TestValue(t *testing.T) {
	v := map[string]any{
		"password": "plaintext1",
		"nested":   map[string]any{"list": []any{"ok", "card 4111111111111111"}},
		"cardNo":   json.Number("4111111111111111"),
		"apiKey":   "secret://x/y",
		"patternProperties": map[string]any{
			random40: map[string]any{"type": "string"},
		},
	}
	var got []string
	for _, h := range Value("metadata", v) {
		got = append(got, h.Rule+"@"+h.Path)
	}
	want := "pan@metadata.cardNo,pan@metadata.nested.list[1],secret.assignment@metadata.password"
	if strings.Join(got, ",") != want {
		t.Fatalf("got %v\nwant %s", got, want)
	}
}

func TestSpanMAC(t *testing.T) {
	k, err := mac.NewKeyring("k1", []byte(strings.Repeat("k", 32)))
	if err != nil {
		t.Fatal(err)
	}
	a := Text("body", awsKey)[0]
	b := Text("other", "  "+awsKey)[0]
	sa, id := a.SpanMAC(k)
	sb, _ := b.SpanMAC(k)
	if sa != sb || id != "k1" || strings.Contains(sa, "IOSFODNN") {
		t.Fatalf("span MACs %s %s", sa, sb)
	}
}

// The refusal quotes the words around a hit, never the hit or another
// token-like run beside it.
func TestMessageContext(t *testing.T) {
	second := "Zq8tR3vXk9Lm2Wp7"
	for _, tt := range []struct {
		text, want string
	}{
		{"line one\nexport DB password=hunter2x ./run now\nline three", `near "export DB password=[flagged] ./run now"`},
		{"api_key=Q1w2E3r4t5 " + second, `near "api_key=[flagged] …"`},
		{"a long preamble that is cut off here password=hunter2x and then a long tail that is cut", `near "off here password=[flagged] and then a long"`},
	} {
		hits := Text("body", tt.text)
		if len(hits) != 1 {
			t.Fatalf("%q: %d hits", tt.text, len(hits))
		}
		m := hits[0].Message()
		if !strings.Contains(m, tt.want) {
			t.Errorf("%q: message %s, want %s", tt.text, m, tt.want)
		}
		for _, secret := range []string{"hunter2x", "Q1w2E3r4t5", second} {
			if strings.Contains(m, secret) {
				t.Errorf("message leaks %s: %s", secret, m)
			}
		}
		if strings.Contains(hits[0].Error(), "near") {
			t.Errorf("Error, used in logs, carries context: %s", hits[0].Error())
		}
	}
}
