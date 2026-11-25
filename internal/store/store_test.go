package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestOpenRejectsURIPathChars(t *testing.T) {
	for _, name := range []string{"a?mode=ro.db", "a#b.db"} {
		if _, err := Open(context.Background(), filepath.Join(t.TempDir(), name)); err == nil {
			t.Errorf("Open(%q) accepted", name)
		}
	}
}

// A panic inside Tx must release the write lock.
func TestTxPanicReleasesWriteLock(t *testing.T) {
	s := openFixture(t)
	ctx := context.Background()
	func() {
		defer func() { recover() }()
		s.Tx(ctx, func(tx *sql.Tx) error {
			tx.Exec(`INSERT INTO team (name) VALUES ('x')`)
			panic("boom")
		})
	}()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	err := s.Tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO team (name) VALUES ('y')`)
		return err
	})
	if err != nil {
		t.Fatalf("write after panic: %v", err)
	}
	var n int
	s.DB.QueryRow(`SELECT count(*) FROM team WHERE name = 'x'`).Scan(&n)
	if n != 0 {
		t.Error("panicked transaction was committed")
	}
}

func TestTxErrorRollsBack(t *testing.T) {
	s := openFixture(t)
	want := errors.New("fail")
	err := s.Tx(context.Background(), func(tx *sql.Tx) error {
		tx.Exec(`INSERT INTO team (name) VALUES ('x')`)
		return want
	})
	if !errors.Is(err, want) {
		t.Fatalf("err = %v", err)
	}
	var n int
	s.DB.QueryRow(`SELECT count(*) FROM team`).Scan(&n)
	if n != 0 {
		t.Error("failed transaction was committed")
	}
}

// A database made by a build with a different schema is refused, so it
// can't run without the current triggers.
func TestOpenRefusesOtherSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "istando.db")
	s, err := Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`PRAGMA user_version = 1`); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if _, err := Open(context.Background(), path); err == nil || !strings.Contains(err.Error(), "no migration") {
		t.Fatalf("err = %v, want a recreate error", err)
	}
}
