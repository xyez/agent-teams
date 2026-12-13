package main

import (
	"agent-teams/internal/doctor"
	"agent-teams/internal/hub"
	"agent-teams/internal/tmux"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestWorkspaceRoleMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "workspace.json")
	for _, mode := range []string{"", "persistent", "on_demand"} {
		raw, _ := json.Marshal(map[string]any{"key": "modes", "root_path": t.TempDir(), "roles": []any{map[string]string{"name": "worker", "cli": "claude", "mode": mode}}})
		requireCLI(t, os.WriteFile(path, raw, 0600))
		_, err := readWorkspaceConfig(path)
		requireCLI(t, err)
	}
	requireCLI(t, os.WriteFile(path, []byte(`{"key":"modes","root_path":"/tmp","roles":[{"name":"worker","cli":"claude","mode":"invalid"}]}`), 0600))
	if _, err := readWorkspaceConfig(path); err == nil {
		t.Fatal("invalid mode accepted")
	}
}

func TestOnDemandUpStandby(t *testing.T) {
	f := newCLIFixture(t)
	writeTestRole(t, f.dir, "claude", nil, nil)
	path := filepath.Join(f.dir, "workspace.json")
	raw, err := os.ReadFile(path)
	requireCLI(t, err)
	raw = []byte(strings.Replace(string(raw), `"name":"worker"`, `"name":"worker","mode":"on_demand"`, 1))
	requireCLI(t, os.WriteFile(path, raw, 0600))
	out, err := f.invoke("agt", "", nil, append(append([]string{}, f.globalArgs[:len(f.globalArgs)-2]...), "up")...)
	requireCLI(t, err)
	if !strings.Contains(out, "ready") {
		t.Fatal(out)
	}
	if top := f.cli(t, "top", "--once"); !strings.Contains(top, "待命") {
		t.Fatal(top)
	}
	f.cli(t, "doctor")
	// Isolated git worktree and policy are created only when explicitly spawned.
	root := filepath.Join(f.dir, "work")
	git := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(f.ctx, "git", append([]string{"-C", root}, args...)...)
		if raw, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git: %v %s", err, raw)
		}
	}
	git("init", "-b", "main")
	git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--allow-empty", "-m", "fixture")
	config, err := readWorkspaceConfig(path)
	requireCLI(t, err)
	config.Roles[0].WorktreeRepo = "."
	config.PolicyFiles = []string{"RULES.md"}
	requireCLI(t, os.WriteFile(filepath.Join(root, "RULES.md"), []byte("fixture policy"), 0600))
	save := func(mode string) {
		t.Helper()
		config.Roles[0].Mode = mode
		raw, err := json.Marshal(config)
		requireCLI(t, err)
		requireCLI(t, os.WriteFile(path, raw, 0600))
	}
	save("on_demand")
	f.cli(t, "up")
	f.cli(t, "spawn", "--role", "worker")
	var first hub.CurrentInstance
	requireCLI(t, json.Unmarshal([]byte(f.get(t, "/roles/1/instances/current")), &first))
	if first.Generation != 1 || first.Launch.Worktree == nil || first.Launch.Policy == nil {
		t.Fatalf("spawn launch: %+v", first)
	}
	f.cli(t, "spawn", "--role", "1")
	same := f.panes(t)
	save("persistent")
	f.cli(t, "up")
	if f.panes(t) != same {
		t.Fatal("mode metadata recycled live role")
	}
	save("on_demand")
	f.cli(t, "up")
	runTmux := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(f.ctx, "tmux", append([]string{"-S", f.tmux}, args...)...)
		cmd.Env = f.env
		cmd.Dir = f.dir
		raw, err := cmd.CombinedOutput()
		requireCLI(t, err)
		return strings.TrimSpace(string(raw))
	}
	user := runTmux("split-window", "-d", "-P", "-F", "#{pane_id}", "-t", first.Pane, "exec sleep 120")
	userPID := runTmux("display-message", "-p", "-t", user, "#{pane_pid}")
	task := cliID(t, f.cli(t, "task", "create", "--role", "1", "--title", "retained task", "--goal", "retain task", "--acceptance", "retained"))
	message := cliID(t, f.cli(t, "send", "--to", "1", "--key", "retire-message", "--body", "retained notification"))
	f.mcp(t, 1, "inbox_ack", map[string][]int64{"ids": {message}}, false)
	expectFailure := func(args ...string) string {
		t.Helper()
		out, err := f.invoke("agt", "", nil, append(append([]string{}, f.globalArgs...), args...)...)
		if err == nil {
			t.Fatalf("expected failure: %v %s", args, out)
		}
		return out
	}
	f.api(t, http.MethodPost, "/v1/workspaces/1/roles/1/instances/status", strings.NewReader(`{"generation":1,"status":"busy"}`))
	requireCLIText(t, expectFailure("retire", "--role", "worker"), "409")
	f.api(t, http.MethodPost, "/v1/workspaces/1/roles/1/instances/status", strings.NewReader(`{"generation":1,"status":"idle"}`))
	// Never silently complete a partially promoted previous-generation target.
	runTmux("set-option", "-w", "-t", first.Pane, "@agt_binding", "1/1/0")
	requireCLIText(t, expectFailure("retire", "--role", "1", "--confirm-stopped"), "promotion is unfinished")
	runTmux("set-option", "-w", "-t", first.Pane, "@agt_binding", "1/1/1")
	// A candidate is never killed, including under explicit confirmation.
	manager, err := (&app{tmuxSocket: f.tmux, db: filepath.Join(f.dir, "db")}).tmux(hub.Workspace{ID: 1, Root: root})
	requireCLI(t, err)
	candidate, err := manager.EnsureGeneration(f.ctx, stageWindow(1, 1, 2), "1/1/2", "sleep", "120")
	requireCLI(t, err)
	requireCLIText(t, expectFailure("retire", "--role", "1", "--confirm-stopped"), "candidate")
	if runTmux("display-message", "-p", "-t", candidate.Pane, "#{pane_pid}") != candidate.PID {
		t.Fatal("candidate was killed")
	}
	requireCLI(t, manager.StopPane(f.ctx, stageWindow(1, 1, 2), candidate))
	f.api(t, http.MethodPost, "/v1/workspaces/1/prompts", strings.NewReader(`{"role_id":1,"generation":1,"native_scope":"turn","native_id":"approval","kind":"command_confirmation"}`))
	requireCLIText(t, expectFailure("retire", "--role", "1"), "409")
	f.cli(t, "retire", "--role", "worker", "--confirm-stopped")
	if runTmux("display-message", "-p", "-t", user, "#{pane_pid}") != userPID {
		t.Fatal("user split was stopped")
	}
	requireCLIText(t, f.get(t, "/roles/1/instances/current"), `"status":"offline"`)
	requireCLIText(t, f.get(t, "/events?limit=100"), `"type":"prompt.stale"`)
	requireCLIText(t, f.get(t, fmt.Sprintf("/tasks/%d", task)), `"State":"open"`)
	requireCLIText(t, f.get(t, "/messages"), `"state":"pulled"`)
	f.cli(t, "up")
	requireCLIText(t, f.get(t, "/roles/1"), `"current_generation":1`)
	requireCLIText(t, f.cli(t, "top", "--once"), "待命")
	f.cli(t, "doctor")
	f.cli(t, "spawn", "--role", "1")
	var next hub.CurrentInstance
	requireCLI(t, json.Unmarshal([]byte(f.get(t, "/roles/1/instances/current")), &next))
	if next.Generation != 2 || next.Launch.CWD != first.Launch.CWD || next.Launch.Worktree.Branch != first.Launch.Worktree.Branch {
		t.Fatalf("worktree not reused: %+v", next)
	}
	if err := next.Launch.Worktree.Verify(f.ctx); err != nil {
		t.Fatal(err)
	}
	f.mcp(t, 1, "task_claim", map[string]int64{"task_id": task, "contract_version": 1}, true)
	// Persistent roles are also explicitly retireable and up starts a new generation.
	save("persistent")
	f.cli(t, "up")
	body, _ := json.Marshal(map[string]any{"generation": 2, "pane": next.Pane})
	f.api(t, http.MethodPost, "/v1/workspaces/1/roles/1/instances/retire", bytes.NewReader(body))
	requireCLIText(t, expectFailure("spawn", "--role", "1"), "unfinished")
	requireCLIText(t, expectFailure("up"), "unfinished")
	// Simulate SessionEnd plus a failed/missing final HTTP call, then retry CLI.
	f.api(t, http.MethodPost, "/v1/workspaces/1/roles/1/instances/status", strings.NewReader(`{"generation":2,"status":"offline"}`))
	latePrompt := cliID(t, f.api(t, http.MethodPost, "/v1/workspaces/1/prompts", strings.NewReader(`{"role_id":1,"generation":2,"native_scope":"late","native_id":"retry","kind":"command_confirmation"}`)))
	stopped, err := manager.Lookup(f.ctx, tmux.RoleTarget(1, 1))
	requireCLI(t, err)
	requireCLI(t, manager.StopPane(f.ctx, tmux.RoleTarget(1, 1), stopped))
	f.cli(t, "retire", "--role", "1")
	f.cli(t, "retire", "--role", "1")
	var retiredEvents []struct {
		Type       string `json:"type"`
		Generation int64  `json:"generation"`
		EntityID   int64  `json:"entity_id"`
	}
	requireCLI(t, json.Unmarshal([]byte(f.get(t, "/events?limit=100")), &retiredEvents))
	finished, stale := 0, false
	for _, event := range retiredEvents {
		if event.Type == "instance.retired" && event.Generation == 2 {
			finished++
		}
		if event.Type == "prompt.stale" && event.EntityID == latePrompt {
			stale = true
		}
	}
	if finished != 1 || !stale {
		t.Fatalf("retire retry did not finish atomically: finished=%d stale=%v", finished, stale)
	}
	f.cli(t, "up")
	requireCLIText(t, f.get(t, "/roles/1"), `"current_generation":3`)
	// Offline metadata must not hide an actually live owner, even in on_demand mode.
	save("on_demand")
	f.cli(t, "up")
	// This subscenario needs a stable live pane independent of run-role's
	// activation/readRecovery tail, which may exit after artificial offline.
	var third hub.CurrentInstance
	requireCLI(t, json.Unmarshal([]byte(f.get(t, "/roles/1/instances/current")), &third))
	runTmux("respawn-pane", "-k", "-t", third.Pane, "exec sleep 120")
	controlled := runTmux("display-message", "-p", "-t", third.Pane, "#{pane_pid} #{pane_dead}")
	if fields := strings.Fields(controlled); len(fields) != 2 || fields[1] != "0" {
		t.Fatalf("controlled fixture is not live: %q", controlled)
	}
	f.api(t, http.MethodPost, "/v1/workspaces/1/roles/1/instances/status", strings.NewReader(`{"generation":3,"status":"offline"}`))
	if out := f.cli(t, "top", "--once"); strings.Contains(out, "待命") {
		t.Fatal("live offline owner hidden as standby")
	}
	requireCLIText(t, expectFailure("doctor"), "offline instance still has a live native pane")
	if observed := runTmux("display-message", "-p", "-t", third.Pane, "#{pane_pid} #{pane_dead}"); observed != controlled {
		t.Fatalf("controlled live pane changed across top/doctor: %q -> %q", controlled, observed)
	}
	// Already-offline dead owned panes still need exact cleanup, otherwise a
	// later promotion could remove the user split together with its old window.
	retained := runTmux("split-window", "-d", "-P", "-F", "#{pane_id}", "-t", third.Pane, "exec sleep 120")
	retainedPID := runTmux("display-message", "-p", "-t", retained, "#{pane_pid}")
	runTmux("respawn-pane", "-k", "-t", third.Pane, "exit 0")
	for runTmux("display-message", "-p", "-t", third.Pane, "#{pane_dead}") != "1" {
		select {
		case <-f.ctx.Done():
			t.Fatal("fixture pane did not exit")
		case <-time.After(10 * time.Millisecond):
		}
	}
	f.cli(t, "retire", "--role", "1")
	requireCLI(t, json.Unmarshal([]byte(f.get(t, "/events?limit=100")), &retiredEvents))
	for _, event := range retiredEvents {
		if event.Type == "instance.retired" && event.Generation == 3 {
			t.Fatal("natural offline cleanup invented a retirement audit")
		}
	}
	f.cli(t, "spawn", "--role", "1")
	if runTmux("display-message", "-p", "-t", retained, "#{pane_pid}") != retainedPID {
		t.Fatal("offline cleanup/spawn killed user split")
	}
	f.cli(t, "retire", "--role", "1")
	// A numeric selector resolves an actual ID before a different role's numeric name.
	for _, name := range []string{"3", "actual"} {
		body, _ := json.Marshal(map[string]any{"name": name, "cli": "claude", "policy": map[string]any{"name": name, "cli": "claude", "mode": "on_demand", "program": filepath.Join(f.dir, "bin", "claude")}})
		f.api(t, http.MethodPost, "/v1/workspaces/1/roles", strings.NewReader(string(body)))
	}
	f.cli(t, "spawn", "--role", "3")
	requireCLIText(t, f.get(t, "/roles/2"), `"current_generation":0`)
	requireCLIText(t, f.get(t, "/roles/3"), `"current_generation":1`)
	f.cli(t, "retire", "--role", "3")
}

func TestOnDemandCandidateControllerWithoutPaneIsNotStandbyOrDiscarded(t *testing.T) {
	dir, err := os.MkdirTemp(os.TempDir(), "agt-ctl-")
	requireCLI(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	a := app{db: filepath.Join(dir, "db"), socket: filepath.Join(dir, "hub"), out: io.Discard}
	var downs atomic.Int32
	listener, err := net.Listen("unix", a.codexSocket(1, 1, 1))
	requireCLI(t, err)
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/down" {
			downs.Add(1)
		}
		json.NewEncoder(w).Encode(codexAttachment{Hub: a.socket, Status: "idle"})
	})}
	go server.Serve(listener)
	t.Cleanup(func() { server.Close() })
	// The private tmux stub gives one immutable empty snapshot; no real model.
	bin := t.TempDir()
	requireCLI(t, os.WriteFile(filepath.Join(bin, "tmux"), []byte("#!/bin/sh\nprintf \"no server running on fixture\\n\" >&2\nexit 1\n"), 0700))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	manager, err := tmux.New(filepath.Join(dir, "tmux"), dir, a.db)
	requireCLI(t, err)
	for _, vendor := range []string{"codex", "claude", "agy"} {
		role := hub.Role{ID: 1, WorkspaceID: 1, Name: "lazy", CLI: vendor, Policy: json.RawMessage(`{"mode":"on_demand"}`)}
		entry := hub.DashboardRole{Role: role}
		if a.standbyRole(context.Background(), entry, manager, nil) {
			t.Fatalf("%s: live candidate controller hidden as standby", vendor)
		}
		err = a.ensureRoleMode(context.Background(), manager, hub.Workspace{ID: 1, Root: dir}, role, nil, false, false, true)
		if err == nil || !strings.Contains(err.Error(), "candidate controller") {
			t.Fatalf("%s: expected preserved candidate: %v", vendor, err)
		}
		err = a.retireRole(context.Background(), manager, hub.Workspace{ID: 1, Root: dir}, role, true)
		if err == nil || !strings.Contains(err.Error(), "candidate controller") {
			t.Fatalf("%s: retire ignored candidate: %v", vendor, err)
		}
		var out bytes.Buffer
		display := a
		display.out = &out
		dashboard := hub.Dashboard{Workspace: hub.Workspace{ID: 1, Root: dir}, Roles: []hub.DashboardRole{entry}}
		display.showOverview(dashboard, display.overviewRoles(context.Background(), dashboard), 0, false)
		if strings.Contains(out.String(), "待命") {
			t.Fatalf("%s: top hid candidate: %s", vendor, out.String())
		}
		standby := map[int64]bool{1: display.overviewRoles(context.Background(), dashboard)[1].standby}
		roleFailed := false
		for _, check := range doctor.Tmux(context.Background(), "", a.db, dashboard, standby) {
			if check.Name == "tmux.role.lazy" && check.Status == doctor.Fail {
				roleFailed = true
			}
		}
		if !roleFailed {
			t.Fatalf("%s: doctor hid missing candidate pane as standby", vendor)
		}
	}
	if downs.Load() != 0 {
		t.Fatal("candidate controller was stopped")
	}
}

func TestRetireMarkerLostAfterReservationDoesNotFinish(t *testing.T) {
	f := newCLIFixture(t)
	out, err := f.invoke("agt", "", nil, append(append([]string{}, f.globalArgs[:len(f.globalArgs)-2]...), "up")...)
	if err != nil {
		t.Fatalf("up: %v %s", err, out)
	}
	var role hub.Role
	requireCLI(t, json.Unmarshal([]byte(f.get(t, "/roles/1")), &role))
	var current hub.CurrentInstance
	requireCLI(t, json.Unmarshal([]byte(f.get(t, "/roles/1/instances/current")), &current))
	f.api(t, http.MethodPost, "/v1/workspaces/1/prompts", strings.NewReader(`{"role_id":1,"generation":1,"native_scope":"v2","native_id":"keep-open","kind":"command_confirmation"}`))
	a := app{db: filepath.Join(f.dir, "db"), socket: f.socket, tmuxSocket: f.tmux, client: newClient(f.socket), out: io.Discard}
	defer a.client.http.CloseIdleConnections()
	manager, err := a.tmux(hub.Workspace{ID: 1, Root: filepath.Join(f.dir, "work")})
	requireCLI(t, err)
	expected, err := manager.Lookup(f.ctx, tmux.RoleTarget(1, 1))
	requireCLI(t, err)
	transport := a.client.http.Transport
	var finishes atomic.Int32
	a.client.http.Transport = overviewTestTransport(func(r *http.Request) (*http.Response, error) {
		res, err := transport.RoundTrip(r)
		if strings.HasSuffix(r.URL.Path, "/instances/retired") {
			finishes.Add(1)
		}
		if err == nil && res.StatusCode >= 200 && res.StatusCode < 300 && strings.HasSuffix(r.URL.Path, "/instances/retire") {
			cmd := exec.CommandContext(f.ctx, "tmux", "-S", f.tmux, "set-option", "-wu", "-t", expected.Window, "@agt_role")
			if raw, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("remove marker: %v %s", err, raw)
			}
		}
		return res, err
	})
	err = a.retireRole(f.ctx, manager, hub.Workspace{ID: 1, Root: filepath.Join(f.dir, "work")}, role, true)
	if err == nil || !strings.Contains(err.Error(), "retirement pending") {
		t.Fatalf("lost-marker retirement falsely completed: %v", err)
	}
	if finishes.Load() != 0 {
		t.Fatal("CLI called FinishRetire after an unproven stop")
	}
	observed, err := manager.InspectPane(f.ctx, current.Pane)
	requireCLI(t, err)
	if observed.Dead || observed.PID != expected.PID {
		t.Fatalf("live unbound native was changed: %+v", observed)
	}
	requireCLIText(t, f.get(t, "/roles/1/instances/current"), `"status":"draining"`)
	requireCLIText(t, f.cli(t, "prompt", "list"), `"state":"open"`)
	if events := f.get(t, "/events?limit=100"); strings.Contains(events, `"type":"instance.retired"`) || strings.Contains(events, `"type":"prompt.stale"`) {
		t.Fatalf("failed retirement changed completion/prompt state: %s", events)
	}
	// Restore only the fixture marker so standard cleanup can stop the runtime.
	cmd := exec.CommandContext(f.ctx, "tmux", "-S", f.tmux, "set-option", "-w", "-t", expected.Window, "@agt_role", tmux.RoleTarget(1, 1))
	requireCLI(t, cmd.Run())
}

func TestOnDemandHistoricalPaneIDAfterServerRestart(t *testing.T) {
	f := newCLIFixture(t)
	path := filepath.Join(f.dir, "workspace.json")
	config, err := readWorkspaceConfig(path)
	requireCLI(t, err)
	config.Roles[0].Mode = "on_demand"
	raw, err := json.Marshal(config)
	requireCLI(t, err)
	requireCLI(t, os.WriteFile(path, raw, 0600))
	out, err := f.invoke("agt", "", nil, append(append([]string{}, f.globalArgs[:len(f.globalArgs)-2]...), "up")...)
	if err != nil {
		t.Fatalf("up: %v %s", err, out)
	}
	f.cli(t, "spawn", "--role", "worker")
	var current hub.CurrentInstance
	requireCLI(t, json.Unmarshal([]byte(f.get(t, "/roles/1/instances/current")), &current))
	f.api(t, http.MethodPost, "/v1/workspaces/1/roles/1/instances/status", strings.NewReader(`{"generation":1,"status":"offline"}`))
	current.Status = "offline"
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(f.ctx, "tmux", append([]string{"-S", f.tmux}, args...)...)
		cmd.Env = f.env
		raw, err := cmd.CombinedOutput()
		requireCLI(t, err)
		return strings.TrimSpace(string(raw))
	}
	run("kill-server")
	for {
		conn, err := net.Dial("unix", f.tmux)
		if errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, os.ErrNotExist) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		conn.Close()
		select {
		case <-f.ctx.Done():
			t.Fatal("old tmux listener did not close")
		case <-time.After(10 * time.Millisecond):
		}
	}
	reused := run("new-session", "-dP", "-F", "#{pane_id}", "-s", "personal", "exec sleep 120")
	for reused != current.Pane {
		reused = run("split-window", "-dP", "-F", "#{pane_id}", "-t", "=personal:", "exec sleep 120")
	}
	identity := run("display-message", "-p", "-t", reused, "#{pid} #{pane_pid} #{pane_dead}")
	a := app{db: filepath.Join(f.dir, "db"), socket: f.socket, tmuxSocket: f.tmux, client: newClient(f.socket), out: io.Discard}
	defer a.client.http.CloseIdleConnections()
	var role hub.Role
	requireCLI(t, json.Unmarshal([]byte(f.get(t, "/roles/1")), &role))
	ws := hub.Workspace{ID: 1, Root: filepath.Join(f.dir, "work")}
	manager, err := a.tmux(ws)
	requireCLI(t, err)
	if !a.standbyRole(f.ctx, hub.DashboardRole{Role: role, Instance: &current}, manager, nil) {
		t.Fatal("historical bare pane ID blocked standby after tmux restart")
	}
	requireCLI(t, a.retireRole(f.ctx, manager, ws, role, false))
	f.cli(t, "up")
	requireCLIText(t, f.get(t, "/roles/1"), `"current_generation":1`)
	requireCLIText(t, f.cli(t, "top", "--once"), "待命")
	if got := run("display-message", "-p", "-t", reused, "#{pid} #{pane_pid} #{pane_dead}"); got != identity {
		t.Fatalf("reused user pane changed: %q -> %q", identity, got)
	}
	// Draining is unresolved even when its old native owner is genuinely gone.
	body, _ := json.Marshal(map[string]any{"generation": 1, "pane": current.Pane, "confirm_stopped": true})
	f.api(t, http.MethodPost, "/v1/workspaces/1/roles/1/instances/retire", bytes.NewReader(body))
	for _, command := range [][]string{{"up"}, {"spawn", "--role", "1"}} {
		out, err := f.invoke("agt", "", nil, append(append([]string{}, f.globalArgs...), command...)...)
		if err == nil || !strings.Contains(out, "unfinished") {
			t.Fatalf("absent draining owner was not fenced: %v %s", err, out)
		}
	}
	f.cli(t, "retire", "--role", "1")
}

func TestStandbyStatusRequiresEmptyOrOffline(t *testing.T) {
	a := app{db: filepath.Join(t.TempDir(), "db")}
	for _, state := range []string{"", "offline", "busy", "waiting", "starting", "draining", "unknown", "idle"} {
		entry := hub.DashboardRole{Role: hub.Role{ID: 1, WorkspaceID: 1, CurrentGeneration: 1, Policy: json.RawMessage(`{"mode":"on_demand"}`)}, Instance: &hub.CurrentInstance{InstanceSpec: hub.InstanceSpec{Pane: "%9", Status: state, Adapter: "claude"}, Generation: 1}}
		if got := a.standbyRole(context.Background(), entry, nil, nil); got != (state == "" || state == "offline") {
			t.Fatalf("state %q standby=%v", state, got)
		}
	}
}

func TestRetireControllerIdentityUsesActualInstanceAdapter(t *testing.T) {
	dir, err := os.MkdirTemp(os.TempDir(), "agt-adapter-")
	requireCLI(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	a := app{db: filepath.Join(dir, "db"), socket: filepath.Join(dir, "hub"), out: io.Discard}
	var downs atomic.Int32
	listener, err := net.Listen("unix", a.codexSocket(1, 1, 1))
	requireCLI(t, err)
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/down" {
			downs.Add(1)
		}
		json.NewEncoder(w).Encode(codexAttachment{Hub: a.socket, Status: "busy"})
	})}
	go server.Serve(listener)
	t.Cleanup(func() { server.Close() })
	bin := t.TempDir()
	script := filepath.Join(bin, "tmux")
	requireCLI(t, os.WriteFile(script, []byte("#!/bin/sh\necho 'no server running on fixture' >&2\nexit 1\n"), 0700))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	manager, err := tmux.New(filepath.Join(dir, "s"), dir, a.db)
	requireCLI(t, err)
	current := hub.CurrentInstance{Generation: 1, InstanceSpec: hub.InstanceSpec{Adapter: "codex", Status: "idle"}}
	a.client = &client{http: &http.Client{Transport: overviewTestTransport(func(r *http.Request) (*http.Response, error) {
		raw := []byte(`{}`)
		if r.Method == http.MethodGet {
			raw, _ = json.Marshal(current)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(raw))}, nil
	})}}
	role := hub.Role{ID: 1, WorkspaceID: 1, Name: "worker", CLI: "claude", CurrentGeneration: 1, Policy: json.RawMessage(`{"mode":"on_demand"}`)}
	if err := a.retireRole(context.Background(), manager, hub.Workspace{ID: 1, Root: dir}, role, false); err == nil || !strings.Contains(err.Error(), "idle Codex controller") {
		t.Fatalf("current.Adapter did not enforce controller busy: %v", err)
	}
	current.Status = "unknown"
	if err := a.retireRoleMode(context.Background(), manager, hub.Workspace{ID: 1, Root: dir}, role, true, true); err == nil || !strings.Contains(err.Error(), "busy") || downs.Load() != 0 {
		t.Fatalf("resume confirmation bypassed busy Codex controller: %v", err)
	}
	current.Status = "idle"
	offline := current
	offline.Status = "offline"
	if a.standbyRole(context.Background(), hub.DashboardRole{Role: role, Instance: &offline}, manager, nil) {
		t.Fatal("actual Codex controller hidden by role CLI")
	}
	role.CLI = "codex"
	offline.Adapter = "claude"
	if !a.standbyRole(context.Background(), hub.DashboardRole{Role: role, Instance: &offline}, manager, nil) {
		t.Fatal("catalog CLI incorrectly selected non-Codex instance controller")
	}
	role.CLI = "claude"
	requireCLI(t, a.retireRole(context.Background(), manager, hub.Workspace{ID: 1, Root: dir}, role, true))
	if downs.Load() != 1 {
		t.Fatalf("actual Codex controller was not stopped: %d", downs.Load())
	}
	// A submitted native stage can leave a Codex predecessor regardless of CLI.
	current.Generation = 2
	current.Adapter = "claude"
	current.Pane = "%5"
	role.CurrentGeneration = 2
	row := fmt.Sprintf("agt\tworker-g2\t@2\t%%5\t0\t123\tw1-r1-g2\t1/1/2\t%s\t%%5\t\t900\n", a.db)
	requireCLI(t, os.WriteFile(script, []byte("#!/bin/sh\nprintf '%s' '"+row+"'\n"), 0700))
	if err := a.retireRole(context.Background(), manager, hub.Workspace{ID: 1, Root: dir}, role, true); err == nil || !strings.Contains(err.Error(), "previous controller") {
		t.Fatalf("previous controller ignored for native stage: %v", err)
	}
	if downs.Load() != 1 {
		t.Fatal("retire killed the predecessor while promotion was incomplete")
	}
}

func TestOnDemandRegistrationDropsUnresumableStageWithOnePolicyUpdate(t *testing.T) {
	dir, err := os.MkdirTemp(os.TempDir(), "agt-register-")
	requireCLI(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	a := app{db: filepath.Join(dir, "db"), socket: filepath.Join(dir, "hub"), tmuxSocket: filepath.Join(dir, "s"), out: io.Discard}
	ws := hub.Workspace{ID: 1, Root: dir}
	manager, err := a.tmux(ws)
	requireCLI(t, err)
	t.Cleanup(func() { cmd := exec.Command("tmux", "-S", a.tmuxSocket, "kill-server"); cmd.Run() })
	_, err = manager.EnsureGeneration(context.Background(), "top", tmux.OverviewBinding(1), "sleep", "120")
	requireCLI(t, err)
	_, err = manager.EnsureGenerationNamed(context.Background(), stageWindow(1, 1, 1), "1/1/1", "worker-g1", "sleep", "120")
	requireCLI(t, err)
	var puts int
	var updated hub.Role
	a.client = &client{http: &http.Client{Transport: overviewTestTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodPut || r.URL.Path != "/v1/workspaces/1/roles/1" {
			t.Fatalf("standby unexpectedly started work: %s %s", r.Method, r.URL.Path)
		}
		puts++
		requireCLI(t, json.NewDecoder(r.Body).Decode(&updated))
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
	})}}
	role := hub.Role{ID: 1, WorkspaceID: 1, Name: "worker", CLI: "claude", Policy: json.RawMessage(`{"name":"worker","cli":"claude"}`)}
	desired := roleConfig{Name: "worker", CLI: "claude", Duties: "updated metadata", Program: "/not-launched"}
	desired.Mode = "on_demand"
	requireCLI(t, a.ensureRoleMode(context.Background(), manager, ws, role, &desired, false, false, true))
	if puts != 1 {
		t.Fatalf("standby policy writes=%d want one", puts)
	}
	var saved roleConfig
	requireCLI(t, json.Unmarshal(updated.Policy, &saved))
	if saved.Mode != "on_demand" || saved.Program != "/not-launched" || saved.Duties != "updated metadata" {
		t.Fatalf("incomplete registered policy: %+v", saved)
	}
	if _, err := manager.Lookup(context.Background(), stageWindow(1, 1, 1)); !errors.Is(err, tmux.ErrMissing) {
		t.Fatalf("unresumable stage not cleared: %v", err)
	}
	if _, err := manager.Lookup(context.Background(), tmux.RoleTarget(1, 1)); !errors.Is(err, tmux.ErrMissing) {
		t.Fatalf("standby unexpectedly launched: %v", err)
	}
}

func TestOnDemandEnsureDoesNotSkipActivePersistedState(t *testing.T) {
	dir, err := os.MkdirTemp(os.TempDir(), "agt-state-")
	requireCLI(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	bin := t.TempDir()
	requireCLI(t, os.WriteFile(filepath.Join(bin, "tmux"), []byte("#!/bin/sh\necho 'no server running on fixture' >&2\nexit 1\n"), 0700))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, state := range []string{"idle", "busy", "waiting", "starting", "unknown"} {
		t.Run(state, func(t *testing.T) {
			a := app{db: filepath.Join(dir, "db"), socket: filepath.Join(dir, "hub"), out: io.Discard}
			current := hub.CurrentInstance{Generation: 1, InstanceSpec: hub.InstanceSpec{Adapter: "claude", Status: state}}
			writes, recoveries := 0, 0
			a.client = &client{http: &http.Client{Transport: overviewTestTransport(func(r *http.Request) (*http.Response, error) {
				code, raw := 200, []byte(`{}`)
				switch {
				case strings.HasSuffix(r.URL.Path, "/instances/current"):
					raw, _ = json.Marshal(current)
				case r.Method == http.MethodPut:
					writes++
				case strings.HasSuffix(r.URL.Path, "/recovery"):
					recoveries++
					if writes != 1 {
						t.Fatalf("active-state metadata was deferred: writes=%d", writes)
					}
					code, raw = 500, []byte(`{"error":"active recovery boundary"}`)
				default:
					t.Fatalf("unexpected lifecycle request: %s %s", r.Method, r.URL.Path)
				}
				return &http.Response{StatusCode: code, Body: io.NopCloser(bytes.NewReader(raw))}, nil
			})}}
			manager, err := tmux.New(filepath.Join(dir, "s"), dir, a.db)
			requireCLI(t, err)
			role := hub.Role{ID: 1, WorkspaceID: 1, Name: "worker", CLI: "claude", CurrentGeneration: 1, Policy: json.RawMessage(`{"name":"worker","cli":"claude","mode":"on_demand"}`)}
			desired := roleConfig{Name: "worker", CLI: "claude", Duties: "new metadata"}
			desired.Mode = "on_demand"
			err = a.ensureRoleMode(context.Background(), manager, hub.Workspace{ID: 1, Root: dir}, role, &desired, false, false, true)
			if err == nil || !strings.Contains(err.Error(), "active recovery boundary") || recoveries != 1 {
				t.Fatalf("state %s was silently skipped: recoveries=%d err=%v", state, recoveries, err)
			}
		})
	}
}

func TestCommanderMetadataDoesNotRecycleLiveRole(t *testing.T) {
	dir, err := os.MkdirTemp(os.TempDir(), "agt-cmd-")
	requireCLI(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	a := app{db: filepath.Join(dir, "db"), socket: filepath.Join(dir, "hub"), tmuxSocket: filepath.Join(dir, "s"), out: io.Discard}
	ws := hub.Workspace{ID: 1, Root: dir}
	manager, err := a.tmux(ws)
	requireCLI(t, err)
	bin := t.TempDir()
	row := fmt.Sprintf("agt\tworker\t@1\t%%1\t0\t123\tw1-r1\t1/1/1\t%s\t%%1\t\t900\n", a.db)
	requireCLI(t, os.WriteFile(filepath.Join(bin, "tmux"), []byte("#!/bin/sh\nprintf '%s' '"+row+"'\n"), 0700))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	pane, err := manager.Lookup(context.Background(), tmux.RoleTarget(1, 1))
	requireCLI(t, err)
	current := hub.CurrentInstance{Generation: 1, InstanceSpec: hub.InstanceSpec{Adapter: "claude", Status: "idle", Pane: pane.Pane}}
	var updated hub.Role
	puts := 0
	a.client = &client{http: &http.Client{Transport: overviewTestTransport(func(r *http.Request) (*http.Response, error) {
		raw := []byte(`{}`)
		switch {
		case strings.HasSuffix(r.URL.Path, "/instances/current"):
			raw, _ = json.Marshal(current)
		case r.Method == http.MethodPut:
			puts++
			requireCLI(t, json.NewDecoder(r.Body).Decode(&updated))
		default:
			t.Fatalf("unexpected recycle request: %s %s", r.Method, r.URL.Path)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(raw))}, nil
	})}}
	role := hub.Role{ID: 1, WorkspaceID: 1, Name: "worker", CLI: "claude", CurrentGeneration: 1, Policy: json.RawMessage(`{"name":"worker","cli":"claude"}`)}
	desired := roleConfig{Name: "worker", CLI: "claude"}
	desired.Commander = true
	requireCLI(t, a.ensureRoleMode(context.Background(), manager, ws, role, &desired, false, false, true))
	var saved roleConfig
	requireCLI(t, json.Unmarshal(updated.Policy, &saved))
	if puts != 1 || !saved.Commander || updated.CurrentGeneration != 1 {
		t.Fatalf("commander metadata not saved in-place: writes=%d role=%+v", puts, updated)
	}
	same, err := manager.Lookup(context.Background(), tmux.RoleTarget(1, 1))
	requireCLI(t, err)
	if same.Pane != pane.Pane || same.PID != pane.PID {
		t.Fatal("commander metadata replaced live pane")
	}
	desired.Pools = []string{"dev"}
	requireCLI(t, a.ensureRoleMode(context.Background(), manager, ws, updated, &desired, false, false, true))
	requireCLI(t, json.Unmarshal(updated.Policy, &saved))
	if puts != 2 || len(saved.Pools) != 1 || saved.Pools[0] != "dev" {
		t.Fatal(puts, updated)
	}
	desired.ToolProfile = "orchestrator"
	err = a.ensureRoleMode(context.Background(), manager, ws, updated, &desired, false, false, true)
	if err == nil || !strings.Contains(err.Error(), "apply with agt recycle") || puts != 2 {
		t.Fatalf("tool profile must remain a launch change: writes=%d err=%v", puts, err)
	}
}
