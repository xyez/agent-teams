package worktree

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestManagedWorktreeReusesBranchAndRejectsDirtyRemoval(t *testing.T) {
	ctx := context.Background()
	repo, state := t.TempDir(), t.TempDir()
	run := func(dir string, args ...string) string {
		t.Helper()
		out, err := git(ctx, dir, args...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	run(repo, "init", "-b", "main")
	run(repo, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.com", "commit", "--allow-empty", "-m", "base")
	tree, err := Resolve(ctx, repo, ".", state, 5, 9)
	if err != nil {
		t.Fatal(err)
	}
	if err := tree.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	if got := run(tree.Path, "branch", "--show-current"); got != tree.Branch {
		t.Fatalf("branch = %s", got)
	}
	if err := tree.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(tree.Path, "owned")
	if err := os.WriteFile(path, []byte("isolated"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := tree.Remove(ctx); err == nil {
		t.Fatal("removed a dirty worktree")
	}
	if _, err := os.Stat(filepath.Join(repo, "owned")); !os.IsNotExist(err) {
		t.Fatalf("shared checkout changed: %v", err)
	}
	run(tree.Path, "add", "owned")
	run(tree.Path, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.com", "commit", "-m", "isolated")
	commit := run(tree.Path, "rev-parse", "HEAD")
	if err := tree.Remove(ctx); err != nil {
		t.Fatal(err)
	}
	if got := run(repo, "rev-parse", tree.Branch); got != commit {
		t.Fatalf("removed branch content = %s, want %s", got, commit)
	}
	if err := tree.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	if got := run(tree.Path, "rev-parse", "HEAD"); got != commit {
		t.Fatalf("reattached worktree content = %s, want %s", got, commit)
	}
}
