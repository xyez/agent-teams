// Package docsync publishes workstation Markdown to a remote document.
package docsync

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"agent-teams/internal/store"
)

// Client replaces the body of an existing remote document. Repeated calls
// for the same workspace, document and version must be safe to retry.
type Client interface {
	PutMarkdown(ctx context.Context, update Update) error
}

type Update struct {
	WorkspaceID int64
	DocumentID  string
	Version     int64
	Revision    string
	Markdown    []byte
}

type Status struct {
	SourcePath string
	Revision   string
	Version    int64
	State      string
	Error      string
	UpdatedAt  string
}

// Syncer serializes publication attempts in the document-sync process.
type Syncer struct {
	store  *store.Store
	client Client
	mu     sync.Mutex
	locks  map[documentKey]*documentLock
}

type documentKey struct {
	workspaceID int64
	documentID  string
}

type documentLock struct {
	slot  chan struct{}
	users int
}

func (s *Syncer) lock(ctx context.Context, key documentKey) (func(), error) {
	s.mu.Lock()
	entry := s.locks[key]
	if entry == nil {
		entry = &documentLock{slot: make(chan struct{}, 1)}
		s.locks[key] = entry
	}
	entry.users++
	s.mu.Unlock()
	release := func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		entry.users--
		if entry.users == 0 {
			delete(s.locks, key)
		}
	}
	select {
	case entry.slot <- struct{}{}:
		return func() { <-entry.slot; release() }, nil
	case <-ctx.Done():
		release()
		return nil, ctx.Err()
	}
}

func New(s *store.Store, client Client) *Syncer {
	return &Syncer{store: s, client: client, locks: make(map[documentKey]*documentLock)}
}

func (s *Syncer) Status(ctx context.Context, workspaceID int64, documentID string) (Status, error) {
	var value Status
	err := s.store.Reader().QueryRowContext(ctx, `SELECT source_path,revision,version,state,error,updated_at
		FROM document_sync WHERE workspace_id=? AND document_id=?`, workspaceID, documentID).
		Scan(&value.SourcePath, &value.Revision, &value.Version, &value.State, &value.Error, &value.UpdatedAt)
	return value, err
}

// Sync reads the current local Markdown and publishes the complete body. Run
// it again to retry a failed revision or to publish a newer local revision.
func (s *Syncer) Sync(ctx context.Context, workspaceID int64, sourcePath, documentID string) (Status, error) {
	extension := strings.ToLower(filepath.Ext(sourcePath))
	if documentID == "" || !filepath.IsLocal(sourcePath) || (extension != ".md" && extension != ".markdown") {
		return Status{}, errors.New("a workspace-relative Markdown source and document ID are required")
	}
	sourcePath = filepath.Clean(sourcePath)
	unlock, err := s.lock(ctx, documentKey{workspaceID, documentID})
	if err != nil {
		return Status{}, err
	}
	defer unlock()

	var root string
	if err := s.store.Reader().QueryRowContext(ctx,
		"SELECT root_path FROM workspaces WHERE id=? AND deleted_at IS NULL", workspaceID).Scan(&root); err != nil {
		return Status{}, err
	}
	body, err := readMarkdown(root, sourcePath)
	if err != nil {
		return Status{}, err
	}
	revision := fmt.Sprintf("%x", sha256.Sum256(body))
	prior, err := s.Status(ctx, workspaceID, documentID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return Status{}, err
	}
	same := prior.SourcePath == sourcePath && prior.Revision == revision
	if same && prior.State == "synced" {
		return prior, nil
	}
	status := Status{SourcePath: sourcePath, Revision: revision, Version: prior.Version, State: "pending"}
	if !same {
		status.Version++
	}
	if err := s.save(ctx, workspaceID, documentID, &status); err != nil {
		return Status{}, err
	}

	update := Update{WorkspaceID: workspaceID, DocumentID: documentID, Version: status.Version, Revision: revision, Markdown: body}
	publishErr := s.client.PutMarkdown(ctx, update)
	status.State = "synced"
	if publishErr != nil {
		status.State, status.Error = "failed", publishErr.Error()
	}
	final, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	err = s.save(final, workspaceID, documentID, &status)
	return status, errors.Join(publishErr, err)
}

func (s *Syncer) save(ctx context.Context, workspaceID int64, documentID string, status *Status) error {
	status.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	return s.store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO document_sync
			(workspace_id,document_id,source_path,revision,version,state,error,updated_at) VALUES(?,?,?,?,?,?,?,?)
			ON CONFLICT(workspace_id,document_id) DO UPDATE SET source_path=excluded.source_path,
			revision=excluded.revision,version=excluded.version,state=excluded.state,error=excluded.error,updated_at=excluded.updated_at`,
			workspaceID, documentID, status.SourcePath, status.Revision, status.Version, status.State, status.Error, status.UpdatedAt)
		return err
	})
}

func readMarkdown(rootPath, sourcePath string) ([]byte, error) {
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	source, err := root.Open(sourcePath)
	if err != nil {
		return nil, err
	}
	defer source.Close()
	return io.ReadAll(source)
}
