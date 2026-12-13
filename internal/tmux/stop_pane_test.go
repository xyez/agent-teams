package tmux

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestParseWindowsRegisteredSplitEvidence(t *testing.T) {
	m := &Manager{session: "agt", owner: "db"}
	line := func(window, pane, registered, role, generation string) string {
		return fmt.Sprintf("agt\tworker\t%s\t%s\t0\t100\t%s\t%s\tdb\t%s\t\t900", window, pane, role, generation, registered)
	}
	own := line("@1", "%1", "%1", "w1-r1", "1/1/1")
	split := line("@1", "%2", "%1", "w1-r1", "1/1/1")
	for _, lines := range []string{own + "\n" + split, split + "\n" + own} {
		if got := m.parseWindows(lines)["w1-r1"]; got.Pane != "%1" {
			t.Fatalf("registered pane lost: %+v", got)
		}
	}
	for _, other := range []string{
		line("@1", "%2", "%9", "w1-r1", "1/1/1"),
		line("@1", "%2", "%1", "w1-r1", "1/1/2"),
		line("@2", "%2", "%2", "w1-r1", "1/1/1"),
	} {
		if got := m.parseWindows(own + "\n" + other)["w1-r1"]; got.Window != "" {
			t.Fatalf("ambiguous marker accepted: %+v", got)
		}
	}
	if got := m.parseWindows(split)["w1-r1"]; got.Window != "" {
		t.Fatalf("missing registered pane accepted: %+v", got)
	}
}

func TestStopPanePreservesUserSplitAndAllowsRespawn(t *testing.T) {
	root := os.Getenv("AGT_TMUX_TEST_ROOT")
	if root == "" {
		t.Fatal("set isolated AGT_TMUX_TEST_ROOT")
	}
	dir, err := os.MkdirTemp(root, "stop-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	m, err := New(filepath.Join(dir, "s"), dir, dir)
	if err != nil {
		t.Fatal(err)
	}
	m.configFile = "/dev/null"
	ctx := context.Background()
	t.Cleanup(func() { m.run(ctx, "kill-server") })
	pane, err := m.EnsureGenerationNamed(ctx, "w1-r1", "1/1/1", "worker", "sleep", "120")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := m.run(ctx, "split-window", "-d", "-P", "-F", "#{pane_id}", "-t", pane.Pane, "sleep 120")
	if err != nil {
		t.Fatal(err)
	}
	user := strings.TrimSpace(raw)
	before, err := m.run(ctx, "display-message", "-p", "-t", user, "#{pane_pid}")
	if err != nil {
		t.Fatal(err)
	}
	otherServer := pane
	otherServer.ServerPID = "another-server"
	if err := m.StopPane(ctx, "w1-r1", otherServer); !errors.Is(err, ErrAmbiguous) {
		t.Fatalf("normal stop ignored server identity: %v", err)
	}
	wrong := pane
	wrong.Generation = "1/1/2"
	if err := m.StopPane(ctx, "w1-r1", wrong); !errors.Is(err, ErrAmbiguous) {
		t.Fatalf("wrong binding accepted: %v", err)
	}
	if err := m.StopPane(ctx, "w1-r1", pane); err != nil {
		t.Fatal(err)
	}
	after, err := m.run(ctx, "display-message", "-p", "-t", user, "#{pane_pid}")
	if err != nil || after != before {
		t.Fatalf("user split changed: %q %q %v", before, after, err)
	}
	if _, err := m.Lookup(ctx, "w1-r1"); !errors.Is(err, ErrMissing) {
		t.Fatalf("markers remain: %v", err)
	}
	// A user window with the internal target name remains a safety conflict.
	if _, err := m.run(ctx, "rename-window", "-t", pane.Window, "w1-r1"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.EnsureGeneration(ctx, "w1-r1", "1/1/2", "sleep", "120"); !errors.Is(err, ErrAmbiguous) {
		t.Fatalf("user named target accepted: %v", err)
	}
	after, err = m.run(ctx, "display-message", "-p", "-t", user, "#{pane_pid} #{@agt_role} #{@agt_pane} #{@agt_binding}")
	if err != nil || strings.TrimSpace(after) != strings.TrimSpace(before) {
		t.Fatalf("user target changed: %q %v", after, err)
	}
	if _, err := m.run(ctx, "rename-window", "-t", pane.Window, "worker"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.EnsureGenerationNamed(ctx, "w1-r1", "1/1/2", "worker", "sleep", "120"); err != nil {
		t.Fatal(err)
	}
}

func TestStopPaneMissingMarkerRequiresActualStoppedPane(t *testing.T) {
	root := os.Getenv("AGT_TMUX_TEST_ROOT")
	if root == "" {
		t.Fatal("set isolated AGT_TMUX_TEST_ROOT")
	}
	dir, err := os.MkdirTemp(root, "missing-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	ctx := context.Background()
	m, err := New(filepath.Join(dir, "s"), dir, dir)
	if err != nil {
		t.Fatal(err)
	}
	m.configFile = "/dev/null"
	t.Cleanup(func() { m.run(ctx, "kill-server") })
	pane, err := m.EnsureGenerationNamed(ctx, "w1-r1", "1/1/1", "worker", "sleep", "120")
	if err != nil {
		t.Fatal(err)
	}
	if pane.ServerPID == "" || pane.PID == "" {
		t.Fatalf("snapshot omitted fresh identity: %+v", pane)
	}
	if _, err := m.run(ctx, "set-option", "-wu", "-t", pane.Window, "@agt_role"); err != nil {
		t.Fatal(err)
	}
	if err := m.StopPane(ctx, "w1-r1", pane); !errors.Is(err, ErrAmbiguous) {
		t.Fatalf("live unbound pane must not count as stopped: %v", err)
	}
	unknown := pane
	unknown.ServerPID = ""
	if err := m.StopPane(ctx, "w1-r1", unknown); !errors.Is(err, ErrAmbiguous) {
		t.Fatalf("missing fresh identity was accepted: %v", err)
	}
	observed, err := m.InspectPane(ctx, pane.Pane)
	if err != nil || observed.Dead || observed.PID != pane.PID {
		t.Fatalf("live pane changed: %+v %v", observed, err)
	}
	if _, err := m.run(ctx, "respawn-pane", "-k", "-t", pane.Pane, "exec sleep 120"); err != nil {
		t.Fatal(err)
	}
	changed, err := m.InspectPane(ctx, pane.Pane)
	if err != nil || changed.Dead || changed.PID == pane.PID {
		t.Fatalf("fixture did not replace live PID: %+v %v", changed, err)
	}
	if err := m.StopPane(ctx, "w1-r1", pane); err != nil {
		t.Fatalf("old pane PID should not block a replacement process: %v", err)
	}
	observed, err = m.InspectPane(ctx, pane.Pane)
	if err != nil || observed.Dead || observed.PID != changed.PID {
		t.Fatalf("replacement process was stopped: %+v %v", observed, err)
	}
	// Dead and missing are observable idempotent boundaries, not guessed from markers.
	if _, err := m.run(ctx, "respawn-pane", "-k", "-t", pane.Pane, "exit 0"); err != nil {
		t.Fatal(err)
	}
	for {
		observed, err = m.InspectPane(ctx, pane.Pane)
		if err != nil {
			t.Fatal(err)
		}
		if observed.Dead {
			break
		}
		select {
		case <-time.After(10 * time.Millisecond):
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	if err := m.StopPane(ctx, "w1-r1", pane); err != nil {
		t.Fatalf("dead pane: %v", err)
	}
	if _, err := m.run(ctx, "kill-pane", "-t", pane.Pane); err != nil {
		t.Fatal(err)
	}
	if err := m.StopPane(ctx, "w1-r1", pane); err != nil {
		t.Fatalf("missing pane: %v", err)
	}
}

func TestStopPaneServerRestartKeepsReusedUserPane(t *testing.T) {
	root := os.Getenv("AGT_TMUX_TEST_ROOT")
	dir, err := os.MkdirTemp(root, "reuse-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	ctx := context.Background()
	m, err := New(filepath.Join(dir, "s"), dir, dir)
	if err != nil {
		t.Fatal(err)
	}
	m.configFile = "/dev/null"
	t.Cleanup(func() { m.run(ctx, "kill-server") })
	before, err := m.EnsureGenerationNamed(ctx, "w1-r1", "1/1/1", "worker", "sleep", "120")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.run(ctx, "kill-server"); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(3 * time.Second)
	for {
		conn, err := net.Dial("unix", filepath.Join(dir, "s"))
		if errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, os.ErrNotExist) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		conn.Close()
		select {
		case <-deadline:
			t.Fatal("old tmux listener did not close")
		case <-time.After(10 * time.Millisecond):
		}
	}
	raw, err := m.run(ctx, "new-session", "-dP", "-F", "#{pane_id}", "-s", "personal", "exec sleep 120")
	if err != nil {
		t.Fatal(err)
	}
	user := strings.TrimSpace(raw)
	if user != before.Pane {
		t.Fatalf("fixture did not reuse pane: %s %s", user, before.Pane)
	}
	observed, err := m.InspectPane(ctx, user)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.StopPane(ctx, "w1-r1", before); err != nil {
		t.Fatalf("old server identity blocked new user: %v", err)
	}
	after, err := m.InspectPane(ctx, user)
	if err != nil || after.Dead || after.ServerPID != observed.ServerPID || after.PID != observed.PID {
		t.Fatalf("new user changed: %+v %v", after, err)
	}
}

func TestClearDanglingBinding(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	m, err := New(filepath.Join(dir, "s"), dir, dir)
	if err != nil {
		t.Fatal(err)
	}
	m.configFile = "/dev/null"
	ctx := context.Background()
	t.Cleanup(func() { m.run(ctx, "kill-server") })
	old, err := m.EnsureGenerationNamed(ctx, "w1-r1", "1/1/1", "worker", "sleep", "120")
	if err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) string {
		t.Helper()
		out, err := m.run(ctx, args...)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(out)
	}
	user := run("split-window", "-d", "-t", old.Pane, "-P", "-F", "#{pane_id}", "sleep 120")
	run("break-pane", "-d", "-s", old.Pane)
	if err := m.ClearDanglingBinding(ctx, "w1-r1", old.Generation, old.Pane); !errors.Is(err, ErrAmbiguous) {
		t.Fatalf("live pane: %v", err)
	}
	run("kill-pane", "-t", old.Pane)
	if _, err := m.Lookup(ctx, "w1-r1"); !errors.Is(err, ErrAmbiguous) {
		t.Fatalf("expected stale marker: %v", err)
	}
	if err := m.ClearDanglingBinding(ctx, "w1-r1", "1/1/2", old.Pane); !errors.Is(err, ErrAmbiguous) {
		t.Fatalf("wrong generation: %v", err)
	}
	if err := m.ClearDanglingBinding(ctx, "w1-r1", old.Generation, old.Pane); err != nil {
		t.Fatal(err)
	}
	if got := run("display-message", "-p", "-t", user, "#{pane_id} #{@agt_role} #{@agt_pane} #{@agt_binding}"); got != user {
		t.Fatal(got)
	}
	if _, err := m.EnsureGenerationNamed(ctx, "w1-r1", "1/1/2", "worker", "sleep", "120"); err != nil {
		t.Fatal(err)
	}
}

func TestSwapStagePreservesSplit(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	m, err := New(filepath.Join(dir, "s"), dir, dir)
	if err != nil {
		t.Fatal(err)
	}
	m.configFile = "/dev/null"
	ctx := context.Background()
	t.Cleanup(func() { m.run(ctx, "kill-server") })
	run := func(args ...string) string {
		t.Helper()
		out, err := m.run(ctx, args...)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(out)
	}
	old, err := m.EnsureGenerationNamed(ctx, "w1-r1", "1/1/1", "worker", "sleep", "120")
	if err != nil {
		t.Fatal(err)
	}
	index := run("display-message", "-p", "-t", old.Pane, "#{window_index}")
	user := run("split-window", "-d", "-P", "-F", "#{pane_id}", "-t", old.Pane, "sleep 120")
	pid := run("display-message", "-p", "-t", user, "#{pane_pid}")
	stage, err := m.EnsureGeneration(ctx, "w1-r1-g2", "1/1/2", "sleep", "120")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.SwapStage(ctx, "w1-r1", "w1-r1-g2", old, stage); err != nil {
		t.Fatal(err)
	}
	if got := run("display-message", "-p", "-t", stage.Pane, "#{window_index}"); got != index {
		t.Fatalf("window %s -> %s", index, got)
	}
	if got := run("list-panes", "-t", old.Window, "-F", "#{pane_id} #{pane_pid} #{@agt_role}"); got != user+" "+pid {
		t.Fatalf("unexpected old panes: %q", got)
	}
}
