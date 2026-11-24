package api

import (
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A pinned certificate is trusted; without it the same server is not.
func TestHTTPClientPinsCA(t *testing.T) {
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"status":"ok"}`))
	}))
	defer ts.Close()
	f := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(f, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ts.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	pinned, err := HTTPClient(f, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err := (&Client{BaseURL: ts.URL, HTTP: pinned}).Health(t.Context()); err != nil {
		t.Fatalf("pinned: %v", err)
	}
	plain, _ := HTTPClient("", 5*time.Second)
	if err := (&Client{BaseURL: ts.URL, HTTP: plain}).Health(t.Context()); err == nil {
		t.Fatal("an unpinned client trusted a self-signed server")
	}
	if _, err := HTTPClient(filepath.Join(t.TempDir(), "missing.pem"), time.Second); err == nil {
		t.Fatal("missing CA file")
	}
}
