package main

import (
	"fmt"
	"net/http"
	"os/exec"
	"strings"
	"testing"
)

func TestAGTAdoptsNativePaneWithoutRestart(t *testing.T) {
	f := newCLIFixture(t)
	upArgs := append(append([]string(nil), f.globalArgs[:len(f.globalArgs)-2]...), "up")
	if out, err := f.invoke("agt", "", nil, upArgs...); err != nil {
		t.Fatalf("initial agt up: %v: %s", err, out)
	}
	addRole := func(name string) int64 {
		t.Helper()
		return cliID(t, f.api(t, http.MethodPost, "/v1/workspaces/1/roles",
			strings.NewReader(fmt.Sprintf(`{"name":%q,"cli":"agy"}`, name))))
	}
	role := addRole("native")
	other := addRole("other")
	runTmux := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(f.ctx, "tmux", append([]string{"-S", f.tmux}, args...)...)
		cmd.Dir, cmd.Env = f.dir, f.env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("tmux %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	unmanaged := runTmux("new-session", "-d", "-P", "-F", "#{pane_id}", "-s", "wild", "exec sleep 120")
	pid := runTmux("display-message", "-p", "-t", unmanaged, "#{pane_pid}")
	original := runTmux("list-panes", "-t", "=wild:", "-F", "#{pane_id}")
	if got := f.cli(t, "adopt", "--pane", unmanaged, "--role", "native"); !strings.Contains(got, "generation 1") {
		t.Fatalf("adopt result: %s", got)
	}
	if got := runTmux("display-message", "-p", "-t", unmanaged, "#{pane_pid}"); got != pid {
		t.Fatalf("native pane restarted: PID %s became %s", pid, got)
	}
	if got := runTmux("list-panes", "-t", "=wild:", "-F", "#{pane_id}"); got != original {
		t.Fatalf("native pane disappeared from its original session: %s became %s", original, got)
	}
	requireCLIText(t, runTmux("list-panes", "-s", "-t", "=agt:", "-F", "#{window_name} #{pane_id}"), "native "+unmanaged)
	requireCLIText(t, f.get(t, fmt.Sprintf("/roles/%d/instances/current", role)), `"pane":"`+unmanaged+`"`)
	same := f.cli(t, "adopt", "--pane", unmanaged, "--role", fmt.Sprint(role))
	requireCLIText(t, same, "generation 1")
	for _, extra := range [][]string{{}, {"--confirm-stopped"}} {
		args := append(append(append([]string{}, f.globalArgs...), "retire", "--role", "native"), extra...)
		out, err := f.invoke("agt", "", nil, args...)
		if err == nil || !strings.Contains(out, "adopted") {
			t.Fatalf("adopted retire not refused: %v %s", err, out)
		}
		if got := runTmux("display-message", "-p", "-t", unmanaged, "#{pane_pid}"); got != pid {
			t.Fatal("retire changed adopted native process")
		}
	}
	conflict := append(append([]string{}, f.globalArgs...), "adopt", "--pane", unmanaged, "--role", fmt.Sprint(other))
	if out, err := f.invoke("agt", "", nil, conflict...); err == nil || !strings.Contains(out, "already managed") {
		t.Fatalf("adopting an owned pane: err=%v output=%s", err, out)
	}
	wild2 := runTmux("new-session", "-d", "-P", "-F", "#{pane_id}", "-s", "wild2", "exec sleep 120")
	f.cli(t, "send", "--to", fmt.Sprint(role), "--key", "adopted-inbox", "--body", "adopted native window can read its inbox")
	paneEnv := func(pane string) []string {
		return []string{"TMUX=" + f.tmux + ",0,0", "TMUX_PANE=" + pane,
			"AGT_HUB_SOCKET=", "AGT_WORKSPACE_ID=", "AGT_ROLE_ID=", "AGT_GENERATION="}
	}
	out, err := f.invoke("agt", "", paneEnv(unmanaged), "inbox")
	requireCLI(t, err)
	requireCLIText(t, out, "adopted native window can read its inbox")
	if out, err := f.invoke("agt", "", paneEnv(wild2), "inbox"); err == nil || !strings.Contains(out, "requires an AGT-bound pane") {
		t.Fatalf("unregistered native pane read an inbox: err=%v output=%s", err, out)
	}
	out, err = f.invoke("agt", "", paneEnv(unmanaged), "send", "--to", "1", "--key", "adopted-reply", "--body", "reply as native role")
	requireCLI(t, err)
	requireCLIText(t, out, "adopted-reply")
	requireCLIText(t, f.get(t, "/roles/1/inbox?generation=1"), fmt.Sprintf(`"sender_role_id":%d`, role))
	task := cliID(t, f.cli(t, "task", "create", "--role", fmt.Sprint(role), "--title", "native task", "--goal", "probe", "--acceptance", "claimed"))
	out, err = f.invoke("agt", "", paneEnv(unmanaged), "task", "claim", "--id", fmt.Sprint(task), "--version", "1")
	if err != nil {
		t.Fatalf("claim from adopted native pane: %v: %s", err, out)
	}
	requireCLIText(t, f.get(t, fmt.Sprintf("/tasks/%d", task)), `"State":"claimed"`)
	conflict = append(append([]string{}, f.globalArgs...), "adopt", "--pane", wild2, "--role", "native")
	if out, err := f.invoke("agt", "", nil, conflict...); err == nil || !strings.Contains(out, "still owns live pane") {
		t.Fatalf("replacing a live owner: err=%v output=%s", err, out)
	}
	f.cli(t, "down")
	if got := runTmux("display-message", "-p", "-t", unmanaged, "#{pane_pid}"); got != pid {
		t.Fatalf("down closed native pane PID %s: got %s", pid, got)
	}
	f.cli(t, "up")
	requireCLIText(t, f.get(t, fmt.Sprintf("/roles/%d/instances/current", role)), `"generation":1`)
	requireCLIText(t, runTmux("list-panes", "-s", "-t", "=agt:", "-F", "#{window_name} #{pane_id}"), "native "+unmanaged)
}
