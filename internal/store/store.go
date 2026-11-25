// Package store owns the SQLite file. istando-server is the only process that
// opens it, and every connection it opens goes through Open.
package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"encoding/binary"
	"fmt"
	"net/url"
	"strings"

	_ "modernc.org/sqlite" // pure-Go SQLite with FTS5
)

//go:embed schema.sql
var schemaSQL string

// schemaVersion identifies the exact schema text and is stored in PRAGMA
// user_version once the schema is applied. It is derived from a hash of
// schema.sql, so every DDL change gets a new value without anyone having
// to remember a bump. It is positive and never 0 (0 means a new file).
var schemaVersion = func() int32 {
	h := sha256.Sum256([]byte(schemaSQL))
	v := int32(binary.BigEndian.Uint32(h[:4]) & 0x7fffffff)
	if v == 0 {
		v = 1
	}
	return v
}()

// Store wraps the database handle.
type Store struct {
	DB *sql.DB
}

// dsn builds a connection string that the driver applies on every new
// connection: foreign_keys and secure_delete are per connection and are not
// stored in the file, so they must not depend on a one-off Exec. Every
// transaction starts with BEGIN IMMEDIATE, so check-then-write operations
// hold the write lock from their first read.
func dsn(path string) (string, error) {
	// The path is the opaque part of a file: URI; '?' and '#' would end it.
	if strings.ContainsAny(path, "?#") {
		return "", fmt.Errorf("store: database path %q must not contain '?' or '#'", path)
	}
	q := url.Values{}
	for _, p := range []string{
		"foreign_keys(1)",
		"secure_delete(1)",
		"busy_timeout(5000)",
		"journal_mode(WAL)",
	} {
		q.Add("_pragma", p)
	}
	q.Set("_txlock", "immediate")
	return "file:" + path + "?" + q.Encode(), nil
}

// Open opens (creating if needed) the database at path and applies the
// schema if it is new.
func Open(ctx context.Context, path string) (*Store, error) {
	d, err := dsn(path)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", d)
	if err != nil {
		return nil, err
	}
	s := &Store{DB: db}
	if err := s.migrate(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error { return s.DB.Close() }

func (s *Store) migrate(ctx context.Context) error {
	return s.Tx(ctx, func(tx *sql.Tx) error {
		var v int32
		if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v); err != nil {
			return err
		}
		if v == schemaVersion {
			return nil
		}
		if v == 0 {
			if _, err := tx.ExecContext(ctx, schemaSQL); err != nil {
				return fmt.Errorf("store: apply schema: %w", err)
			}
		}
		for v != 0 && v != schemaVersion {
			m, ok := findMigration(v)
			if !ok {
				// A database from a build with no path to this one (another
				// branch, or a newer build) must not run without the
				// current triggers.
				return fmt.Errorf("store: database schema %d has no migration to this build's %d; recreate the database", v, schemaVersion)
			}
			if _, err := tx.ExecContext(ctx, m.sql); err != nil {
				return fmt.Errorf("store: migrate from schema %d: %w", v, err)
			}
			if v = m.to; v == 0 {
				v = schemaVersion
			}
		}
		_, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", schemaVersion))
		return err
	})
}

// Tx runs fn in a BEGIN IMMEDIATE transaction, committing if fn returns nil.
// It takes the write lock, so use it for writes only; reads go through
// s.DB directly (WAL readers don't wait for the writer). The transaction is
// rolled back if fn fails or panics, so a recovered panic never leaves the
// write lock held on a pooled connection.
func (s *Store) Tx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			tx.Rollback()
		}
	}()
	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	committed = true
	return nil
}
