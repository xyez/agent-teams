package main

import (
	"agent-teams/internal/hub"
	"agent-teams/internal/store"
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
	"testing"
)

func TestWorkspaceConfigAcceptsTmuxSession(t *testing.T) {
	path := filepath.Join(t.TempDir(), "workspace.json")
	body, err := json.Marshal(map[string]any{"key": "test", "root_path": t.TempDir(), "tmux_session": "agt-custom"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readWorkspaceConfig(path); err != nil {
		t.Fatal(err)
	}
}

func TestLifecycleWorkspacePersistsSessionWithoutLosingSettings(t *testing.T) {
	for _, tc := range []struct {
		name    string
		config  workspaceConfig
		want    string
		wantPut bool
	}{
		{"no file preserves", workspaceConfig{}, "saved", false},
		{"custom update", workspaceConfig{Key: "test", Root: "/tmp", TmuxSession: "custom"}, "custom", true},
		{"file default resets", workspaceConfig{Key: "test", Root: "/tmp"}, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current := hub.Workspace{ID: 2, Key: "test", Root: "/tmp", Config: json.RawMessage(`{"tmux_session":"saved","policy_files":["rules.md"],"unknown":42}`)}
			var puts int
			a := app{client: &client{http: &http.Client{Transport: overviewTestTransport(func(r *http.Request) (*http.Response, error) {
				if r.Method == "GET" {
					body, _ := json.Marshal([]hub.Workspace{current})
					return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(body))}, nil
				}
				puts++
				if r.Method != "PUT" {
					t.Fatalf("unexpected %s", r.Method)
				}
				if err := json.NewDecoder(r.Body).Decode(&current); err != nil {
					t.Fatal(err)
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
			})}}}
			ws, err := a.lifecycleWorkspace(context.Background(), 2, tc.config, true)
			if err != nil {
				t.Fatal(err)
			}
			var values map[string]json.RawMessage
			if err := json.Unmarshal(ws.Config, &values); err != nil {
				t.Fatal(err)
			}
			var session string
			if err := json.Unmarshal(values["tmux_session"], &session); err != nil {
				t.Fatal(err)
			}
			if session != tc.want || string(values["policy_files"]) != `["rules.md"]` || string(values["unknown"]) != "42" || (puts > 0) != tc.wantPut {
				t.Fatalf("config %s puts=%d", ws.Config, puts)
			}
		})
	}
}

func TestOfflineDownReadsExistingDatabaseWithoutCreatingOne(t *testing.T) {
	dir := t.TempDir()
	a := app{db: filepath.Join(dir, "db"), socket: filepath.Join(dir, "hub.sock")}
	a.client = newClient(a.socket)
	defer a.client.http.CloseIdleConnections()
	if all, live, err := a.downWorkspaces(context.Background()); err != nil || live || len(all) != 0 {
		t.Fatalf("missing db: %+v %v %v", all, live, err)
	}
	if _, err := os.Stat(a.db); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("database created: %v", err)
	}
	db, err := store.Open(context.Background(), a.db)
	if err != nil {
		t.Fatal(err)
	}
	h := hub.New(db)
	_, err = h.CreateWorkspace(context.Background(), "test", dir, json.RawMessage(`{"tmux_session":"offline"}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	all, live, err := a.downWorkspaces(context.Background())
	if err != nil || live || len(all) != 1 || string(all[0].Config) != `{"tmux_session":"offline"}` {
		t.Fatalf("existing db: %+v %v %v", all, live, err)
	}
}

func TestControllerShutdownFiltersWorkspaceAndKeepsOtherHubUser(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	a := app{db: filepath.Join(dir, "db"), socket: "/expected/hub"}
	var calls [2]atomic.Int32
	var foreign atomic.Bool
	for i := range 2 {
		listener, err := net.Listen("unix", a.codexSocket(int64(i+1), 1, 1))
		if err != nil {
			t.Fatal(err)
		}
		server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/attach":
				owner := a.socket
				if i == 1 && foreign.Load() {
					owner = "/foreign/hub"
				}
				_ = json.NewEncoder(w).Encode(codexAttachment{Hub: owner})
			case "/down":
				calls[i].Add(1)
				fmt.Fprint(w, `{}`)
			default:
				t.Errorf("unexpected controller route %s", r.URL.Path)
			}
		})}
		go func() { _ = server.Serve(listener) }()
		t.Cleanup(func() { _ = server.Close() })
	}
	if err := a.stopCodexControllers(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if calls[0].Load() != 1 || calls[1].Load() != 0 {
		t.Fatalf("down calls %d %d", calls[0].Load(), calls[1].Load())
	}
	if active, err := a.otherWorkspaceActive(ctx, nil, 1); err != nil || !active {
		t.Fatalf("same hub controller not retained: %v %v", active, err)
	}
	foreign.Store(true)
	if active, err := a.otherWorkspaceActive(ctx, nil, 1); err != nil || active {
		t.Fatalf("foreign controller retained: %v %v", active, err)
	}
}

func TestAGTTwoWorkspaceSessionsShareHubWithoutInterference(t *testing.T) {
	f := newCLIFixture(t)
	firstPath := filepath.Join(f.dir, "workspace.json")
	config, err := readWorkspaceConfig(firstPath)
	requireCLI(t, err)
	config.TmuxSession = "team-first"
	raw, err := json.Marshal(config)
	requireCLI(t, err)
	requireCLI(t, os.WriteFile(firstPath, raw, 0600))
	upArgs := append(append([]string(nil), f.globalArgs[:len(f.globalArgs)-2]...), "up")
	out, err := f.invoke("agt", "", nil, upArgs...)
	requireCLI(t, err)
	requireCLIText(t, out, "a -t team-first")
	second := f
	second.globalArgs = append([]string(nil), f.globalArgs...)
	secondPath := filepath.Join(f.dir, "second.json")
	second.globalArgs[len(second.globalArgs)-3] = secondPath
	second.globalArgs[len(second.globalArgs)-1] = "2"
	config.Key = "second"
	config.Root = filepath.Join(f.dir, "work-second")
	config.TmuxSession = "team-second"
	requireCLI(t, os.Mkdir(config.Root, 0700))
	raw, err = json.Marshal(config)
	requireCLI(t, err)
	requireCLI(t, os.WriteFile(secondPath, raw, 0600))
	out, err = second.invoke("agt", "", nil, append(append([]string(nil), second.globalArgs[:len(second.globalArgs)-2]...), "up")...)
	if err != nil {
		t.Fatalf("second up: %v %s", err, out)
	}
	requireCLIText(t, out, "a -t team-second")
	runTmux := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(f.ctx, "tmux", append([]string{"-S", f.tmux}, args...)...)
		cmd.Dir, cmd.Env = f.dir, f.env
		raw, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("tmux %v: %v %s", args, err, raw)
		}
		return strings.TrimSpace(string(raw))
	}
	panes := func(session string) string {
		return runTmux("list-panes", "-s", "-t", "="+session+":", "-F", "#{pane_id} #{pane_pid} #{@agt_role} #{@agt_binding}")
	}
	secondPanes := panes("team-second")
	requireCLIText(t, secondPanes, "top workspace:2")
	requireCLIText(t, panes("team-first"), "top workspace:1")
	// Ignore source files after registration: all observers and runtime paths
	// must use the workspace settings persisted by the shared Hub.
	requireCLI(t, os.Remove(firstPath))
	requireCLI(t, os.Remove(secondPath))

	assertRefreshed := func(before, after string) {
		t.Helper()
		previous := strings.Split(before, "\n")
		current := strings.Split(after, "\n")
		if len(previous) != len(current) {
			t.Fatalf("panes changed %q -> %q", before, after)
		}
		for i, line := range previous {
			old, next := strings.Fields(line), strings.Fields(current[i])
			if len(old) != 4 || len(next) != 4 {
				t.Fatalf("invalid pane rows %q %q", line, current[i])
			}
			if old[2] == "top" {
				if old[0] != next[0] || old[1] == next[1] || old[2] != next[2] || old[3] != next[3] {
					t.Fatalf("top not respawned in place: %q -> %q", line, current[i])
				}
			} else if line != current[i] {
				t.Fatalf("role changed during refresh: %q -> %q", line, current[i])
			}
		}
	}
	firstBefore := panes("team-first")
	requireCLIText(t, f.cli(t, "refresh-overviews"), "workspace 2 overview refreshed")
	assertRefreshed(firstBefore, panes("team-first"))
	assertRefreshed(secondPanes, panes("team-second"))
	firstBefore = panes("team-first")
	secondPanes = panes("team-second")
	firstTop := runTmux("display-message", "-p", "-t", "=team-first:=top", "#{pane_id}")
	runTmux("set-option", "-w", "-t", firstTop, "@agt_binding", "workspace:999")
	out, err = f.invoke("agt", "", nil, append(f.globalArgs, "refresh-overviews")...)
	if err == nil || !strings.Contains(out, "workspace 1 overview") {
		t.Fatalf("foreign workspace binding refreshed: %v %s", err, out)
	}
	runTmux("set-option", "-w", "-t", firstTop, "@agt_binding", "workspace:1")
	if got := panes("team-first"); got != firstBefore {
		t.Fatalf("ambiguous top changed: %s -> %s", firstBefore, got)
	}
	assertRefreshed(secondPanes, panes("team-second"))
	secondPanes = panes("team-second")
	requireCLIText(t, f.cli(t, "top", "--once"), "integration")
	requireCLIText(t, second.cli(t, "top", "--once"), "second")
	requireCLIText(t, f.cli(t, "doctor"), "team-first:")
	requireCLIText(t, second.cli(t, "doctor"), "team-second:")
	f.hook(t, 1, "Stop", `{"session_id":"workflow-1","hook_event_name":"Stop","stop_hook_active":true}`)
	f.cli(t, "recycle", "--role", "1")
	requireCLIText(t, panes("team-first"), "w1-r1 1/1/2")
	if got := panes("team-second"); got != secondPanes {
		t.Fatalf("other workspace changed during recycle: %s -> %s", secondPanes, got)
	}
	// Adoption also links into the selected persisted session, not default agt.
	role := cliID(t, f.api(t, http.MethodPost, "/v1/workspaces/1/roles", strings.NewReader(`{"name":"native","cli":"agy"}`)))
	native := runTmux("new-session", "-dP", "-F", "#{pane_id}", "-s", "personal", "exec sleep 120")
	f.cli(t, "adopt", "--pane", native, "--role", fmt.Sprint(role))
	requireCLIText(t, panes("team-first"), native)
	// A registered but inactive workspace is not evidence to retain the Hub.
	f.api(t, http.MethodPost, "/v1/workspaces", strings.NewReader(fmt.Sprintf(`{"key":"inactive","root_path":%q,"config":{"tmux_session":"inactive"}}`, f.dir)))
	out = f.cli(t, "down")
	requireCLIText(t, out, "hub: retained for another running workspace")
	if got := panes("team-second"); got != secondPanes {
		t.Fatalf("other workspace changed during down: %s -> %s", secondPanes, got)
	}
	requireCLIText(t, second.cli(t, "top", "--once"), "second")
	if got := runTmux("list-panes", "-t", "=personal:", "-F", "#{pane_id}"); got != native {
		t.Fatalf("adopted native pane removed: %s", got)
	}
	out = second.cli(t, "down")
	requireCLIText(t, out, "hub: stopped")
	if strings.Contains(out, "retained") {
		t.Fatal(out)
	}
}

func TestAGTOfflineDownUsesPersistedCustomSession(t *testing.T) {
	f := newCLIFixture(t)
	path := filepath.Join(f.dir, "workspace.json")
	config, err := readWorkspaceConfig(path)
	requireCLI(t, err)
	config.TmuxSession = "offline-custom"
	raw, err := json.Marshal(config)
	requireCLI(t, err)
	requireCLI(t, os.WriteFile(path, raw, 0600))
	out, err := f.invoke("agt", "", nil, append(append([]string(nil), f.globalArgs[:len(f.globalArgs)-2]...), "up")...)
	if err != nil {
		t.Fatalf("up: %v %s", err, out)
	}
	requireCLI(t, os.Remove(path))
	a := app{db: filepath.Join(f.dir, "db"), socket: f.socket, out: io.Discard, client: newClient(f.socket)}
	defer a.client.http.CloseIdleConnections()
	requireCLI(t, a.shutdownHub(f.ctx))
	requireCLIText(t, f.cli(t, "down"), "hub: already stopped")
	cmd := exec.CommandContext(f.ctx, "tmux", "-S", f.tmux, "has-session", "-t", "=offline-custom")
	cmd.Env = f.env
	if raw, err := cmd.CombinedOutput(); err == nil {
		t.Fatalf("custom session survived offline down: %s", raw)
	}
}

func TestOtherWorkspacePaneEvidenceAndErrors(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "tmux")
	a := app{db: filepath.Join(dir, "db")}
	t.Setenv("PATH", dir)
	all := []hub.Workspace{{ID: 2, Root: dir, Config: json.RawMessage(`{"tmux_session":"other"}`)}}
	for _, tc := range []struct {
		name, generation, dead, owner string
		want                          bool
	}{
		{"live overview", "workspace:2", "0", a.db, true},
		{"live role", "2/3/1", "0", a.db, true},
		{"dead pane", "workspace:2", "1", a.db, false},
		{"foreign workspace", "workspace:3", "0", a.db, false},
		{"foreign owner", "workspace:2", "0", "/foreign/db", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := fmt.Sprintf("other\ttop\t@1\t%%1\t%s\t123\ttop\t%s\t%s\t%%1\t\t900\n", tc.dead, tc.generation, tc.owner)
			requireCLI(t, os.WriteFile(script, []byte("#!/bin/sh\nprintf '%s' '"+row+"'\n"), 0700))
			active, err := a.otherWorkspaceActive(context.Background(), all, 1)
			if err != nil || active != tc.want {
				t.Fatalf("active=%v err=%v", active, err)
			}
		})
	}
	requireCLI(t, os.WriteFile(script, []byte("#!/bin/sh\necho 'Permission denied' >&2\nexit 1\n"), 0700))
	if _, err := a.otherWorkspaceActive(context.Background(), all, 1); err == nil {
		t.Fatal("ignored tmux query failure")
	}
}

func TestDefaultSessionDoesNotRewriteUnchangedWorkspaceConfig(t *testing.T) {
	config := json.RawMessage(`{"policy_files":["rules.md"]}`)
	var writes int
	a := app{client: &client{http: &http.Client{Transport: overviewTestTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method != "GET" {
			writes++
		}
		raw, _ := json.Marshal([]hub.Workspace{{ID: 1, Key: "test", Root: "/tmp", Config: config}})
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(raw))}, nil
	})}}}
	ws, err := a.lifecycleWorkspace(context.Background(), 1, workspaceConfig{Key: "test", Root: "/tmp"}, true)
	if err != nil || writes != 0 || string(ws.Config) != string(config) {
		t.Fatalf("workspace %+v writes=%d err=%v", ws, writes, err)
	}
}
