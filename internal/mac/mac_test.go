package mac

import (
	"bytes"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestKeyring(t *testing.T) {
	k1 := bytes.Repeat([]byte{1}, 32)
	k2 := bytes.Repeat([]byte{2}, 32)
	old, err := NewKeyring("k1", k1)
	if err != nil {
		t.Fatal(err)
	}
	sum1, id1 := old.Sum([]byte("hello"))

	// Rotate: k2 signs, k1 verifies only.
	kr, err := NewKeyring("k2", k2)
	if err != nil {
		t.Fatal(err)
	}
	if err := kr.AddVerifyOnly("k1", k1); err != nil {
		t.Fatal(err)
	}
	sum2, id2 := kr.Sum([]byte("hello"))
	if id1 != "k1" || id2 != "k2" || sum1 == sum2 {
		t.Fatalf("ids %s %s, sums equal %v", id1, id2, sum1 == sum2)
	}
	if !kr.Verify("k1", sum1, []byte("hello")) || !kr.Verify("k2", sum2, []byte("hello")) {
		t.Error("verify failed for a valid MAC")
	}
	if kr.Verify("k2", sum1, []byte("hello")) {
		t.Error("a MAC verified under the wrong key")
	}
	if kr.Verify("k3", sum1, []byte("hello")) {
		t.Error("unknown key id verified")
	}
	if _, err := NewKeyring("k", []byte("short")); err == nil {
		t.Error("short key accepted")
	}
	if _, err := NewKeyring("Bad ID", k1); err == nil {
		t.Error("bad key id accepted")
	}
}

func TestLoadKeyFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "key")
	k1, k2 := strings.Repeat("ab", 32), strings.Repeat("cd", 32)
	write := func(body string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(p, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
		os.Chmod(p, mode)
	}

	write("current dev-1 "+k1+"\n", 0o644)
	if _, err := LoadKeyFile(p); err == nil {
		t.Error("world-readable key file accepted")
	}

	write("# keys\n\ncurrent dev-2 "+k2+"\nverify dev-1 "+k1+"\n", 0o600)
	kr, err := LoadKeyFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if kr.CurrentID() != "dev-2" {
		t.Errorf("current = %q", kr.CurrentID())
	}
	// A MAC made before rotation still verifies.
	old, _ := NewKeyring("dev-1", mustHex(t, k1))
	sum, id := old.Sum([]byte("x"))
	if !kr.Verify(id, sum, []byte("x")) {
		t.Error("verify-only key does not verify")
	}

	for _, bad := range []string{
		"verify dev-1 " + k1 + "\n",                            // no current key
		"current dev-1 " + k1 + "\ncurrent dev-2 " + k2 + "\n", // two current keys
		"current dev-1 " + k1 + "\nverify dev-1 " + k2 + "\n",  // duplicate id
		"dev-1 " + k1 + "\n",                                   // old format
		"current dev-1 not-hex-SECRET\n",                       // bad hex
		"retired dev-1 " + k1 + "\ncurrent dev-2 " + k2 + "\n", // unknown role
	} {
		write(bad, 0o600)
		_, err := LoadKeyFile(p)
		if err == nil {
			t.Errorf("accepted %q", bad)
		} else if strings.Contains(err.Error(), "SECRET") || strings.Contains(err.Error(), k1) {
			t.Errorf("error echoes key material: %v", err)
		}
	}
}

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
