package mac

import (
	"bytes"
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
	dir := t.TempDir()
	p := filepath.Join(dir, "key")
	line := "dev-1 " + strings.Repeat("ab", 32) + "\n"
	if err := os.WriteFile(p, []byte(line), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadKeyFile(p); err == nil {
		t.Error("world-readable key file accepted")
	}
	os.Chmod(p, 0o600)
	kr, err := LoadKeyFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if kr.CurrentID() != "dev-1" {
		t.Errorf("id = %q", kr.CurrentID())
	}
	os.WriteFile(p, []byte("dev-1 not-hex-SECRET"), 0o600)
	_, err = LoadKeyFile(p)
	if err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Errorf("bad key error = %v (must not echo contents)", err)
	}
}
