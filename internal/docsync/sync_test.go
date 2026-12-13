package docsync_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"agent-teams/internal/docsync"
	"agent-teams/internal/hub"
	"agent-teams/internal/store"
)

type mockFeishu struct {
	attempts []docsync.Update
	failure  error
}

func (m *mockFeishu) PutMarkdown(_ context.Context, update docsync.Update) error {
	m.attempts = append(m.attempts, update)
	return m.failure
}

func TestLocalMarkdownSyncRetriesWithoutWritingSource(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "agt.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	workspace, err := hub.New(db).CreateWorkspace(ctx, "example", root, nil)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "notes.md")
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("# First\n")
	remote := &mockFeishu{failure: errors.New("temporarily unavailable")}
	syncer := docsync.New(db, remote)
	first, err := syncer.Sync(ctx, workspace, "notes.md", "mock-document")
	if !errors.Is(err, remote.failure) || first.State != "failed" || first.Version != 1 {
		t.Fatalf("initial attempt: %+v %v", first, err)
	}
	saved, err := syncer.Status(ctx, workspace, "mock-document")
	if err != nil || saved != first {
		t.Fatalf("durable failed state: %+v %v", saved, err)
	}
	remote.failure = nil
	syncer = docsync.New(db, remote) // retry may run in a later process
	second, err := syncer.Sync(ctx, workspace, "notes.md", "mock-document")
	if err != nil || second.State != "synced" || second.Version != first.Version || second.Revision != first.Revision {
		t.Fatalf("retry: %+v %v", second, err)
	}
	if again, err := syncer.Sync(ctx, workspace, "notes.md", "mock-document"); err != nil || again != second || len(remote.attempts) != 2 {
		t.Fatalf("duplicate: %+v %v (%d attempts)", again, err, len(remote.attempts))
	}
	write("# Second\n")
	next, err := syncer.Sync(ctx, workspace, "notes.md", "mock-document")
	if err != nil || next.Version != 2 || next.Revision == first.Revision || string(remote.attempts[2].Markdown) != "# Second\n" {
		t.Fatalf("new local revision: %+v %v", next, err)
	}
	write("# First\n")
	reverted, err := syncer.Sync(ctx, workspace, "notes.md", "mock-document")
	if err != nil || reverted.Version != 3 || reverted.Revision != first.Revision || len(remote.attempts) != 4 {
		t.Fatalf("reverted local revision: %+v %v", reverted, err)
	}
	body, err := os.ReadFile(path)
	if err != nil || string(body) != "# First\n" {
		t.Fatalf("local source changed: %q %v", body, err)
	}
}
