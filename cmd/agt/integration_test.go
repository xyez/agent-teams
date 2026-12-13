package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"agent-teams/internal/hub"
)

type cliFixture struct {
	ctx        context.Context
	dir        string
	env        []string
	globalArgs []string
	socket     string
	tmux       string
}

func requireCLI(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func newCLIFixture(t *testing.T) cliFixture {
	t.Helper()
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("private tmux integration requires tmux")
	}
	root, err := filepath.Abs("../..")
	requireCLI(t, err)
	spike := os.Getenv("AGT_CLI_TEST_ROOT")
	if spike == "" {
		spike = filepath.Join(filepath.Dir(root), "spike")
	}
	requireCLI(t, os.MkdirAll(spike, 0700))
	dir, err := os.MkdirTemp(spike, "cli-")
	requireCLI(t, err)
	t.Cleanup(func() { requireCLI(t, os.RemoveAll(dir)) })
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	t.Cleanup(cancel)

	bin := filepath.Join(dir, "bin")
	home := filepath.Join(dir, "home")
	for _, path := range []string{bin, home, filepath.Join(dir, "work")} {
		requireCLI(t, os.Mkdir(path, 0700))
	}
	goBinary, err := exec.LookPath("go")
	requireCLI(t, err)
	build := []string{"build", "-buildvcs=false"}
	if os.Getenv("AGT_TEST_RACE") == "1" {
		build = append(build, "-race")
	}
	cmd := exec.CommandContext(ctx, goBinary, append(build, "-o", bin+"/", "./cmd/agt", "./cmd/agt-hub", "./cmd/agt-mcp")...)
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "TMPDIR="+dir, "GOTMPDIR="+dir)
	if raw, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build agt, agt-hub and agt-mcp: %v\n%s", err, raw)
	}

	fake := []byte(`#!/bin/sh
vendor=${0##*/}
if [ "$1" = --version ]; then printf '%s fixture-1.0\n' "$vendor"; exit 0; fi
if [ "${FAIL_START:-}" = 1 ]; then exit 42; fi
if [ -n "${START_GATE:-}" ]; then
 while [ ! -e "$START_GATE" ]; do sleep 0.1; done
fi
session="workflow-$AGT_GENERATION"
previous=""
for arg in "$@"; do
 if [ "$previous" = --resume ]; then session="$arg"; fi
 previous="$arg"
done
if [ "${READY_SESSION_SET:-}" = 1 ]; then
 printf '{"adapter":"agy","event":"SessionStart","session_id":"%s"}' "$READY_SESSION" > "$AGT_STAGE_DIR.ready"
 exec sleep 120
fi
if [ "$vendor" = agy ] && [ "${DRAW_STARTUP:-}" = 1 ]; then
 printf '\033[2J'
 if [ "${OMIT_STARTUP_BANNER:-}" != 1 ]; then
  printf '\033[2;1H      ▄▀▀▄        Antigravity CLI 1.5.25'
 fi
 printf '\033[12;1H────────────────────────────────────────────────────────────────────────────────'
 printf '\033[13;1H> Auto mode: edits & safe commands auto-approved (shift+tab to cycle)'
 printf '\033[14;1H────────────────────────────────────────────────────────────────────────────────'
 printf '\033[15;1H? for shortcuts                                      auto · Gemini 4 Neon · high'
 printf '\033[13;3H'
else
 case "$vendor" in
 claude) printf '{"session_id":"%s","hook_event_name":"SessionStart","source":"startup"}\n' "$session" ;;
 agy) printf '{"conversationId":"%s","hookEventName":"SessionStart"}\n' "$session" ;;
 esac | agt hook "$vendor" --event SessionStart || exit 43
fi
if [ -n "${BOOT_CWD_FILE:-}" ]; then pwd > "$BOOT_CWD_FILE"; fi
if [ -n "${BOOT_LOG:-}" ]; then printf '%s %s %s\n' "$vendor" "$*" "$BOOT_VALUE" >> "$BOOT_LOG"; fi
exec sleep 120
`)
	for _, program := range []string{"claude", "codex", "agy"} {
		requireCLI(t, os.WriteFile(filepath.Join(bin, program), fake, 0700))
	}
	writeTestRole(t, dir, "claude", nil, nil)
	socket, tmux := filepath.Join(dir, "hs"), filepath.Join(dir, "ts")
	env := append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"HOME="+home, "XDG_CONFIG_HOME="+home, "XDG_DATA_HOME="+home, "XDG_STATE_HOME="+home,
		"CLAUDE_CONFIG_DIR="+filepath.Join(home, ".claude"), "CODEX_HOME="+filepath.Join(home, ".codex"),
		"GEMINI_CLI_HOME="+home, "AGT_FEISHU_CONFIG=", "AGT_SESSION_POLICY=", "TMUX=", "TMUX_PANE=")
	f := cliFixture{
		ctx: ctx, dir: dir, env: env, socket: socket, tmux: tmux,
		globalArgs: []string{"--socket", socket, "--db", filepath.Join(dir, "db"), "--tmux-socket", tmux, "--config", filepath.Join(dir, "workspace.json"), "--workspace", "1"},
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 12*time.Second)
		defer cancel()
		cmd := exec.CommandContext(cleanup, filepath.Join(bin, "agt"), append(f.globalArgs, "down")...)
		cmd.Env, cmd.Dir = env, dir
		_ = cmd.Run()
		cmd = exec.CommandContext(cleanup, "tmux", "-S", tmux, "kill-server")
		cmd.Env, cmd.Dir = env, dir
		_ = cmd.Run()
	})
	return f
}

func writeTestRole(t *testing.T, dir, vendor string, args []string, env map[string]string) {
	t.Helper()
	config, err := json.Marshal(map[string]any{
		"key": "integration", "root_path": filepath.Join(dir, "work"),
		"roles": []any{map[string]any{"name": "worker", "cli": vendor, "program": filepath.Join(dir, "bin", vendor), "args": args, "env": env}},
	})
	requireCLI(t, err)
	requireCLI(t, os.WriteFile(filepath.Join(dir, "workspace.json"), config, 0600))
}

func (f cliFixture) invoke(program, input string, extraEnv []string, args ...string) (string, error) {
	cmd := exec.CommandContext(f.ctx, filepath.Join(f.dir, "bin", program), args...)
	cmd.Dir = f.dir
	cmd.Env = append(append([]string(nil), f.env...), extraEnv...)
	cmd.Stdin = strings.NewReader(input)
	raw, err := cmd.CombinedOutput()
	return string(raw), err
}

func (f cliFixture) cli(t *testing.T, args ...string) string {
	t.Helper()
	out, err := f.invoke("agt", "", nil, append(f.globalArgs, args...)...)
	if err != nil {
		t.Fatalf("agt %v: %v\n%s", args, err, out)
	}
	return out
}

func (f cliFixture) binding(generation int) []string {
	return []string{"AGT_WORKSPACE_ID=1", "AGT_ROLE_ID=1", "AGT_GENERATION=" + strconv.Itoa(generation), "AGT_HUB_SOCKET=" + f.socket}
}

func (f cliFixture) hook(t *testing.T, generation int, event, payload string) string {
	t.Helper()
	out, err := f.invoke("agt", payload, f.binding(generation), "hook", "claude", "--event", event)
	if err != nil {
		t.Fatalf("hook %s: %v\n%s", event, err, out)
	}
	return out
}

func (f cliFixture) mcp(t *testing.T, generation int, tool string, params any, wantError bool) string {
	t.Helper()
	var input bytes.Buffer
	encode := json.NewEncoder(&input)
	requireCLI(t, encode.Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]string{"protocolVersion": "2025-03-26"}}))
	requireCLI(t, encode.Encode(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"}))
	requireCLI(t, encode.Encode(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/call",
		"params": map[string]any{"name": tool, "arguments": params}}))
	out, err := f.invoke("agt-mcp", input.String(), f.binding(generation))
	if err != nil {
		t.Fatalf("agt-mcp %s: %v\n%s", tool, err, out)
	}
	decode := json.NewDecoder(strings.NewReader(out))
	var initFrame struct {
		ID int `json:"id"`
	}
	requireCLI(t, decode.Decode(&initFrame))
	var toolFrame struct {
		ID     int `json:"id"`
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	requireCLI(t, decode.Decode(&toolFrame))
	if initFrame.ID != 1 || toolFrame.ID != 2 || toolFrame.Result.IsError != wantError || len(toolFrame.Result.Content) != 1 {
		t.Fatalf("unexpected agt-mcp %s output: %s", tool, out)
	}
	return toolFrame.Result.Content[0].Text
}

func (f cliFixture) get(t *testing.T, path string) string {
	t.Helper()
	return f.api(t, http.MethodGet, "/v1/workspaces/1"+path, nil)
}

func (f cliFixture) api(t *testing.T, method, path string, input io.Reader) string {
	t.Helper()
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", f.socket)
	}}
	defer transport.CloseIdleConnections()
	req, err := http.NewRequestWithContext(f.ctx, method, "http://agt"+path, input)
	requireCLI(t, err)
	res, err := (&http.Client{Transport: transport}).Do(req)
	requireCLI(t, err)
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	requireCLI(t, err)
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		t.Fatalf("%s %s -> %d: %s", method, path, res.StatusCode, raw)
	}
	return string(raw)
}

func (f cliFixture) panes(t *testing.T) string {
	t.Helper()
	cmd := exec.CommandContext(f.ctx, "tmux", "-S", f.tmux, "list-panes", "-a", "-F", "#{window_name} #{pane_id} #{pane_pid}")
	cmd.Env, cmd.Dir = f.env, f.dir
	raw, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("list private tmux panes: %v\n%s", err, raw)
	}
	return string(raw)
}

func cliID(t *testing.T, raw string) int64 {
	t.Helper()
	var result struct {
		ID int64 `json:"id"`
	}
	requireCLI(t, json.Unmarshal([]byte(raw), &result))
	if result.ID < 1 {
		t.Fatalf("missing ID: %s", raw)
	}
	return result.ID
}

func requireCLIText(t *testing.T, output, expected string) {
	t.Helper()
	if !strings.Contains(output, expected) {
		t.Fatalf("output %q does not contain %q", output, expected)
	}
}

func TestAGTCompiledLocalWorkflow(t *testing.T) {
	f := newCLIFixture(t)

	type upResult struct {
		output string
		err    error
	}
	up := make(chan upResult, 2)
	// On a fresh database the config key selects or creates the workspace.
	upArgs := append(append([]string(nil), f.globalArgs[:len(f.globalArgs)-2]...), "up")
	for range 2 {
		go func() {
			out, err := f.invoke("agt", "", nil, upArgs...)
			up <- upResult{out, err}
		}()
	}
	for range 2 {
		if result := <-up; result.err != nil {
			t.Fatalf("concurrent agt up: %v\n%s", result.err, result.output)
		}
	}
	if out, err := f.invoke("agt-hub", "", nil, "--db", filepath.Join(f.dir, "db"), "--socket", filepath.Join(f.dir, "duplicate")); err == nil || !strings.Contains(out, "database lease") {
		t.Fatalf("concurrent hub accepted the same database: %v\n%s", err, out)
	}
	first := f.panes(t)
	requireCLIText(t, first, "worker ")
	f.cli(t, "up")
	if second := f.panes(t); first != second {
		t.Fatalf("repeat up replaced live panes:\n%s\n%s", first, second)
	}
	path := filepath.Join(f.dir, "workspace.json")
	config, err := readWorkspaceConfig(path)
	requireCLI(t, err)
	config.Roles[0].Duties = "update without recycling"
	config.Roles[0].Subscriptions = json.RawMessage(`{"events":["decision"]}`)
	data, err := json.Marshal(config)
	requireCLI(t, err)
	requireCLI(t, os.WriteFile(path, data, 0600))
	f.cli(t, "up")
	requireCLIText(t, f.get(t, "/roles/1"), "update without recycling")
	if got := f.panes(t); got != first {
		t.Fatalf("metadata update replaced live panes: %s", got)
	}
	task := cliID(t, f.cli(t, "task", "create", "--role", "1", "--title", "verify", "--goal", "deliver artifact", "--acceptance", "artifact present"))
	taskArg := strconv.FormatInt(task, 10)
	send := []string{"send", "--to", "1", "--task", taskArg, "--key", "workflow-message", "--subject", "verify", "--body", "produce artifact"}
	msg := cliID(t, f.cli(t, send...))
	if repeat := cliID(t, f.cli(t, send...)); repeat != msg {
		t.Fatalf("same idempotency key returned %d instead of %d", repeat, msg)
	}
	changed := append([]string(nil), send...)
	changed[len(changed)-1] = "different content"
	if out, err := f.invoke("agt", "", nil, append(f.globalArgs, changed...)...); err == nil || !strings.Contains(out, "409") {
		t.Fatalf("changed idempotency payload did not return 409: %v %s", err, out)
	}

	f.hook(t, 1, "SessionStart", `{"session_id":"workflow-1","hook_event_name":"SessionStart","source":"startup"}`)
	requireCLIText(t, f.get(t, "/roles/1/instances/current"), `"status":"idle"`)
	f.hook(t, 1, "StatusLine", `{"session_id":"workflow-1","context_window":{"used_percentage":37.5}}`)
	overview := f.cli(t, "top", "--once")
	requireCLIText(t, overview, "worker")
	requireCLIText(t, overview, "37.5%")
	stop := f.hook(t, 1, "Stop", `{"session_id":"workflow-1","event_id":"work-pending","hook_event_name":"Stop","stop_hook_active":false}`)
	var continuation map[string]string
	requireCLI(t, json.Unmarshal([]byte(stop), &continuation))
	if continuation["decision"] != "block" {
		t.Fatalf("Stop did not return native MCP continuation: %s", stop)
	}
	for _, tool := range []string{"中文回复", "inbox_list", "inbox_ack", "任务交单", "纯通知", "inbox_act"} {
		requireCLIText(t, continuation["reason"], tool)
	}
	requireCLIText(t, f.mcp(t, 1, "inbox_list", map[string]int{"limit": 5}, false), fmt.Sprintf(`"cursor":%d`, msg))
	f.mcp(t, 1, "inbox_ack", map[string][]int64{"ids": {msg}}, false)
	requireCLIText(t, f.get(t, "/messages"), `"state":"pulled"`)
	f.mcp(t, 1, "task_claim", map[string]int64{"task_id": task, "contract_version": 1}, false)
	f.cli(t, "task", "deliver", "--role", "1", "--generation", "1", "--id", taskArg, "--version", "1",
		"--evidence", "artifact.json", "--message", strconv.FormatInt(msg, 10))
	requireCLIText(t, f.get(t, "/messages"), `"state":"acted"`)
	f.cli(t, "task", "close", "--id", taskArg, "--version", "1")
	requireCLIText(t, strings.ToLower(f.cli(t, "task", "list")), "closed")
	cancelled := cliID(t, f.cli(t, "task", "create", "--role", "1", "--title", "unused", "--goal", "verify cancellation", "--acceptance", "remains unclaimed"))
	cancelArg := strconv.FormatInt(cancelled, 10)
	f.cli(t, "task", "cancel", "--id", cancelArg, "--version", "1")
	requireCLIText(t, f.get(t, "/tasks/"+cancelArg), `"State":"cancelled"`)

	f.hook(t, 1, "PermissionRequest", `{"session_id":"workflow-1","hook_event_name":"PermissionRequest","tool_name":"Bash","tool_use_id":"verify-permission"}`)
	var prompts []struct {
		ID   int64  `json:"id"`
		Kind string `json:"kind"`
	}
	requireCLI(t, json.Unmarshal([]byte(f.cli(t, "prompt", "list")), &prompts))
	if len(prompts) != 1 || prompts[0].ID < 1 || prompts[0].Kind != "command_confirmation" {
		t.Fatalf("native pending prompts: %+v", prompts)
	}
	reply := []string{"prompt", "reply", "--id", strconv.FormatInt(prompts[0].ID, 10), "--role", "1", "--generation", "1", "--answer", `{"decision":"accept"}`}
	if out, err := f.invoke("agt", "", nil, append(f.globalArgs, reply...)...); err == nil || !strings.Contains(out, "native terminal") {
		t.Fatalf("manual-only prompt reply was not rejected: %v %s", err, out)
	}
	f.hook(t, 1, "PostToolUse", `{"session_id":"workflow-1","hook_event_name":"PostToolUse","tool_name":"Bash","tool_use_id":"verify-permission"}`)
	f.hook(t, 1, "Stop", `{"session_id":"workflow-1","event_id":"work-complete","hook_event_name":"Stop","stop_hook_active":true}`)
	// Hot upgrade restarts only the hub while the native pane and overview stay alive.
	paneBeforeRestart := f.panes(t)
	hubPID := func() int {
		t.Helper()
		var health struct {
			Database string `json:"database"`
			PID      int    `json:"pid"`
		}
		requireCLI(t, json.Unmarshal([]byte(f.api(t, http.MethodGet, "/healthz", nil)), &health))
		if health.Database != filepath.Join(f.dir, "db") || health.PID < 2 {
			t.Fatalf("unexpected Hub identity: %+v", health)
		}
		return health.PID
	}
	beforePID := hubPID()
	requireCLIText(t, f.cli(t, "restart-hub"), "hub: restarted")
	if hubPID() == beforePID {
		t.Fatal("Hub process was not replaced")
	}
	requireCLIText(t, f.get(t, "/roles/1/instances/current"), `"status":"unknown"`)
	requireCLIText(t, f.get(t, "/roles/1"), `"current_generation":1`)
	if afterRestart := f.panes(t); afterRestart != paneBeforeRestart {
		t.Fatalf("hub restart replaced live panes or PIDs: %q -> %q", paneBeforeRestart, afterRestart)
	}

	logPath := filepath.Join(f.dir, "instances", "1", "1", "1", "runtime.log")
	const restarted = "agt: Hub restarted"
	logDeadline := time.After(5 * time.Second)
	for {
		log, err := os.ReadFile(logPath)
		if err == nil && strings.Contains(string(log), restarted) {
			break
		}
		select {
		case <-logDeadline:
			t.Fatalf("resident diagnostics did not reach the private log: %v %q", err, log)
		case <-time.After(20 * time.Millisecond):
		}
	}
	pane := exec.CommandContext(f.ctx, "tmux", "-S", f.tmux, "capture-pane", "-p", "-t", "=agt:=worker")
	capture, err := pane.Output()
	requireCLI(t, err)
	if strings.Contains(string(capture), restarted) {
		t.Fatalf("resident diagnostics leaked into native pane: %s", capture)
	}
	if out, err := f.invoke("agt", "", nil, append(f.globalArgs, "recycle", "--role", "1")...); err == nil {
		t.Fatalf("recycle accepted unknown status without operator confirmation: %s", out)
	}
	f.cli(t, "recycle", "--role", "1", "--confirm-stopped")
	after := f.get(t, "/roles/1")
	requireCLIText(t, after, `"current_generation":2`)
	var recovery struct {
		Handoff *struct {
			FromGeneration int64
			ToGeneration   int64
		} `json:"handoff"`
	}
	requireCLI(t, json.Unmarshal([]byte(f.get(t, "/roles/1/recovery?generation=2")), &recovery))
	if recovery.Handoff == nil || recovery.Handoff.FromGeneration != 1 || recovery.Handoff.ToGeneration != 2 {
		t.Fatalf("missing 1→2 handoff: %+v", recovery.Handoff)
	}
	requireCLIText(t, f.mcp(t, 1, "inbox_ack", map[string][]int64{"ids": {msg}}, true), `"status":409`)
	f.hook(t, 2, "SessionStart", `{"session_id":"workflow-2","hook_event_name":"SessionStart"}`)
	doctor := strings.ToLower(f.cli(t, "doctor"))
	requireCLIText(t, doctor, "wal")
	requireCLIText(t, doctor, "tmux")
	requireCLIText(t, doctor, "f11")
	requireCLIText(t, doctor, "custom launch configured; version probe skipped")
	if strings.Contains(doctor, "cli.codex") || strings.Contains(doctor, "cli.agy") {
		t.Fatalf("doctor probed unconfigured vendors: %s", doctor)
	}

	f.cli(t, "down")
	if conn, err := net.Dial("unix", f.socket); err == nil {
		_ = conn.Close()
		t.Fatal("agt down left the Unix listener reachable")
	}
	f.cli(t, "up")
	requireCLIText(t, strings.ToLower(f.cli(t, "task", "list")), "closed")
}

func TestAGTResumesPendingNativeStartup(t *testing.T) {
	f := newCLIFixture(t)
	gate := filepath.Join(f.dir, "start-gate")
	writeTestRole(t, f.dir, "claude", nil, map[string]string{"START_GATE": gate})
	args := append(append([]string(nil), f.globalArgs[:len(f.globalArgs)-2]...), "up")
	out, err := f.invoke("agt", "", nil, args...)
	if err == nil {
		t.Fatalf("pending launch reported ready: %s", out)
	}
	requireCLIText(t, out, "native startup pending")
	before := f.panes(t)
	requireCLIText(t, before, "worker-g1 ")
	requireCLIText(t, f.cli(t, "top", "--once"), "待完成启动")
	jump := func(want string) {
		t.Helper()
		out, err := f.invoke("agt", "1q", nil, append(f.globalArgs, "top")...)
		requireCLI(t, err)
		if strings.Contains(out, "role pane does not exist") {
			t.Fatalf("top could not select %s: %s", want, out)
		}
		active := exec.CommandContext(f.ctx, "tmux", "-S", f.tmux, "display-message", "-p", "-t", "=agt:", "#{window_name}")
		got, err := active.Output()
		requireCLI(t, err)
		if strings.TrimSpace(string(got)) != want {
			t.Fatalf("top selected %q, want %q", got, want)
		}
	}
	jump("worker-g1")
	// Scheduling metadata may change while the old candidate awaits permission.
	path := filepath.Join(f.dir, "workspace.json")
	config, err := readWorkspaceConfig(path)
	requireCLI(t, err)
	config.Roles[0].Mode = "on_demand"
	raw, err := json.Marshal(config)
	requireCLI(t, err)
	requireCLI(t, os.WriteFile(path, raw, 0600))
	out, err = f.invoke("agt", "", nil, append(append([]string{}, f.globalArgs...), "up")...)
	if err == nil || !strings.Contains(out, "native startup pending") {
		t.Fatalf("candidate metadata update: %v %s", err, out)
	}
	requireCLIText(t, f.get(t, "/roles/1"), `"mode":"on_demand"`)
	requireCLI(t, os.WriteFile(gate, nil, 0600))
	var after string
	for {
		after = f.panes(t)
		if !strings.Contains(after, "-g1 ") {
			break
		}
		select {
		case <-f.ctx.Done():
			t.Fatal("candidate did not promote automatically after native startup")
		case <-time.After(40 * time.Millisecond):
		}
	}
	if want := strings.Replace(before, "worker-g1 ", "worker ", 1); after != want {
		t.Fatalf("up replaced the waiting pane: got %q want %q", after, want)
	}
	jump("worker")
	requireCLIText(t, f.get(t, "/roles/1"), `"mode":"on_demand"`)
	capture := exec.CommandContext(f.ctx, "tmux", "-S", f.tmux, "capture-pane", "-p", "-t", "=agt:=worker")
	paneOutput, err := capture.Output()
	requireCLI(t, err)
	if strings.Contains(string(paneOutput), "moved to generation") {
		t.Fatalf("automatic activation wrote lifecycle status into native pane: %s", paneOutput)
	}
	requireCLIText(t, f.cli(t, "recycle", "--role", "1"), "role 1 moved to generation 2")
}

func (f cliFixture) workerSlot(t *testing.T) string {
	t.Helper()
	cmd := exec.CommandContext(f.ctx, "tmux", "-S", f.tmux, "display-message", "-p", "-t", "=agt:=worker", "#{window_index} #{pane_id} #{@agt_binding}")
	raw, err := cmd.Output()
	requireCLI(t, err)
	return strings.TrimSpace(string(raw))
}

func TestAGTFailedCandidateKeepsBindingAndConfigSwitches(t *testing.T) {
	f := newCLIFixture(t)
	up := append(append([]string(nil), f.globalArgs[:len(f.globalArgs)-2]...), "up")
	out, err := f.invoke("agt", "", nil, up...)
	if err != nil {
		t.Fatalf("initial up: %v\n%s", err, out)
	}
	f.hook(t, 1, "Stop", `{"session_id":"workflow-1","hook_event_name":"Stop","stop_hook_active":true}`)
	first := f.panes(t)
	index, _, _ := strings.Cut(f.workerSlot(t), " ")
	writeTestRole(t, f.dir, "agy", nil, map[string]string{"FAIL_START": "1"})
	out, err = f.invoke("agt", "", nil, append(f.globalArgs, "recycle", "--role", "1")...)
	if err == nil {
		t.Fatalf("failed candidate advanced: %s", out)
	}
	requireCLIText(t, f.get(t, "/roles/1"), `"current_generation":1`)
	requireCLIText(t, f.get(t, "/roles/1"), `"cli":"claude"`)
	if current := f.panes(t); current != first {
		t.Fatalf("failed candidate changed pane %q -> %q", first, current)
	}
	bootLog := filepath.Join(f.dir, "boot.log")
	writeTestRole(t, f.dir, "agy", []string{"fixture-arg"}, map[string]string{"BOOT_LOG": bootLog, "BOOT_VALUE": "fixture-env", "DRAW_STARTUP": "1"})
	f.cli(t, "recycle", "--role", "1")
	requireCLIText(t, f.get(t, "/roles/1"), `"current_generation":2`)
	requireCLIText(t, f.get(t, "/roles/1"), `"cli":"agy"`)
	if slot := f.workerSlot(t); !strings.HasPrefix(slot, index+" ") {
		t.Fatalf("window moved from %s to %s", index, slot)
	}
	instance := f.get(t, "/roles/1/instances/current")
	requireCLIText(t, instance, `"adapter":"agy"`)
	requireCLIText(t, instance, `"status":"idle"`)
	requireCLIText(t, instance, `"cli_session":""`)
	for {
		body, err := os.ReadFile(bootLog)
		if err == nil && strings.Contains(string(body), "fixture-arg fixture-env") {
			break
		}
		select {
		case <-f.ctx.Done():
			t.Fatalf("updated arguments and environment were not loaded: %v %s", err, body)
		case <-time.After(20 * time.Millisecond):
		}
	}
	requireCLIText(t, f.mcp(t, 1, "inbox_list", map[string]int{"limit": 1}, true), `"status":409`)

	for _, test := range []struct {
		call string
		want string
	}{
		{`{"name":"call_mcp_tool","args":{"ServerName":"agt","ToolName":"inbox_list"}}`, "allow"},
		{`{"name":"call_mcp_tool","args":{"ServerName":"other","ToolName":"inbox_list"}}`, ""},
		{`{"name":"run_command","args":{}}`, ""},
	} {
		payload := `{"conversationId":"workflow-2","hookEventName":"PreToolUse","toolCall":` + test.call + `}`
		out, err := f.invoke("agt", payload, f.binding(2), "hook", "agy", "--event", "PreToolUse")
		if err != nil {
			log, _ := os.ReadFile(filepath.Join(f.dir, "hub.log"))
			t.Fatalf("AGY PreToolUse %s: %v\n%s\n%s", test.call, err, out, log)
		}
		if test.want == "" {
			if out != "" {
				t.Fatalf("AGY PreToolUse %s overrode native permission: %q", test.call, out)
			}
			continue
		}
		var reply map[string]any
		requireCLI(t, json.Unmarshal([]byte(out), &reply))
		if len(reply) != 1 || reply["decision"] != test.want {
			t.Fatalf("AGY PreToolUse %s = %s, want only %q decision", test.call, out, test.want)
		}
	}

	out, err = f.invoke("agt", `{"conversationId":"workflow-2","hookEventName":"Stop","fullyIdle":true,"continuationActive":true}`,
		f.binding(2), "hook", "agy", "--event", "Stop")
	if err != nil {
		log, _ := os.ReadFile(filepath.Join(f.dir, "hub.log"))
		t.Fatalf("AGY Stop: %v\n%s\n%s\n%s", err, out, log, f.get(t, "/events?limit=100"))
	}
	status := f.get(t, "/roles/1/instances/current")
	if !strings.Contains(status, `"status":"idle"`) {
		log, _ := os.ReadFile(filepath.Join(f.dir, "hub.log"))
		pane := exec.CommandContext(f.ctx, "tmux", "-S", f.tmux, "capture-pane", "-p", "-t", "=agt:=worker")
		paneOut, _ := pane.CombinedOutput()
		t.Fatalf("AGY Stop did not establish idle: %s\n%s\n%s\n%s\n%s", status, out, log, paneOut, f.get(t, "/events?limit=100"))
	}
	writeTestRole(t, f.dir, "agy", []string{"updated-arg"}, map[string]string{"BOOT_LOG": bootLog, "BOOT_VALUE": "updated-env"})
	f.cli(t, "recycle", "--role", "1")
	requireCLIText(t, f.get(t, "/roles/1"), `"current_generation":3`)
	requireCLIText(t, f.get(t, "/roles/1"), `"updated-arg"`)
	requireCLIText(t, f.get(t, "/roles/1"), `"updated-env"`)

	prompt := f.api(t, http.MethodPost, "/v1/workspaces/1/prompts", strings.NewReader(
		`{"role_id":1,"generation":3,"native_scope":"workflow-3","native_id":"lost","kind":"permission","display":{},"manual_only":true}`))
	requireCLIText(t, prompt, `"id":`)
	// Simulate a native owner disappearing without a SessionEnd callback.
	beforeDead := f.workerSlot(t)
	found := false
	for _, line := range strings.Split(f.panes(t), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 3 || fields[0] != "worker" {
			continue
		}
		pid, err := strconv.Atoi(fields[2])
		requireCLI(t, err)
		if pid < 2 {
			t.Fatalf("invalid owned pane PID %d", pid)
		}
		if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && err != syscall.ESRCH {
			t.Fatal(err)
		}
		found = true
		break
	}
	if !found {
		t.Fatal("isolated role pane missing")
	}
	for {
		check := exec.CommandContext(f.ctx, "tmux", "-S", f.tmux, "display-message", "-p", "-t", "=agt:=worker", "#{pane_dead}")
		result, err := check.Output()
		requireCLI(t, err)
		if strings.TrimSpace(string(result)) == "1" {
			break
		}
		select {
		case <-f.ctx.Done():
			t.Fatal("isolated pane did not exit")
		case <-time.After(20 * time.Millisecond):
		}
	}
	f.cli(t, "up")
	if got := f.workerSlot(t); got != strings.Replace(beforeDead, "1/1/3", "1/1/4", 1) {
		t.Fatalf("dead pane moved: %s -> %s", beforeDead, got)
	}
	requireCLIText(t, f.get(t, "/roles/1"), `"current_generation":4`)
	requireCLIText(t, f.get(t, "/events?limit=100"), "verified prior native instance lost")
}

func TestAGTManagedPolicyAndWorktreeAcrossRecycle(t *testing.T) {
	f := newCLIFixture(t)
	root := filepath.Join(f.dir, "work")
	git := func(args ...string) {
		t.Helper()
		command := exec.CommandContext(f.ctx, "git", append([]string{"-C", root}, args...)...)
		if raw, err := command.CombinedOutput(); err != nil {
			t.Fatalf("git %q: %v %s", args, err, raw)
		}
	}
	git("init", "-b", "main")
	git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.com", "commit", "--allow-empty", "-m", "fixture")
	source := filepath.Join(root, "policy.md")
	requireCLI(t, os.WriteFile(source, []byte("first constraint"), 0600))
	index := filepath.Join(f.dir, "native-cwd")
	settings := map[string]any{"key": "integration", "root_path": root, "policy_files": []string{"policy.md"},
		"roles": []any{map[string]any{"name": "worker", "cli": "claude", "program": filepath.Join(f.dir, "bin", "claude"),
			"worktree_repo": ".", "env": map[string]string{"BOOT_CWD_FILE": index}}}}
	raw, err := json.Marshal(settings)
	requireCLI(t, err)
	requireCLI(t, os.WriteFile(filepath.Join(f.dir, "workspace.json"), raw, 0600))
	up := append(append([]string(nil), f.globalArgs[:len(f.globalArgs)-2]...), "up")
	if out, err := f.invoke("agt", "", nil, up...); err != nil {
		t.Fatalf("launch: %v %s", err, out)
	}
	read := func() hub.CurrentInstance {
		t.Helper()
		var instance hub.CurrentInstance
		requireCLI(t, json.Unmarshal([]byte(f.get(t, "/roles/1/instances/current")), &instance))
		return instance
	}
	first := read()
	if first.Launch.Worktree == nil || first.Launch.Policy == nil {
		t.Fatalf("missing launch metadata: %+v", first)
	}
	if first.Launch.CWD == root || first.Launch.CWD != first.Launch.Worktree.Path {
		t.Fatalf("unexpected managed cwd: %+v", first.Launch)
	}
	for {
		cwd, err := os.ReadFile(index)
		if err == nil && strings.TrimSpace(string(cwd)) == first.Launch.CWD {
			break
		}
		select {
		case <-f.ctx.Done():
			t.Fatalf("native cwd = %q %v", cwd, err)
		case <-time.After(10 * time.Millisecond):
		}
	}
	old, err := os.ReadFile(first.Launch.Policy.Entry)
	requireCLI(t, err)
	requireCLIText(t, string(old), "first constraint")
	requireCLI(t, os.WriteFile(source, []byte("second constraint"), 0600))
	out, err := f.invoke("agt", "", nil, append(f.globalArgs, "doctor")...)
	if err == nil || !strings.Contains(out, "workspace policy differs") {
		t.Fatalf("doctor did not report drift: %v %s", err, out)
	}
	f.hook(t, 1, "Stop", `{"session_id":"workflow-1","hook_event_name":"Stop","stop_hook_active":true}`)
	f.cli(t, "recycle", "--role", "1")
	next := read()
	if next.Generation != 2 || next.Launch.CWD != first.Launch.CWD || next.Launch.Policy == nil ||
		next.Launch.Policy.SHA256 == first.Launch.Policy.SHA256 || next.Launch.Policy.Entry == first.Launch.Policy.Entry {
		t.Fatalf("recycle metadata mismatch: %+v", next)
	}
	rules, err := os.ReadFile(next.Launch.Policy.Entry)
	requireCLI(t, err)
	requireCLIText(t, string(rules), "second constraint")
	preserved, err := os.ReadFile(first.Launch.Policy.Entry)
	requireCLI(t, err)
	if !bytes.Equal(preserved, old) {
		t.Fatal("previous managed policy changed")
	}
}

func TestAGTDownStopsEmptyLiveHub(t *testing.T) {
	f := newCLIFixture(t)
	path := filepath.Join(f.dir, "workspace.json")
	config, err := readWorkspaceConfig(path)
	requireCLI(t, err)
	config.Roles = nil
	raw, err := json.Marshal(config)
	requireCLI(t, err)
	requireCLI(t, os.WriteFile(path, raw, 0600))
	out, err := f.invoke("agt", "", nil, append(append([]string(nil), f.globalArgs[:len(f.globalArgs)-2]...), "up")...)
	if err != nil {
		t.Fatalf("up: %v %s", err, out)
	}
	f.api(t, http.MethodDelete, "/v1/workspaces/1", nil)
	requireCLIText(t, f.cli(t, "down"), "hub: stopped")
}

func TestAGTTaskAmendReassignsClaimedTaskAsOperator(t *testing.T) {
	f := newCLIFixture(t)
	out, err := f.invoke("agt", "", nil, append(append([]string(nil), f.globalArgs[:len(f.globalArgs)-2]...), "up")...)
	if err != nil {
		t.Fatalf("up: %v %s", err, out)
	}
	next := cliID(t, f.api(t, http.MethodPost, "/v1/workspaces/1/roles", strings.NewReader(`{"name":"next","cli":"fixture"}`)))
	id := cliID(t, f.api(t, http.MethodPost, "/v1/workspaces/1/tasks", strings.NewReader(`{"owner_role_id":1,"handoff":{"title":"original","goal":"old goal","acceptance":"keep","unknown":{"n":9007199254740993}}}`)))
	f.mcp(t, 1, "task_claim", map[string]int64{"task_id": id, "contract_version": 1}, false)
	arguments := append(append([]string(nil), f.globalArgs...), "task", "amend", "--id", fmt.Sprint(id), "--version", "1", "--role", fmt.Sprint(next), "--goal", "new goal")
	out, err = f.invoke("agt", "", f.binding(1), arguments...)
	if err != nil {
		t.Fatalf("native-bound CLI did not submit an operator amendment: %v %s", err, out)
	}
	var amended hub.Task
	requireCLI(t, json.Unmarshal([]byte(f.get(t, fmt.Sprintf("/tasks/%d", id))), &amended))
	if amended.ContractVersion != 2 || amended.OwnerRoleID != next || amended.State != "open" || amended.ClaimGeneration.Valid || !strings.Contains(string(amended.Handoff), "9007199254740993") || !strings.Contains(string(amended.Handoff), "new goal") {
		t.Fatal(amended)
	}
	requireCLIText(t, f.mcp(t, 1, "task_deliver", map[string]any{"task_id": id, "contract_version": 1, "evidence": "stale"}, true), `"status":409`)
	f.api(t, http.MethodPost, fmt.Sprintf("/v1/workspaces/1/roles/%d/instances/register", next), strings.NewReader(`{"adapter":"fixture"}`))
	f.api(t, http.MethodPost, fmt.Sprintf("/v1/workspaces/1/tasks/%d/claim", id), strings.NewReader(fmt.Sprintf(`{"role_id":%d,"generation":1,"contract_version":2}`, next)))
	arguments = append(append([]string(nil), f.globalArgs...), "task", "amend", "--id", fmt.Sprint(id), "--version", "2", "--title=")
	out, err = f.invoke("agt", "", f.binding(1), arguments...)
	if err != nil {
		t.Fatalf("same-owner amendment: %v %s", err, out)
	}
	requireCLI(t, json.Unmarshal([]byte(f.get(t, fmt.Sprintf("/tasks/%d", id))), &amended))
	if amended.ContractVersion != 3 || amended.OwnerRoleID != next || amended.State != "claimed" || !amended.ClaimGeneration.Valid || !strings.Contains(string(amended.Handoff), `"title":""`) || !strings.Contains(string(amended.Handoff), "9007199254740993") {
		t.Fatal(amended)
	}
	f.api(t, http.MethodPost, fmt.Sprintf("/v1/workspaces/1/tasks/%d/deliver", id), strings.NewReader(fmt.Sprintf(`{"role_id":%d,"generation":1,"contract_version":3,"evidence":"new artifact"}`, next)))
}

func TestAGTRecycleResumeStopsOldAndRecoversPending(t *testing.T) {
	f := newCLIFixture(t)
	out, err := f.invoke("agt", "", nil, append(append([]string(nil), f.globalArgs[:len(f.globalArgs)-2]...), "up")...)
	if err != nil {
		t.Fatal(err, out)
	}
	read := func() hub.CurrentInstance {
		t.Helper()
		var current hub.CurrentInstance
		requireCLI(t, json.Unmarshal([]byte(f.get(t, "/roles/1/instances/current")), &current))
		return current
	}
	first := read()
	firstSlot := f.workerSlot(t)
	idle := func(generation int) {
		t.Helper()
		f.hook(t, generation, "Stop", fmt.Sprintf(`{"session_id":%q,"hook_event_name":"Stop","stop_hook_active":true}`, first.CLISession))
	}
	idle(1)
	boot := filepath.Join(f.dir, "boot.log")
	writeTestRole(t, f.dir, "claude", []string{"latest-arg"}, map[string]string{"BOOT_LOG": boot})
	f.cli(t, "recycle", "--role", "worker", "--resume")
	next := read()
	if next.Generation != 2 || next.CLISession != first.CLISession || next.Launch.ResumeSession != first.CLISession || next.Pane != first.Pane || f.workerSlot(t) != strings.Replace(firstSlot, "1/1/1", "1/1/2", 1) {
		t.Fatalf("resume %s -> %s; gen=%d pane=%s session=%s resume=%s", firstSlot, f.workerSlot(t), next.Generation, next.Pane, next.CLISession, next.Launch.ResumeSession)
	}
	var raw []byte
	for {
		raw, err = os.ReadFile(boot)
		if err == nil {
			break
		}
		select {
		case <-f.ctx.Done():
			t.Fatal(err)
		case <-time.After(20 * time.Millisecond):
		}
	}
	requireCLIText(t, string(raw), "--resume "+first.CLISession)
	requireCLIText(t, string(raw), "latest-arg")
	// A CLI switch is rejected before stopping the existing native owner.
	writeTestRole(t, f.dir, "agy", nil, nil)
	out, err = f.invoke("agt", "", nil, append(f.globalArgs, "recycle", "--role", "1", "--resume")...)
	if err == nil || !strings.Contains(out, "match the current adapter") {
		t.Fatal(err, out)
	}
	if read().Status == "offline" {
		t.Fatal("CLI mismatch retired the current instance")
	}
	idle(2)
	writeTestRole(t, f.dir, "claude", nil, map[string]string{"FAIL_START": "1"})
	out, err = f.invoke("agt", "", nil, append(f.globalArgs, "recycle", "--role", "1", "--resume")...)
	if err == nil || read().Status != "offline" || read().Generation != 2 {
		t.Fatal(err, out, read())
	}
	writeTestRole(t, f.dir, "claude", nil, nil)
	f.cli(t, "recycle", "--role", "1", "--resume")
	if current := read(); current.Generation != 3 || current.CLISession != first.CLISession {
		t.Fatal(current)
	}
	// AGY resume can expose its owned empty composer without firing SessionStart.
	idle(3)
	writeTestRole(t, f.dir, "agy", nil, nil)
	f.cli(t, "recycle", "--role", "1")
	agy := read()
	out, err = f.invoke("agt", fmt.Sprintf(`{"conversationId":%q,"hookEventName":"Stop","fullyIdle":true,"continuationActive":true}`, agy.CLISession), f.binding(4), "hook", "agy", "--event", "Stop")
	requireCLI(t, err)
	// An actual ready record is authoritative, including empty or conflicting IDs.
	for _, session := range []string{"", "different-session"} {
		writeTestRole(t, f.dir, "agy", nil, map[string]string{"READY_SESSION_SET": "1", "READY_SESSION": session})
		out, err = f.invoke("agt", "", nil, append(f.globalArgs, "recycle", "--role", "1", "--resume")...)
		if err == nil || !strings.Contains(out, "resumed native session mismatch") {
			t.Fatal(err, out)
		}
		if current := read(); current.Generation != 4 || current.Status != "offline" {
			t.Fatal(current)
		}
	}
	writeTestRole(t, f.dir, "agy", nil, map[string]string{"DRAW_STARTUP": "1", "OMIT_STARTUP_BANNER": "1"})
	f.cli(t, "recycle", "--role", "1", "--resume")
	if current := read(); current.Generation != 5 || current.CLISession != agy.CLISession || current.Launch.ResumeSession != agy.CLISession {
		t.Fatal(current)
	}
	// With no native main UI yet, the existing three-second pending boundary remains.
	gate := filepath.Join(f.dir, "resume-gate")
	writeTestRole(t, f.dir, "agy", nil, map[string]string{"START_GATE": gate})
	for attempt := 0; attempt < 2; attempt++ {
		out, err = f.invoke("agt", "", nil, append(f.globalArgs, "recycle", "--role", "1", "--resume")...)
		if err == nil || !strings.Contains(out, "native startup pending") {
			t.Fatal(err, out)
		}
		if current := read(); current.Generation != 5 || current.Status != "offline" {
			t.Fatal(current)
		}
	}
	requireCLI(t, os.WriteFile(gate, nil, 0600))
	f.cli(t, "up")
	if current := read(); current.Generation != 6 || current.CLISession != agy.CLISession || current.Launch.ResumeSession != agy.CLISession {
		t.Fatal(current)
	}
	// Only the ordinary generation 3->4 recycle should have produced a history notice.
	var messages []hub.Message
	requireCLI(t, json.Unmarshal([]byte(f.get(t, "/roles/1/inbox?generation=6")), &messages))
	notices := 0
	for _, message := range messages {
		var payload struct{ Subject, Body string }
		requireCLI(t, json.Unmarshal(message.Payload, &payload))
		if strings.HasPrefix(payload.Subject, "换代交接：") {
			notices++
			requireCLIText(t, payload.Body, "旧代 generation 3")
			requireCLIText(t, payload.Body, "新代 generation 4")
		}
	}
	if notices != 1 {
		t.Fatalf("ordinary recycle notice count=%d", notices)
	}
}
