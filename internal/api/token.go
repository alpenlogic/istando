package api

import (
	"fmt"
	"os"
	"strings"
)

// ReadTokenFile reads a token file, refusing one that group or others can
// read: a token is a credential.
func ReadTokenFile(path string) (string, error) {
	if path == "" {
		return "", fmt.Errorf("no token file; pass -token-file or set ISTANDO_TOKEN_FILE")
	}
	fi, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("%s is readable by group or others; chmod 600 it", path)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	token := strings.TrimSpace(string(b))
	if token == "" {
		return "", fmt.Errorf("%s is empty", path)
	}
	return token, nil
}
