package tmux

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func TestAdoptForeignPanePreservesProcessAndSiblings(t *testing.T) {
	dir := t.TempDir()
	m, err := New(filepath.Join(dir, "sock"), dir, filepath.Join(dir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	m.configFile = "/dev/null"
	ctx := context.Background()
	t.Cleanup(func() { _, _ = m.run(ctx, "kill-server") })
	run := func(args ...string) string {
		t.Helper()
		out, err := m.run(ctx, args...)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(out)
	}
	if _, err := m.EnsureGeneration(ctx, "top", OverviewBinding(1), "sleep", "60"); err != nil {
		t.Fatal(err)
	}
	pane := run("new-session", "-dP", "-F", "#{pane_id}", "-s", "personal", "-n", "original", "sleep 60")
	sibling := run("split-window", "-dP", "-F", "#{pane_id}", "-t", pane, "sleep 60")
	run("select-pane", "-t", sibling)
	before, err := m.InspectPane(ctx, pane)
	if err != nil || before.Managed || before.ServerPID == "" || before.PID == "" || before.CWD == "" || before.Command == "" {
		t.Fatalf("inspect wild pane: %+v, %v", before, err)
	}
	role, generation := RoleTarget(1, 1), GenerationBinding(1, 1, 2)
	hub := filepath.Join(dir, "hub.sock")
	adopted, err := m.Adopt(ctx, pane, role, generation, "worker", hub)
	if err != nil || adopted.PID != before.PID || !adopted.Adopted || adopted.Pane != pane || adopted.Name != "worker" {
		t.Fatalf("adopt bound pane: %+v, %v", adopted, err)
	}
	if got := run("display-message", "-p", "-t", pane, "#{@agt_hub_socket}"); got != hub {
		t.Fatalf("adopted socket = %q", got)
	}
	if got := run("display-message", "-p", "-t", sibling, "#{@agt_hub_socket}"); got != "" {
		t.Fatalf("sibling inherited adoption socket %q", got)
	}
	if _, err := m.Adopt(ctx, sibling, RoleTarget(1, 2), GenerationBinding(1, 2, 1), "other", hub); !errors.Is(err, ErrAmbiguous) {
		t.Fatalf("second adoption in same window should conflict: %v", err)
	}
	if err := m.Select(ctx, role); err != nil {
		t.Fatal(err)
	}
	if got := run("display-message", "-p", "-t", "=agt:", "#{pane_id}"); got != pane {
		t.Fatalf("selected wrong pane %s", got)
	}
	if err := m.Unadopt(ctx, role, adopted); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Lookup(ctx, role); !errors.Is(err, ErrMissing) {
		t.Fatalf("stale adopted binding: %v", err)
	}
	if again, err := m.InspectPane(ctx, pane); err != nil || again.PID != before.PID || again.Managed {
		t.Fatalf("after rollback: %+v, %v", again, err)
	}
	if got := run("display-message", "-p", "-t", pane, "#{window_name}"); got != "original" {
		t.Fatalf("original window title changed: %q", got)
	}
	if _, err := m.Adopt(ctx, pane, role, generation, "worker", hub); err != nil {
		t.Fatal(err)
	}
	if err := m.Down(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if after, err := m.InspectPane(ctx, pane); err != nil || after.Dead || after.PID != before.PID || after.Managed {
		t.Fatalf("adopted native process changed on AGT down: %+v, %v", after, err)
	}
	if after, err := m.InspectPane(ctx, sibling); err != nil || after.Dead || after.Managed {
		t.Fatalf("user sibling changed on AGT down: %+v, %v", after, err)
	}
	if _, err := m.EnsureGeneration(ctx, "top", OverviewBinding(1), "sleep", "60"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Adopt(ctx, pane, role, generation, "worker", hub); err != nil {
		t.Fatal(err)
	}
	run("kill-pane", "-t", pane)
	if err := m.Down(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if after, err := m.InspectPane(ctx, sibling); err != nil || after.Dead || after.Managed {
		t.Fatalf("orphaned adoption left markers on sibling: %+v, %v", after, err)
	}
}

func TestAdoptedCodexComposerAndReminder(t *testing.T) {
	divider := strings.Repeat("─", 80)
	rows := []string{
		"",
		divider,
		"\x1b[1m›\x1b[0m \x1b[2mAsk Codex to do anything\x1b[0m",
		divider,
		"  GPT-6.1-Sol medium · /workspace",
		"  ← for agents · \x1b[1m?\x1b[0m for shortcuts",
	}
	idle := screen{x: 2, y: 2, width: 80, raw: strings.Join(rows, "\n")}
	if got := adoptedIdleEvidence(idle, "codex"); got == "" {
		t.Fatal("known native empty Codex composer rejected")
	}
	for _, tc := range []struct {
		name string
		row  int
		text string
	}{
		{"user draft", 2, "› a draft"},
		{"undimmed lookalike draft", 2, "› Ask Codex to do anything"},
		{"in-progress turn", 0, "• Working (esc to interrupt)"},
		{"native prompt", 5, "Press Enter to approve"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := append([]string(nil), rows...)
			changed[tc.row] = tc.text
			screen := idle
			screen.raw = strings.Join(changed, "\n")
			if got := adoptedIdleEvidence(screen, "codex"); got != "" {
				t.Fatal("accepted a non-idle native composer")
			}
		})
	}
	pasted := idle
	rows[2] = "› " + adoptedReminder
	pasted.raw = strings.Join(rows, "\n")
	pasted.x = 2 + len(adoptedReminder)
	if complete, _ := fixedDraft(pasted, "codex", adoptedReminder); !complete {
		t.Fatal("could not verify the exact adopted-session hint")
	}
	if complete, _ := fixedDraft(pasted, "codex", reminder); complete {
		t.Fatal("verified the adopted-session hint against the managed text")
	}
}
