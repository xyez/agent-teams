// Package store opens and migrates the local, durable SQLite database.
package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"sync"

	_ "modernc.org/sqlite"
)

//go:embed migrations/*.sql
var migrations embed.FS

// LatestSchemaVersion returns the version of the last bundled migration.
func LatestSchemaVersion() int {
	entries, _ := fs.ReadDir(migrations, "migrations")
	return len(entries)
}

type Store struct {
	db        *sql.DB
	writer    *sql.DB
	changesMu sync.Mutex
	changes   chan struct{}
}

func Open(ctx context.Context, path string) (*Store, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return nil, fmt.Errorf("open database file: %w", err)
	}
	if err := file.Close(); err != nil {
		return nil, err
	}

	dsn := url.URL{Scheme: "file", Path: path}
	query := url.Values{
		"_pragma": {"busy_timeout(5000)", "foreign_keys(1)"},
		"_txlock": {"immediate"},
	}
	dsn.RawQuery = query.Encode()
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, err
	}
	// A returned read cursor must never leave a WAL snapshot for a later,
	// unrelated read (such as checking the committed generation after a swap).
	db.SetMaxIdleConns(0)
	writer, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	// SQLite allows one writer at a time. Keep its connection separate from
	// read cursors so BEGIN IMMEDIATE cannot inherit a reader's WAL snapshot.
	writer.SetMaxOpenConns(1)
	s := &Store{db: db, writer: writer, changes: make(chan struct{})}
	if err := s.initialize(ctx); err != nil {
		_ = s.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error { return errors.Join(s.db.Close(), s.writer.Close()) }

// Reader permits queries without exposing the database's write methods.
type Reader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func (s *Store) Reader() Reader { return s.db }

// View opens a deferred read transaction for a consistent snapshot.
func (s *Store) View(ctx context.Context, fn func(Reader) error) error {
	return s.transaction(ctx, &sql.TxOptions{ReadOnly: true}, func(tx *sql.Tx) error { return fn(tx) })
}

// WriteProjection commits projection receipts without waking consumers of domain events.
func (s *Store) WriteProjection(ctx context.Context, fn func(*sql.Tx) error) error {
	return s.transaction(ctx, nil, fn)
}

// Write reserves the writer before reading preconditions and commits all state and events together.
func (s *Store) Write(ctx context.Context, fn func(*sql.Tx) error) error {
	if err := s.transaction(ctx, nil, fn); err != nil {
		return err
	}
	s.changesMu.Lock()
	close(s.changes)
	s.changes = make(chan struct{})
	s.changesMu.Unlock()
	return nil
}

func (s *Store) transaction(ctx context.Context, options *sql.TxOptions, fn func(*sql.Tx) error) error {
	db := s.writer
	if options != nil && options.ReadOnly {
		db = s.db
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	discard := func() { _ = conn.Raw(func(any) error { return driver.ErrBadConn }) }
	defer func() {
		if ctx.Err() != nil {
			// SQLite interruption is connection-scoped. Do not pool a
			// connection that ran statements for a canceled transaction.
			discard()
		}
	}()

	// Own BEGIN and COMMIT/ROLLBACK on the same connection even if the HTTP
	// caller disconnects. Individual queries still observe the caller's context.
	tx, err := conn.BeginTx(context.WithoutCancel(ctx), options)
	if err != nil {
		discard()
		return fmt.Errorf("begin SQLite transaction: %w", err)
	}
	defer func() {
		if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
			discard()
		}
	}()
	if err := fn(tx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		discard()
		return fmt.Errorf("commit SQLite transaction: %w", err)
	}
	return nil
}

// Changed closes after the next committed transaction. Subscribe before querying.
func (s *Store) Changed() <-chan struct{} {
	s.changesMu.Lock()
	defer s.changesMu.Unlock()
	return s.changes
}

func (s *Store) initialize(ctx context.Context) error {
	var mode string
	if err := s.db.QueryRowContext(ctx, "PRAGMA journal_mode=WAL").Scan(&mode); err != nil {
		return fmt.Errorf("enable WAL: %w", err)
	}
	if mode != "wal" {
		return fmt.Errorf("expected WAL journal mode, got %q", mode)
	}
	entries, err := fs.ReadDir(migrations, "migrations")
	if err != nil {
		return err
	}
	return s.Write(ctx, func(tx *sql.Tx) error {
		var version int
		if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
			return err
		}
		if version > len(entries) {
			return fmt.Errorf("database migration %d is newer than supported %d", version, len(entries))
		}
		for _, entry := range entries[version:] {
			script, err := fs.ReadFile(migrations, "migrations/"+entry.Name())
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, string(script)); err != nil {
				return fmt.Errorf("apply %s: %w", entry.Name(), err)
			}
			version++
		}
		_, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version=%d", version))
		return err
	})
}
