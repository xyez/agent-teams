package adapter_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"agent-teams/internal/adapter"
	"agent-teams/internal/adapter/agy"
	"agent-teams/internal/adapter/claude"
	"agent-teams/internal/adapter/codex"
	"agent-teams/internal/hub"
	"agent-teams/internal/store"
)

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestManagedConfigs(t *testing.T) {
	dir := t.TempDir()
	home := filepath.Join(dir, "home")
	t.Setenv("HOME", home)
	nativeConfig := filepath.Join(home, ".gemini", "config")
	check(t, os.MkdirAll(nativeConfig, 0700))
	check(t, os.WriteFile(filepath.Join(nativeConfig, "hooks.json"), []byte(`{"user":{"Stop":[]}}`), 0600))
	check(t, os.WriteFile(filepath.Join(nativeConfig, "mcp_config.json"), []byte(`{"mcpServers":{"user":{"command":"/fixture/user"}}}`), 0600))
	spec := adapter.LaunchSpec{Binding: adapter.Binding{WorkspaceID: 1, RoleID: 2, Generation: 3, Socket: filepath.Join(dir, "hub")},
		ConfigDir: filepath.Join(dir, "settings"), WorkspaceDir: filepath.Join(dir, "repo"), HookProgram: "/fixture/agt binary", HookArgs: []string{"hook"}, MCPProgram: "/fixture/agt-mcp"}
	check(t, os.MkdirAll(spec.WorkspaceDir, 0700))
	c, err := claude.Configure(spec)
	check(t, err)
	spec.PolicyPath = filepath.Join(spec.ConfigDir, "GEMINI.md")
	g, err := agy.Configure(spec)
	check(t, err)
	if g.Program != "agy" || !reflect.DeepEqual(g.Args, []string{"--settings", filepath.Join(spec.ConfigDir, "agt-session-settings.json")}) ||
		g.Env["AGT_SESSION_POLICY"] != spec.PolicyPath {
		t.Fatalf("incorrect native AGY launch: %+v", g)
	}
	for _, fixture := range []struct {
		data           []byte
		prefix, suffix string
	}{{c.Files["settings.json"], "mcp__agt__", ""}, {g.Files["agt-session-settings.json"], "mcp(agt/", ")"}} {
		var settings struct {
			Permissions struct {
				Allow []string        `json:"allow"`
				Ask   json.RawMessage `json:"ask"`
			} `json:"permissions"`
		}
		check(t, json.Unmarshal(fixture.data, &settings))
		if fixture.prefix == "mcp__agt__" && settings.Permissions.Ask != nil {
			t.Fatalf("Claude managed permissions must not set ask: %s", settings.Permissions.Ask)
		}
		names := []string{fixture.prefix + "*" + fixture.suffix}
		if !reflect.DeepEqual(settings.Permissions.Allow, names) {
			t.Fatalf("incorrect permissions: %v", settings.Permissions.Allow)
		}
	}
	type mcpRegistry struct {
		Servers map[string]struct {
			Command string            `json:"command"`
			Env     map[string]string `json:"env"`
		} `json:"mcpServers"`
	}
	var claudeMCP mcpRegistry
	check(t, json.Unmarshal(c.Files["mcp.json"], &claudeMCP))
	if server := claudeMCP.Servers["agt"]; server.Command != spec.MCPProgram || !reflect.DeepEqual(server.Env, spec.Binding.Env()) {
		t.Fatalf("incorrect Claude MCP binding: %+v", server)
	}
	check(t, agy.InstallRegistry(home, spec.HookProgram, spec.MCPProgram))
	if len(g.Files) != 1 {
		t.Fatalf("AGY launch should only materialize its session settings: %+v", g.Files)
	}
	registeredMCP, err := os.ReadFile(filepath.Join(nativeConfig, "mcp_config.json"))
	check(t, err)
	var agyMCP mcpRegistry
	check(t, json.Unmarshal(registeredMCP, &agyMCP))
	if server := agyMCP.Servers["agt"]; server.Command != spec.MCPProgram || len(server.Env) != 0 ||
		agyMCP.Servers["user"].Command != "/fixture/user" {
		t.Fatalf("incorrect AGY MCP configuration: %+v", agyMCP.Servers)
	}
	nativeHooks, err := os.ReadFile(filepath.Join(nativeConfig, "hooks.json"))
	check(t, err)
	var groups map[string]map[string][]map[string]json.RawMessage
	check(t, json.Unmarshal(nativeHooks, &groups))
	if groups["user"] == nil {
		t.Fatal("native AGY hooks were discarded")
	}
	group := groups["agt"]
	if len(group["Stop"]) != 1 || group["Stop"][0]["command"] == nil || group["SessionStart"][0]["command"] == nil ||
		group["PreToolUse"][0]["hooks"] == nil {
		t.Fatalf("incorrect native hook shape: %s", nativeHooks)
	}
	workspaceHook := filepath.Join(spec.WorkspaceDir, ".agents", "hooks.json")
	check(t, os.MkdirAll(filepath.Dir(workspaceHook), 0700))
	check(t, os.WriteFile(workspaceHook, []byte(`{"agt":{"Stop":[]}}`), 0600))
	if _, err := agy.Configure(spec); err == nil {
		t.Fatal("allowed duplicate AGY registration")
	}
}

func TestNativeCallbackNormalization(t *testing.T) {
	for tool, kind := range map[string]string{"Bash": "command_confirmation", "Write": "file_confirmation", "AskUserQuestion": "question"} {
		raw := []byte(fmt.Sprintf(`{"session_id":"session","prompt_id":"turn","tool_name":%q,"tool_input":{"command":"private command","questions":[{"question":"Tea?"}]}}`, tool))
		cb, err := claude.Parse("PermissionRequest", raw)
		check(t, err)
		if cb.Prompt == nil || cb.Prompt.Kind != kind || !cb.Prompt.Inferred || cb.Status != "waiting" || bytes.Contains(cb.Prompt.Display, []byte("private command")) {
			t.Fatalf("unexpected native prompt: %+v", cb.Prompt)
		}
	}
	withoutID, err := agy.Parse("Stop", []byte(`{"conversationId":"conversation","executionNum":1,"fullyIdle":true,"continuationActive":false}`))
	check(t, err)
	withID, err := agy.Parse("Stop", []byte(`{"conversationId":"conversation","eventId":"native-id","fullyIdle":true,"continuationActive":false}`))
	check(t, err)
	if withoutID.EventID != "" || withID.EventID != "native-id" || !withoutID.FullyIdle {
		t.Fatalf("unexpected AGY native identity: %+v / %+v", withoutID, withID)
	}
	for name, reply := range map[string]any{"block": claude.Reply(adapter.Result{Continue: true}), "continue": agy.Reply(adapter.Result{Continue: true})} {
		value := reply.(map[string]string)
		if value["decision"] != name || value["reason"] != adapter.FixedReminder {
			t.Fatalf("unexpected continue: %v", value)
		}
	}
}

func TestFakeHook(t *testing.T) {
	vendor := os.Getenv("AGT_FAKE_VENDOR")
	if vendor == "" {
		return
	}
	binding, err := adapter.BindingFromEnv()
	check(t, err)
	r, err := io.ReadAll(os.Stdin)
	check(t, err)
	event := os.Getenv("AGT_FAKE_EVENT")
	var cb adapter.Callback
	switch vendor {
	case "agy":
		cb, err = agy.Parse(event, r)
	case "claude":
		cb, err = claude.Parse(event, r)
	default:
		err = fmt.Errorf("unexpected fake vendor %s", vendor)
	}
	check(t, err)
	client := adapter.NewClient(binding)
	defer client.Close()
	out, err := client.Apply(context.Background(), cb)
	if err != nil {
		var failure *adapter.HTTPError
		if !errors.As(err, &failure) {
			t.Fatal(err)
		}
		check(t, json.NewEncoder(os.Stdout).Encode(map[string]int{"http_error": failure.Status}))
	} else {
		check(t, json.NewEncoder(os.Stdout).Encode(out))
	}
	os.Exit(0)
}

type hookResult struct {
	adapter.Result
	HTTPError int `json:"http_error"`
}

func fake(t *testing.T, b adapter.Binding, vendor, event, payload string) hookResult {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestFakeHook$")
	cmd.Env = append(os.Environ(), "AGT_FAKE_VENDOR="+vendor, "AGT_FAKE_EVENT="+event)
	for k, v := range b.Env() {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	cmd.Stdin = strings.NewReader(payload)
	raw, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("fake hook %s/%s: %v\n%s", vendor, event, err, raw)
	}
	var r hookResult
	check(t, json.Unmarshal(raw, &r))
	return r
}
func TestCallbacksOnUnixHub(t *testing.T) {
	dir, err := os.MkdirTemp(os.Getenv("TMPDIR"), "hook-")
	check(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path, socket := filepath.Join(dir, "db"), filepath.Join(dir, "s")
	ctx, cancel := context.WithCancel(context.Background())
	s, err := store.Open(ctx, path)
	check(t, err)
	h := hub.New(s)
	ws, err := h.CreateWorkspace(ctx, "test", dir, nil)
	check(t, err)
	roles := map[string]hub.Actor{}
	for _, vendor := range []string{"agy", "claude", "codex"} {
		id, err := h.CreateRole(ctx, ws, vendor, vendor, "")
		check(t, err)
		actor, err := h.Activate(ctx, hub.Actor{WorkspaceID: ws, RoleID: id}, hub.InstanceSpec{Adapter: vendor, Status: "unknown"}, nil)
		check(t, err)
		roles[vendor] = actor
	}
	agyRole := roles["agy"]
	_, err = h.Send(ctx, hub.Actor{WorkspaceID: ws}, hub.MessageSpec{Key: "one", RecipientRoleID: agyRole.RoleID})
	check(t, err)
	second, err := h.Send(ctx, hub.Actor{WorkspaceID: ws}, hub.MessageSpec{Key: "two", RecipientRoleID: agyRole.RoleID})
	check(t, err)
	check(t, s.Close())
	done := make(chan error, 1)
	go func() { done <- hub.Serve(ctx, hub.ServerConfig{Database: path, Socket: socket}) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(5 * time.Second):
			t.Error("hub did not stop")
		}
	})
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}
	httpClient := &http.Client{Transport: transport, Timeout: 2 * time.Second}
	defer transport.CloseIdleConnections()
	ready := false
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); {
		res, err := httpClient.Get("http://agt/healthz")
		if err == nil {
			res.Body.Close()
			ready = res.StatusCode == 200
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !ready {
		t.Fatal("hub did not listen")
	}
	binding := func(vendor string) adapter.Binding {
		a := roles[vendor]
		return adapter.Binding{WorkspaceID: ws, RoleID: a.RoleID, Generation: a.Generation, Socket: socket}
	}
	agyBinding := binding("agy")
	fake(t, agyBinding, "agy", "SessionStart", `{"conversationId":"a","event_id":"a-start"}`)
	stop := `{"conversationId":"a","event_id":"a-stop","fullyIdle":true,"continuationActive":false}`
	if r := fake(t, agyBinding, "agy", "Stop", stop); !r.Continue || r.Status != "busy" {
		t.Fatalf("missing continuation: %+v", r)
	}
	if r := fake(t, agyBinding, "agy", "Stop", stop); !r.Duplicate || r.Continue {
		t.Fatalf("duplicate continuation: %+v", r)
	}
	if r := fake(t, agyBinding, "agy", "Stop", strings.Replace(stop, "true", "false", 1)); r.HTTPError != 409 {
		t.Fatalf("event collision: %+v", r)
	}
	callHTTP(t, httpClient, fmt.Sprintf("/v1/workspaces/%d/messages/ack", ws),
		map[string]any{"role_id": agyRole.RoleID, "generation": 1, "ids": []int64{second}}, 200)
	if r := fake(t, agyBinding, "agy", "Stop", strings.Replace(stop, "a-stop", "later-stop", 1)); r.Continue {
		t.Fatalf("same batch repeated: %+v", r)
	}
	if r := fake(t, agyBinding, "agy", "Stop", `{"conversationId":"a","event_id":"idle-marker","fullyIdle":false,"continuationActive":false}`); r.Status == "idle" {
		t.Fatalf("AGY Stop without fullyIdle became idle: %+v", r)
	}
	// The counters are scoped to their native turn. The next user turn can
	// produce the same Stop payload after more messages have arrived.
	turnStop := `{"conversationId":"a","executionNum":1,"fullyIdle":true,"continuationActive":false}`
	pathInbox := fmt.Sprintf("/v1/workspaces/%d/messages", ws)
	for _, key := range []string{"new-turn-one", "new-turn-two"} {
		request, err := http.NewRequest(http.MethodPost, "http://agt"+pathInbox,
			strings.NewReader(fmt.Sprintf(`{"recipient_role_id":%d}`, agyRole.RoleID)))
		check(t, err)
		request.Header.Set("Idempotency-Key", key)
		res, err := httpClient.Do(request)
		check(t, err)
		res.Body.Close()
		if res.StatusCode != http.StatusCreated {
			t.Fatalf("queue next turn: HTTP %d", res.StatusCode)
		}
		if r := fake(t, agyBinding, "agy", "Stop", turnStop); !r.Continue || r.Duplicate {
			t.Errorf("new independent AGY turn lost: %+v", r)
		}
		if r := fake(t, agyBinding, "agy", "Stop", turnStop); r.Continue {
			t.Errorf("same batch continued twice: %+v", r)
		}
	}
	if r := fake(t, agyBinding, "agy", "Stop", stop); !r.Duplicate || r.Continue {
		t.Errorf("old native id was not deduplicated: %+v", r)
	}
	claudeBinding := binding("claude")
	fake(t, claudeBinding, "claude", "SessionStart", `{"session_id":"c"}`)
	permission := fake(t, claudeBinding, "claude", "PermissionRequest", `{"session_id":"c","prompt_id":"turn","tool_name":"Bash","tool_input":{"command":"secret"}}`)
	if permission.Status != "waiting" || permission.PromptID < 1 {
		t.Fatalf("native prompt missing: %+v", permission)
	}
	callHTTP(t, httpClient, fmt.Sprintf("/v1/workspaces/%d/prompts/%d/answer", ws, permission.PromptID),
		map[string]any{"role_id": claudeBinding.RoleID, "generation": 1, "origin": "user", "answer": "allow"}, 409)
	callHTTP(t, httpClient, fmt.Sprintf("/v1/workspaces/%d/prompts/%d/resolve", ws, permission.PromptID),
		map[string]any{"role_id": claudeBinding.RoleID, "generation": 1, "evidence": "arbitrary text"}, 404)
	final := fake(t, claudeBinding, "claude", "Stop", `{"session_id":"c","prompt_id":"turn","stop_hook_active":false}`)
	if final.Status != "idle" || final.Continue {
		t.Fatalf("final Stop did not release stale terminal prompt: %+v", final)
	}
	sample := fake(t, claudeBinding, "claude", "StatusLine", `{"session_id":"c","context_window":{"used_percentage":12.5,"total_input_tokens":50,"context_window_size":400}}`)
	if sample.Status != "idle" {
		t.Fatalf("status line altered lifecycle: %+v", sample)
	}
	callHTTP(t, httpClient, fmt.Sprintf("/v1/workspaces/%d/roles/%d/instances/activate", ws, claudeBinding.RoleID),
		map[string]any{"adapter": "claude", "generation": 1, "handoff": map[string]any{}}, 201)
	if stale := fake(t, claudeBinding, "claude", "Stop", `{"session_id":"c","prompt_id":"turn","stop_hook_active":true}`); stale.HTTPError != 409 {
		t.Fatalf("old generation not fenced: %+v", stale)
	}
	codex := adapter.NewClient(binding("codex"))
	defer codex.Close()
	notice, err := codex.Apply(ctx, adapter.Callback{Adapter: "codex", Event: "Notify", EventID: "notify", Status: "idle", SessionID: "thread"})
	check(t, err)
	if notice.Status == "idle" {
		t.Fatal("Codex notify falsely established idle")
	}
	native, err := codex.Apply(ctx, adapter.Callback{Adapter: "codex", Event: "NativeIdle", EventID: "idle", Status: "idle", SessionID: "thread"})
	check(t, err)
	if native.Status != "idle" {
		t.Fatalf("combined Codex idle evidence lost: %+v", native)
	}
	opened, err := codex.Apply(ctx, adapter.Callback{Adapter: "codex", Event: "NativePrompt", SessionID: "thread",
		PromptReplyEnabled: true, Prompt: &adapter.Prompt{NativeScope: "connection", NativeID: "request", Kind: "question"}})
	check(t, err)
	for _, scope := range []string{"foreign-connection", "connection"} {
		_, err := codex.Apply(ctx, adapter.Callback{Adapter: "codex", Event: "NativePromptResolved", SessionID: "thread",
			PromptResolved: &adapter.PromptResolution{NativeScope: scope, NativeID: "request", Evidence: "serverRequest/resolved"}})
		check(t, err)
		if scope == "foreign-connection" {
			list, err := httpClient.Get(fmt.Sprintf("http://agt/v1/workspaces/%d/roles/%d/prompts?generation=1", ws, roles["codex"].RoleID))
			check(t, err)
			var prompts []hub.Prompt
			check(t, json.NewDecoder(list.Body).Decode(&prompts))
			list.Body.Close()
			if len(prompts) != 1 || prompts[0].ID != opened.PromptID || prompts[0].State != "open" {
				t.Fatalf("foreign native scope changed pending prompt: %+v", prompts)
			}
		}
	}
	dsn := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro"}
	db, err := sql.Open("sqlite", dsn.String())
	check(t, err)
	defer db.Close()
	var capabilities string
	var percentage float64
	check(t, db.QueryRowContext(ctx, "SELECT capabilities_json,context_value FROM instances WHERE role_id=? AND generation=1", claudeBinding.RoleID).Scan(&capabilities, &percentage))
	if !strings.Contains(capabilities, `"cross_endpoint_prompt_answer","status":"unverified"`) || percentage != 12.5 {
		t.Fatalf("capabilities/context not persisted: %s %f", capabilities, percentage)
	}
	var staleStatus string
	check(t, db.QueryRowContext(ctx, "SELECT state FROM pending_prompts WHERE id=?", permission.PromptID).Scan(&staleStatus))
	if staleStatus != "stale" {
		t.Fatalf("native terminal prompt falsely resolved: %s", staleStatus)
	}
	var resolvedStatus string
	check(t, db.QueryRowContext(ctx, "SELECT state FROM pending_prompts WHERE id=?", opened.PromptID).Scan(&resolvedStatus))
	if resolvedStatus != "resolved" {
		t.Fatalf("matching native confirmation did not resolve: %s", resolvedStatus)
	}
	var unkeyed int
	check(t, db.QueryRowContext(ctx, "SELECT count(*) FROM events WHERE role_id=? AND type='instance.callback' AND json_extract(data_json,'$.event_id_missing')=1", agyBinding.RoleID).Scan(&unkeyed))
	if unkeyed != 4 {
		t.Fatalf("unkeyed callbacks missing audit marker: count=%d", unkeyed)
	}
	var agyAudits int
	check(t, db.QueryRowContext(ctx, "SELECT count(*) FROM events WHERE role_id=? AND type='instance.callback'", agyBinding.RoleID).Scan(&agyAudits))
	if agyAudits != 8 {
		t.Fatalf("duplicate callback events: count=%d", agyAudits)
	}
}

func callHTTP(t *testing.T, client *http.Client, path string, payload any, status int) {
	t.Helper()
	p, err := json.Marshal(payload)
	check(t, err)
	response, err := client.Post("http://agt"+path, "application/json", bytes.NewReader(p))
	check(t, err)
	defer response.Body.Close()
	if response.StatusCode != status {
		raw, _ := io.ReadAll(response.Body)
		t.Fatalf("status=%d want=%d: %s", response.StatusCode, status, raw)
	}
}

func TestServerScopedManagedToolPermissions(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	spec := adapter.LaunchSpec{Binding: adapter.Binding{WorkspaceID: 1, RoleID: 2, Generation: 3, Socket: filepath.Join(dir, "hub")}, ConfigDir: dir, WorkspaceDir: dir, HookProgram: "/agt", MCPProgram: "/agt-mcp"}
	for _, commander := range []bool{false, true} {
		spec.Commander = commander
		for name, configure := range map[string]func(adapter.LaunchSpec) (adapter.Managed, error){"claude": claude.Configure, "agy": agy.Configure, "codex": (codex.Hooks{}).Configure} {
			managed, err := configure(spec)
			check(t, err)
			if name == "codex" {
				raw := strings.Join(managed.Args, " ")
				if strings.Contains(raw, "enabled_tools") || !strings.Contains(raw, "default_tools_approval_mode=\"approve\"") {
					t.Fatal(raw)
				}
				continue
			}
			file, want := "settings.json", "mcp__agt__*"
			if name == "agy" {
				file, want = "agt-session-settings.json", "mcp(agt/*)"
			}
			var settings struct{ Permissions struct{ Allow []string } }
			check(t, json.Unmarshal(managed.Files[file], &settings))
			if !reflect.DeepEqual(settings.Permissions.Allow, []string{want}) {
				t.Fatalf("%s commander=%t allow=%v", name, commander, settings.Permissions.Allow)
			}
		}
	}
}

func TestManagedResumeSessionArguments(t *testing.T) {
	for _, vendor := range []string{"agy", "claude"} {
		t.Run(vendor, func(t *testing.T) {
			spec := adapter.LaunchSpec{Binding: adapter.Binding{WorkspaceID: 1, RoleID: 2, Generation: 3, Socket: "/tmp/hub.sock"}, ConfigDir: t.TempDir(), WorkspaceDir: t.TempDir(), HookProgram: "agt", MCPProgram: "agt-mcp", ResumeSession: "existing-session"}
			var hooks adapter.NativeHooks
			if vendor == "agy" {
				hooks = agy.Hooks{}
			} else {
				hooks = claude.Hooks{}
			}
			managed, err := hooks.Configure(spec)
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for i, arg := range managed.Args {
				if arg == "--resume" && i+1 < len(managed.Args) && managed.Args[i+1] == spec.ResumeSession {
					found = true
				}
			}
			if !found {
				t.Fatal(managed.Args)
			}
		})
	}
}

func TestManagedToolProfiles(t *testing.T) {
	t.Setenv("AGT_TOOL_PROFILE", "orchestrator")
	for _, profile := range []string{"", "worker", "orchestrator"} {
		for _, vendor := range []string{"agy", "claude", "codex"} {
			t.Run(vendor+"/"+profile, func(t *testing.T) {
				spec := adapter.LaunchSpec{ToolProfile: profile, Binding: adapter.Binding{WorkspaceID: 1, RoleID: 2, Generation: 3, Socket: "/tmp/hub.sock"}, ConfigDir: t.TempDir(), WorkspaceDir: t.TempDir(), HookProgram: "agt", MCPProgram: "agt-mcp"}
				var hooks adapter.NativeHooks
				switch vendor {
				case "agy":
					hooks = agy.Hooks{}
				case "claude":
					hooks = claude.Hooks{}
				case "codex":
					hooks = codex.Hooks{}
				}
				managed, err := hooks.Configure(spec)
				if err != nil {
					t.Fatal(err)
				}
				if vendor == "agy" {
					if got, ok := managed.Env["AGT_TOOL_PROFILE"]; !ok || got != profile {
						t.Fatal(managed.Env)
					}
				}
				var want []string
				if profile == "orchestrator" {
					switch vendor {
					case "claude":
						want = []string{"--disallowedTools", "Write,Edit,NotebookEdit"}
					case "codex":
						want = []string{"-c", `sandbox_mode="read-only"`}
					}
				}
				if !slices.Equal(managed.FinalArgs, want) {
					t.Fatal(managed.FinalArgs, want)
				}
			})
		}
	}
}
