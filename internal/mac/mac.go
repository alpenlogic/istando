// Package mac computes keyed content hashes (HMAC-SHA256). Each MAC is
// stored with the id of the key that made it; MACs from different keys are
// never compared, and old keys are kept verify-only.
package mac

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
)

// MinKeyBytes is the shortest key accepted.
const MinKeyBytes = 32

var keyIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// Keyring holds the current signing key and any older verify-only keys.
// Key material never leaves this package.
type Keyring struct {
	current string
	keys    map[string][]byte
}

// NewKeyring returns a keyring whose current key is id. Older keys can be
// added with AddVerifyOnly.
func NewKeyring(id string, key []byte) (*Keyring, error) {
	k := &Keyring{keys: map[string][]byte{}}
	if err := k.add(id, key); err != nil {
		return nil, err
	}
	k.current = id
	return k, nil
}

// AddVerifyOnly adds a retired key, used only to verify existing MACs.
func (k *Keyring) AddVerifyOnly(id string, key []byte) error { return k.add(id, key) }

func (k *Keyring) add(id string, key []byte) error {
	if !keyIDPattern.MatchString(id) {
		return fmt.Errorf("mac: invalid key id %q", id)
	}
	if len(key) < MinKeyBytes {
		return fmt.Errorf("mac: key %q is shorter than %d bytes", id, MinKeyBytes)
	}
	if _, dup := k.keys[id]; dup {
		return fmt.Errorf("mac: duplicate key id %q", id)
	}
	k.keys[id] = append([]byte(nil), key...)
	return nil
}

// LoadKeyFile reads a key file. Each line is "current <key-id> <hex key>"
// or "verify <key-id> <hex key>"; exactly one line is current. Verify-only
// keys are retired keys kept as long as any stored MAC uses them. Blank
// lines and lines starting with # are ignored. The file must not be
// readable by group or others.
func LoadKeyFile(path string) (*Keyring, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("mac: key file: %w", err)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("mac: key file %s is readable by others; chmod 600 it", path)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("mac: key file: %w", err)
	}
	type entry struct {
		id  string
		key []byte
	}
	var current *entry
	var verify []entry
	for i, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		// Errors name the line, never echo it: it holds key material.
		f := strings.Fields(line)
		if len(f) != 3 {
			return nil, fmt.Errorf("mac: key file line %d: want \"current|verify <key-id> <hex key>\"", i+1)
		}
		key, err := hex.DecodeString(f[2])
		if err != nil {
			return nil, fmt.Errorf("mac: key file line %d: key is not hex", i+1)
		}
		switch f[0] {
		case "current":
			if current != nil {
				return nil, fmt.Errorf("mac: key file line %d: more than one current key", i+1)
			}
			current = &entry{f[1], key}
		case "verify":
			verify = append(verify, entry{f[1], key})
		default:
			return nil, fmt.Errorf("mac: key file line %d: want \"current\" or \"verify\"", i+1)
		}
	}
	if current == nil {
		return nil, errors.New("mac: key file: no current key")
	}
	k, err := NewKeyring(current.id, current.key)
	if err != nil {
		return nil, err
	}
	for _, v := range verify {
		if err := k.AddVerifyOnly(v.id, v.key); err != nil {
			return nil, err
		}
	}
	return k, nil
}

// CurrentID is the id of the signing key.
func (k *Keyring) CurrentID() string { return k.current }

// Sum returns the hex MAC of data under the current key, and that key's id.
func (k *Keyring) Sum(data []byte) (sum, keyID string) {
	return k.sum(k.current, data), k.current
}

// Verify reports whether sum is the MAC of data under key keyID.
func (k *Keyring) Verify(keyID, sum string, data []byte) bool {
	if _, ok := k.keys[keyID]; !ok {
		return false
	}
	return hmac.Equal([]byte(k.sum(keyID, data)), []byte(sum))
}

func (k *Keyring) sum(id string, data []byte) string {
	h := hmac.New(sha256.New, k.keys[id])
	h.Write(data)
	return hex.EncodeToString(h.Sum(nil))
}
