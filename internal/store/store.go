// Package store owns the SQLite file. htg-server is the only process that
// opens it, and every connection it opens goes through Open.
package store

import (
	"context"
	"database/sql"
	_ "embed"
	"fmt"
	"net/url"

	_ "modernc.org/sqlite" // pure-Go SQLite with FTS5
)

//go:embed schema.sql
var schemaSQL string

// schemaVersion is stored in PRAGMA user_version once the schema is applied.
const schemaVersion = 1

// Store wraps the database handle.
type Store struct {
	DB *sql.DB
}

// dsn builds a connection string that the driver applies on every new
// connection: foreign_keys and secure_delete are per connection and are not
// stored in the file, so they must not depend on a one-off Exec. Every
// transaction starts with BEGIN IMMEDIATE, so check-then-write operations
// hold the write lock from their first read.
func dsn(path string) string {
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
	return "file:" + path + "?" + q.Encode()
}

// Open opens (creating if needed) the database at path and applies the
// schema if it is new.
func Open(ctx context.Context, path string) (*Store, error) {
	db, err := sql.Open("sqlite", dsn(path))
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
		var v int
		if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v); err != nil {
			return err
		}
		switch {
		case v == schemaVersion:
			return nil
		case v != 0:
			return fmt.Errorf("store: database schema version %d, this build expects %d", v, schemaVersion)
		}
		if _, err := tx.ExecContext(ctx, schemaSQL); err != nil {
			return fmt.Errorf("store: apply schema: %w", err)
		}
		_, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", schemaVersion))
		return err
	})
}

// Tx runs fn in a BEGIN IMMEDIATE transaction, committing if fn returns nil.
func (s *Store) Tx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}
