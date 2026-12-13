package tmux

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRefreshOverviewRequiresExactOwnedLiveBinding(t *testing.T) {
	for _, tc := range []struct {
		name, role, generation, registered, sessionOwner string
		dead, duplicate, queryError                      bool
		wantRefresh, wantError                           bool
	}{
		{name: "live top", role: "top", generation: "workspace:1", registered: "%1", wantRefresh: true},
		{name: "missing top"},
		{name: "dead top", role: "top", generation: "workspace:1", registered: "%1", dead: true},
		{name: "wrong workspace", role: "top", generation: "workspace:2", registered: "%1", wantError: true},
		{name: "wrong registered pane", role: "top", generation: "workspace:1", registered: "%9", wantError: true},
		{name: "duplicate top", role: "top", generation: "workspace:1", registered: "%1", duplicate: true, wantError: true},
		{name: "role is not top", role: "w1-r1", generation: "1/1/1", registered: "%1"},
		{name: "foreign owner", role: "top", generation: "workspace:1", registered: "%1", sessionOwner: "/foreign/db", wantError: true},
		{name: "query failure", queryError: true, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			owner := filepath.Join(dir, "db")
			sessionOwner := owner
			if tc.sessionOwner != "" {
				sessionOwner = tc.sessionOwner
			}
			dead := "0"
			if tc.dead {
				dead = "1"
			}
			rows := ""
			if tc.role != "" {
				rows = fmt.Sprintf("team\ttop\t@1\t%%1\t%s\t101\t%s\t%s\t%s\t%s\t\t900\n", dead, tc.role, tc.generation, sessionOwner, tc.registered)
			}
			if tc.duplicate {
				rows += rows
			}
			log := filepath.Join(dir, "calls")
			list := "printf '%s' '" + rows + "'"
			if tc.queryError {
				list = "echo 'Permission denied' >&2; exit 1"
			}
			script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$*\" >> '%s'\n[ \"$1\" = -u ] && shift\ncase \"$1\" in\nlist-panes) %s ;;\ndisplay-message) printf '$0\\t%%s\\n' '%s' ;;\nesac\n", log, list, sessionOwner)
			if err := os.WriteFile(filepath.Join(dir, "tmux"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir)
			manager, err := New("", dir, owner, "team")
			if err != nil {
				t.Fatal(err)
			}
			refreshed, err := manager.RefreshOverview(context.Background(), 1, "/new agt", "--workspace", "1", "top")
			if refreshed != tc.wantRefresh || (err != nil) != tc.wantError {
				t.Fatalf("refreshed=%v err=%v", refreshed, err)
			}
			raw, readErr := os.ReadFile(log)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if got := strings.Contains(string(raw), "respawn-pane"); got != tc.wantRefresh {
				t.Fatalf("unsafe respawn: %s", raw)
			}
			if tc.wantRefresh && (!strings.Contains(string(raw), "respawn-pane -k -t %1") || !strings.Contains(string(raw), "'/new agt' '--workspace' '1' 'top'")) {
				t.Fatalf("wrong pane/command: %s", raw)
			}
		})
	}
}

func TestRefreshOverviewRespawnsOnlyTopInPlace(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	manager, err := New(filepath.Join(dir, "sock"), dir, filepath.Join(dir, "db"), "team")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = manager.run(ctx, "kill-server") })
	top, err := manager.EnsureGeneration(ctx, "top", OverviewBinding(1), "sleep", "120")
	if err != nil {
		t.Fatal(err)
	}
	role, err := manager.EnsureGeneration(ctx, RoleTarget(1, 1), GenerationBinding(1, 1, 1), "sleep", "120")
	if err != nil {
		t.Fatal(err)
	}
	user, err := manager.run(ctx, "new-window", "-dP", "-F", "#{pane_id} #{pane_pid}", "-t", "=team:", "-n", "user", "sleep 120")
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := New(filepath.Join(dir, "sock"), dir, filepath.Join(dir, "foreign-db"), "team")
	if err != nil {
		t.Fatal(err)
	}
	if refreshed, err := foreign.RefreshOverview(ctx, 1, "sleep", "120"); refreshed || !errors.Is(err, ErrAmbiguous) {
		t.Fatalf("foreign owner refreshed=%v err=%v", refreshed, err)
	}
	if refreshed, err := manager.RefreshOverview(ctx, 2, "sleep", "120"); refreshed || !errors.Is(err, ErrAmbiguous) {
		t.Fatalf("foreign workspace refreshed=%v err=%v", refreshed, err)
	}
	refreshed, err := manager.RefreshOverview(ctx, 1, "sleep", "120")
	if err != nil || !refreshed {
		t.Fatalf("refresh %v %v", refreshed, err)
	}
	next, err := manager.Lookup(ctx, "top")
	if err != nil {
		t.Fatal(err)
	}
	if next.Pane != top.Pane || next.Window != top.Window || next.PID == top.PID {
		t.Fatalf("top was not replaced in place: %+v -> %+v", top, next)
	}
	if current, err := manager.Lookup(ctx, RoleTarget(1, 1)); err != nil || current != role {
		t.Fatalf("role changed %+v %v", current, err)
	}
	if current, err := manager.run(ctx, "display-message", "-p", "-t", strings.Fields(user)[0], "#{pane_id} #{pane_pid}"); err != nil || current != user {
		t.Fatalf("user pane changed %q -> %q (%v)", user, current, err)
	}
	if err := manager.Down(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if refreshed, err := manager.RefreshOverview(ctx, 1, "sleep", "120"); refreshed || err != nil {
		t.Fatalf("missing top created: %v %v", refreshed, err)
	}
}
