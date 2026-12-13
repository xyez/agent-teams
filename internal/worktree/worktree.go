package worktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

type Entry struct {
	Repo   string `json:"repo"`
	Path   string `json:"path"`
	Branch string `json:"branch"`
}

func git(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	// The role cannot inherit a terminal's alternate Git repository/index.
	for _, value := range os.Environ() {
		if !strings.HasPrefix(value, "GIT_DIR=") && !strings.HasPrefix(value, "GIT_WORK_TREE=") &&
			!strings.HasPrefix(value, "GIT_INDEX_FILE=") && !strings.HasPrefix(value, "GIT_COMMON_DIR=") {
			cmd.Env = append(cmd.Env, value)
		}
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}

func Resolve(ctx context.Context, workspace, repo, state string, workspaceID, roleID int64) (Entry, error) {
	if !filepath.IsAbs(repo) {
		repo = filepath.Join(workspace, repo)
	}
	root, err := git(ctx, repo, "rev-parse", "--show-toplevel")
	if err != nil {
		return Entry{}, err
	}
	name := fmt.Sprintf("w%d-r%d", workspaceID, roleID)
	return Entry{Repo: root, Path: filepath.Join(state, "worktrees", name), Branch: "agt/" + name}, nil
}

func (e Entry) managed(ctx context.Context) (bool, error) {
	out, err := git(ctx, e.Repo, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return false, err
	}
	var match bool
	for _, field := range strings.Split(out, "\x00") {
		if strings.HasPrefix(field, "worktree ") {
			match = strings.TrimPrefix(field, "worktree ") == e.Path
		}
		if match && field == "branch refs/heads/"+e.Branch {
			return true, nil
		}
	}
	return false, nil
}

func (e Entry) Verify(ctx context.Context) error {
	info, err := os.Lstat(e.Path)
	if err != nil {
		return err
	}
	return e.verify(ctx, info)
}

func (e Entry) verify(ctx context.Context, info os.FileInfo) error {
	if ok, err := e.managed(ctx); err != nil {
		return err
	} else if !ok {
		return fmt.Errorf("worktree path or branch changed: %s (%s)", e.Path, e.Branch)
	}
	if !info.IsDir() {
		return fmt.Errorf("managed worktree is unavailable: %s", e.Path)
	}
	return nil
}

func (e Entry) Ensure(ctx context.Context) error {
	if info, err := os.Lstat(e.Path); err == nil {
		return e.verify(ctx, info)
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(e.Path), 0700); err != nil {
		return err
	}
	ref := "refs/heads/" + e.Branch
	if _, err := git(ctx, e.Repo, "show-ref", "--exists", ref); err == nil {
		_, err := git(ctx, e.Repo, "worktree", "add", e.Path, e.Branch)
		return err
	} else {
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 2 {
			return err
		}
	}
	_, err := git(ctx, e.Repo, "worktree", "add", "-b", e.Branch, e.Path, "HEAD")
	return err
}

func (e Entry) Remove(ctx context.Context) error {
	if err := e.Verify(ctx); err != nil {
		return err
	}
	_, err := git(ctx, e.Repo, "worktree", "remove", e.Path)
	return err
}
