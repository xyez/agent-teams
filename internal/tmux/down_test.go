package tmux

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestDownDistinguishesMissingSessionFromIPCFailure(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	script := `#!/bin/sh
[ "$1" = "-u" ] && shift
case "$3" in
display-message)
	if [ -n "$SESSION_ERROR" ]; then
		printf '%s\n' "$SESSION_ERROR" >&2
		exit 1
	fi
	printf '$0\t\n' ;;
*) exit 2 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "tmux"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	manager, err := New(filepath.Join(dir, "socket"), dir, dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	t.Setenv("SESSION_ERROR", "can't find session: =agt")
	if err := manager.Down(ctx, 0); err != nil {
		t.Fatalf("absent session: %v", err)
	}
	t.Setenv("SESSION_ERROR", "error connecting to socket (Permission denied)")
	if err := manager.Down(ctx, 0); err == nil || !strings.Contains(err.Error(), "Permission denied") {
		t.Fatalf("IPC error = %v", err)
	}
	t.Setenv("SESSION_ERROR", "")
	if err := manager.Down(ctx, 0); !errors.Is(err, ErrAmbiguous) {
		t.Fatalf("existing session without overview: %v", err)
	}
}

func TestDefaultTmuxPreservesUserWindowsAndPanes(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("TMUX_TMPDIR", dir)
	if err := os.WriteFile(filepath.Join(dir, ".tmux.conf"), []byte("set -g mouse on\n"), 0600); err != nil {
		t.Fatal(err)
	}
	manager, err := New("", dir, filepath.Join(dir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	run := func(args ...string) string {
		t.Helper()
		out, err := manager.run(ctx, args...)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(out)
	}
	t.Cleanup(func() { _, _ = manager.run(ctx, "kill-server") })
	run("new-session", "-d", "-s", session, "-n", "unowned", "sleep 60")
	if _, err := manager.Ensure(ctx, "role", "sleep", "60"); !errors.Is(err, ErrAmbiguous) {
		t.Fatalf("unowned session accepted: %v", err)
	}
	if err := manager.Down(ctx, 0); !errors.Is(err, ErrAmbiguous) {
		t.Fatalf("unowned session allowed shutdown: %v", err)
	}
	run("new-session", "-d", "-s", "personal", "sleep 60")
	run("kill-session", "-t", "=agt")
	top, err := manager.EnsureGeneration(ctx, "top", OverviewBinding(1), "sleep", "60")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = manager.EnsureGeneration(ctx, "role", GenerationBinding(1, 1, 1), "sleep", "60"); err != nil {
		t.Fatal(err)
	}
	if got := run("show-options", "-gv", "mouse"); got != "on" {
		t.Fatalf("user config not loaded: mouse=%q", got)
	}
	run("new-window", "-d", "-t", "=agt:", "-n", "my-window", "sleep 60")
	split := run("split-window", "-dP", "-F", "#{pane_id}", "-t", top.Pane, "sleep 60")
	if err := manager.Down(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if got := run("list-windows", "-t", "=agt", "-F", "#{window_name}"); !strings.Contains(got, "my-window") || strings.Contains(got, "role") {
		t.Fatalf("wrong windows after shutdown: %q", got)
	}
	if got := run("list-panes", "-s", "-t", "=agt", "-F", "#{pane_id}"); !slices.Contains(strings.Fields(got), split) || slices.Contains(strings.Fields(got), top.Pane) {
		t.Fatalf("wrong panes after shutdown: %q", got)
	}
	run("has-session", "-t", "=personal")
}

func TestWindowTitleDoesNotChangeRoleOwnership(t *testing.T) {
	dir := t.TempDir()
	manager, err := New(filepath.Join(dir, "sock"), dir, filepath.Join(dir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = manager.run(context.Background(), "kill-server") })
	ctx := context.Background()
	role := RoleTarget(1, 1)
	stage := role + "-g1"
	bound, err := manager.EnsureGenerationNamed(ctx, stage, GenerationBinding(1, 1, 1), "审查-g1", "sleep", "60")
	if err != nil || bound.Name != "审查-g1" {
		t.Fatalf("candidate title or binding: %+v, %v", bound, err)
	}
	personal, err := manager.run(ctx, "new-window", "-dP", "-F", "#{pane_id}", "-t", "=agt:", "-n", "审查", "sleep 60")
	if err != nil {
		t.Fatal(err)
	}
	promoted, err := manager.PromoteNamed(ctx, stage, role, "审查", bound)
	if err != nil || promoted.Pane != bound.Pane || promoted.Name != "审查" {
		t.Fatalf("promoted title or binding: %+v, %v", promoted, err)
	}
	found, err := manager.Lookup(ctx, role)
	if err != nil || found != promoted {
		t.Fatalf("lookup by ownership marker: %+v, %v", found, err)
	}
	if err := manager.Select(ctx, role); err != nil {
		t.Fatal(err)
	}
	active, err := manager.run(ctx, "display-message", "-p", "-t", "=agt:", "#{pane_id}")
	if err != nil || strings.TrimSpace(active) != bound.Pane || active == personal {
		t.Fatalf("selected unrelated window with the same title: %q, %v", active, err)
	}
	if _, err := manager.Lookup(ctx, stage); !errors.Is(err, ErrMissing) {
		t.Fatalf("staging ownership retained after promotion: %v", err)
	}
}
