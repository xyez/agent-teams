package codex

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-teams/internal/adapter"
	"github.com/gorilla/websocket"
)

const fixtureThread = "fixture-thread"

func params(value any) json.RawMessage {
	raw, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return raw
}

func nativeEvent(method, thread string, values map[string]any) wireMessage {
	values["threadId"] = thread
	return wireMessage{Method: method, Params: params(values)}
}

func nativeStatus(thread, status string) wireMessage {
	return nativeEvent("thread/status/changed", thread, map[string]any{"status": map[string]string{"type": status}})
}

func turnEvent(method, thread, turn, status string) wireMessage {
	return nativeEvent(method, thread, map[string]any{"turn": map[string]string{"id": turn, "status": status}})
}

func stopEvent(thread, turn, status string) wireMessage {
	return nativeEvent("hook/completed", thread, map[string]any{"turnId": turn,
		"run": map[string]string{"eventName": "stop", "status": status}})
}

func TestAppServerProcess(t *testing.T) {
	if os.Getenv("AGT_CODEX_FIXTURE") != "enabled" {
		return
	}
	if len(os.Args) < 3 || !slices.Equal(os.Args[len(os.Args)-3:len(os.Args)-1], []string{"app-server", "--listen"}) {
		t.Fatalf("wrong native app-server argv: %v", os.Args)
	}
	listen, err := url.Parse(os.Args[len(os.Args)-1])
	if err != nil || listen.Hostname() != "127.0.0.1" {
		t.Fatalf("nonloopback listener: %s", listen)
	}
	upgrader := websocket.Upgrader{}
	server := http.Server{Addr: listen.Host, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		var answer wireMessage
		var heldReply wireMessage
		var createCount int
		hold := false
		reject := false
		for {
			var request wireMessage
			if err := conn.ReadJSON(&request); err != nil {
				return
			}
			reply := wireMessage{ID: request.ID, Result: params(map[string]any{})}
			switch request.Method {
			case "initialize":
			case "initialized":
				continue
			case "thread/start", "thread/resume":
				thread := map[string]any{"id": fixtureThread}
				if path := os.Getenv("AGT_CODEX_FIXTURE_ROLLOUT"); path != "" {
					thread["path"] = path
				}
				if status := os.Getenv("AGT_CODEX_FIXTURE_THREAD_STATUS"); status != "" {
					thread["status"] = map[string]string{"type": status}
					thread["turns"] = []any{}
					if request.Method == "thread/resume" {
						thread["turns"] = []any{map[string]string{"id": "historic", "status": "completed"}}
					}
					if status == "active" {
						thread["turns"] = []any{map[string]string{"id": "current", "status": "inProgress"}}
					}
				}
				reply.Result = params(map[string]any{"thread": thread})
			case "thread/inject_items":
				var in struct {
					ThreadID string            `json:"threadId"`
					Items    []json.RawMessage `json:"items"`
				}
				_ = json.Unmarshal(request.Params, &in)
				path := os.Getenv("AGT_CODEX_FIXTURE_ROLLOUT")
				if path == "" || in.ThreadID != fixtureThread || len(in.Items) != 1 || !strings.Contains(string(in.Items[0]), "AGT managed session.") {
					reply.Error = &rpcError{Code: -32602, Message: "invalid rollout initialization"}
					break
				}
				f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
				if err != nil {
					reply.Error = &rpcError{Code: -32602, Message: err.Error()}
					break
				}
				_ = f.Close()
			case "turn/start":
				var input struct {
					ThreadID string              `json:"threadId"`
					Input    []map[string]string `json:"input"`
				}
				_ = json.Unmarshal(request.Params, &input)
				if input.ThreadID != fixtureThread || !reflect.DeepEqual(input.Input, []map[string]string{{"type": "text", "text": adapter.FixedReminder}}) {
					reply.Error = &rpcError{Code: -32602, Message: "reminder contract mismatch"}
					break
				}
				createCount++
				if reject {
					reject = false
					reply.Error = &rpcError{Code: -32000, Message: "fixture rejected this turn"}
					break
				}
				reply.Result = params(map[string]any{"turn": map[string]string{"id": "reminder-turn"}})
				if hold {
					heldReply = reply
					continue
				}
			case "fixture/events":
				var events []wireMessage
				if err := json.Unmarshal(request.Params, &events); err != nil {
					return
				}
				for _, event := range events {
					if err := conn.WriteJSON(event); err != nil {
						return
					}
				}
			case "fixture/reject":
				reject = true
			case "fixture/hold":
				hold = true
			case "fixture/release":
				if err := conn.WriteJSON(heldReply); err != nil {
					return
				}
			case "fixture/result":
				reply.Result = params(answer)
			case "fixture/count":
				reply.Result = params(createCount)
			case "":
				answer = request
				continue
			default:
				reply.Error = &rpcError{Code: -32601, Message: "unknown fixture request"}
			}
			if err := conn.WriteJSON(reply); err != nil {
				return
			}
		}
	})}
	if err = server.ListenAndServe(); err != nil {
		t.Fatal(err)
	}
}

func fixtureClient(t *testing.T, options Options) *Client {
	t.Helper()
	options.Server = Command{Executable: os.Args[0], Args: []string{"-test.run=^TestAppServerProcess$", "--"},
		Env: append([]string{"AGT_CODEX_FIXTURE=enabled"}, options.Server.Env...)}
	options.TUI = Command{Executable: "codex-wrapper", Args: []string{"account", "run", "test", "--env", "supp", "--"},
		Env: []string{"AGT_UI_FIXTURE=enabled"}}
	c, err := Start(context.Background(), options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c
}

func fixtureRPC(t *testing.T, c *Client, method string, input, output any) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := c.request(ctx, method, input, output); err != nil {
		t.Fatalf("%s: %v", method, err)
	}
}

func TestSameThreadReminderAndNativeObservations(t *testing.T) {
	var observed []adapter.Callback
	var mu sync.Mutex
	c := fixtureClient(t, Options{AllowNativeResponses: true, ObservationSink: func(_ context.Context, cb adapter.Callback) (adapter.Result, error) {
		mu.Lock()
		defer mu.Unlock()
		observed = append(observed, cb)
		return adapter.Result{}, nil
	}})
	tui := c.TUI()
	if tui.Executable != "codex-wrapper" || !slices.Equal(tui.Env, []string{"AGT_UI_FIXTURE=enabled"}) ||
		!reflect.DeepEqual(tui.Args, []string{"account", "run", "test", "--env", "supp", "--", "resume", "--remote", c.endpoint, fixtureThread}) {
		t.Fatalf("native TUI attachment mismatch: %#v", tui)
	}
	events := func(values ...wireMessage) { fixtureRPC(t, c, "fixture/events", values, nil) }
	status := func(want string) {
		t.Helper()
		if got := c.Snapshot().Status; got != want {
			t.Fatalf("status %s, want %s", got, want)
		}
	}
	c.Notify()
	status("unknown")
	if _, err := c.Remind(context.Background()); !errors.Is(err, ErrNotIdle) {
		t.Fatalf("notify permitted reminder: %v", err)
	}
	events(nativeStatus(fixtureThread, "idle"), turnEvent("turn/started", fixtureThread, "one", "inProgress"),
		stopEvent(fixtureThread, "one", "blocked"), nativeStatus(fixtureThread, "idle"),
		stopEvent("wrong-thread", "one", "completed"), stopEvent(fixtureThread, "old-turn", "completed"))
	c.Notify()
	status("busy")
	events(stopEvent(fixtureThread, "one", "completed"))
	status("busy")
	events(nativeStatus(fixtureThread, "idle"))
	status("busy")
	events(turnEvent("turn/completed", fixtureThread, "one", "completed"))
	status("idle")
	events(nativeEvent("thread/tokenUsage/updated", fixtureThread, map[string]any{
		"tokenUsage": map[string]any{"last": map[string]int64{"inputTokens": 23000, "totalTokens": 23462}, "modelContextWindow": 475000},
	}))
	usage := c.Snapshot().Usage
	if usage == nil || *usage.InputTokens != 23000 || *usage.TotalTokens != 23462 || *usage.ContextWindow != 475000 {
		t.Fatalf("wrong token details: %#v", usage)
	}

	turn, err := c.Remind(context.Background())
	if err != nil || turn != "reminder-turn" {
		t.Fatalf("reminder turn %q: %v", turn, err)
	}
	status("busy")
	prompt := nativeEvent("item/commandExecution/requestApproval", fixtureThread, map[string]any{"turnId": turn, "command": "printf fixture"})
	prompt.ID = params("native-id")
	events(prompt)
	status("waiting")
	pending := c.Snapshot().Pending
	if len(pending) != 1 || pending[0].Kind != "command" {
		t.Fatalf("pending prompt: %#v", pending)
	}
	foreign := pending[0]
	foreign.ConnectionID = "other"
	if err := c.ResolvePrompt(context.Background(), foreign, "decline", nil); err == nil {
		t.Fatal("resolved a foreign request")
	}
	if err := c.ResolvePrompt(context.Background(), pending[0], "acceptForSession", nil); err == nil {
		t.Fatal("accepted unscoped approval")
	}
	if err := c.ResolvePrompt(context.Background(), pending[0], "decline", nil); err != nil {
		t.Fatal(err)
	}
	var answer wireMessage
	fixtureRPC(t, c, "fixture/result", nil, &answer)
	if string(answer.ID) != string(prompt.ID) || string(answer.Result) != `{"decision":"decline"}` {
		t.Fatalf("native response: %+v", answer)
	}
	events(nativeEvent("serverRequest/resolved", fixtureThread, map[string]any{"requestId": "native-id"}))
	if len(c.Snapshot().Pending) != 0 {
		t.Fatal("native resolved request remained pending")
	}
	mu.Lock()
	defer mu.Unlock()
	var idle, usageSeen, promptSeen, resolved bool
	for _, cb := range observed {
		idle = idle || cb.Event == "NativeIdle" && cb.Status == "idle"
		usageSeen = usageSeen || cb.Context != nil && *cb.Context.InputTokens == 23000 && *cb.Context.TotalTokens == 23462
		promptSeen = promptSeen || cb.Prompt != nil && cb.Prompt.NativeID == string(prompt.ID)
		resolved = resolved || cb.PromptResolved != nil && cb.PromptResolved.NativeID == string(prompt.ID)
	}
	if !idle || !usageSeen || !promptSeen || !resolved {
		t.Fatalf("missing normalized callbacks: %t %t %t %t", idle, usageSeen, promptSeen, resolved)
	}
}

func TestStartupIdleAllowsFirstUnreadReminder(t *testing.T) {
	for _, tc := range []struct{ name, thread string }{
		{"new empty thread", ""},
		{"resumed idle thread with completed history", fixtureThread},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var observed []adapter.Callback
			var mu sync.Mutex
			c := fixtureClient(t, Options{ThreadID: tc.thread, Server: Command{Env: []string{"AGT_CODEX_FIXTURE_THREAD_STATUS=idle"}},
				ObservationSink: func(_ context.Context, cb adapter.Callback) (adapter.Result, error) {
					mu.Lock()
					defer mu.Unlock()
					observed = append(observed, cb)
					return adapter.Result{}, nil
				}})
			if snap := c.Snapshot(); snap.Status != "idle" || snap.ThreadID != fixtureThread || snap.TurnID != "" || len(snap.Pending) != 0 {
				t.Fatalf("expected native startup idle snapshot: %+v", snap)
			}
			mu.Lock()
			seen := slices.ContainsFunc(observed, func(cb adapter.Callback) bool {
				return cb.Event == "NativeIdle" && cb.Status == "idle" && cb.SessionID == fixtureThread
			})
			mu.Unlock()
			if !seen {
				t.Fatal("hub did not receive native startup idle")
			}
			turn, err := c.Remind(context.Background())
			if err != nil || turn != "reminder-turn" {
				t.Fatalf("first unread reminder = %q, %v", turn, err)
			}
			if _, err = c.Remind(context.Background()); !errors.Is(err, ErrNotIdle) {
				t.Fatalf("active first reminder allowed a second reminder: %v", err)
			}
		})
	}
}

func TestStartupActiveTurnStillRequiresCompletion(t *testing.T) {
	c := fixtureClient(t, Options{ThreadID: fixtureThread, Server: Command{Env: []string{"AGT_CODEX_FIXTURE_THREAD_STATUS=active"}}})
	if snap := c.Snapshot(); snap.Status != "busy" || snap.TurnID != "current" {
		t.Fatalf("expected resumed native turn: %+v", snap)
	}
	fixtureRPC(t, c, "fixture/events", []wireMessage{nativeStatus(fixtureThread, "idle")}, nil)
	if _, err := c.Remind(context.Background()); !errors.Is(err, ErrNotIdle) {
		t.Fatalf("idle notification without turn completion permitted reminder: %v", err)
	}
	fixtureRPC(t, c, "fixture/events", []wireMessage{stopEvent(fixtureThread, "current", "completed"), nativeStatus(fixtureThread, "idle"),
		turnEvent("turn/completed", fixtureThread, "current", "completed")}, nil)
	if _, err := c.Remind(context.Background()); err != nil {
		t.Fatalf("idle after complete resumed turn: %v", err)
	}
}

func TestCompletedTurnWithNativeIdleAllowsSecondReminder(t *testing.T) {
	for _, idleFirst := range []bool{false, true} {
		name := "completion before idle"
		if idleFirst {
			name = "idle before completion"
		}
		t.Run(name, func(t *testing.T) {
			t.Setenv("AGT_CODEX_FIXTURE_THREAD_STATUS", "idle")
			var published []adapter.Callback
			var mu sync.Mutex
			c := fixtureClient(t, Options{ObservationSink: func(_ context.Context, cb adapter.Callback) (adapter.Result, error) {
				mu.Lock()
				defer mu.Unlock()
				published = append(published, cb)
				return adapter.Result{}, nil
			}})
			first, err := c.Remind(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			events := func(messages ...wireMessage) { fixtureRPC(t, c, "fixture/events", messages, nil) }
			events(nativeStatus(fixtureThread, "active"), turnEvent("turn/started", fixtureThread, first, "inProgress"))
			c.Notify()
			idle := nativeStatus(fixtureThread, "idle")
			completed := turnEvent("turn/completed", fixtureThread, first, "completed")
			if idleFirst {
				events(idle)
			} else {
				events(completed)
				events(nativeStatus("foreign-thread", "idle"))
			}
			if _, err := c.Remind(context.Background()); !errors.Is(err, ErrNotIdle) {
				t.Fatalf("incomplete native evidence allowed another reminder: %v", err)
			}
			if idleFirst {
				events(completed)
			} else {
				events(idle)
			}
			if snap := c.Snapshot(); snap.Status != "idle" || snap.TurnID != first {
				t.Fatalf("second task's native idle missing: %+v", snap)
			}
			mu.Lock()
			idles := 0
			for _, cb := range published {
				if cb.Event == "NativeIdle" && cb.Status == "idle" && cb.SessionID == fixtureThread {
					idles++
				}
			}
			mu.Unlock()
			if idles != 2 {
				t.Fatalf("Hub received %d idle observations, want startup and completed-turn idle", idles)
			}
			if _, err := c.Remind(context.Background()); err != nil {
				t.Fatalf("second native reminder: %v", err)
			}
			var count int
			fixtureRPC(t, c, "fixture/count", nil, &count)
			if count != 2 {
				t.Fatalf("same thread accepted %d reminders, want 2", count)
			}
		})
	}
}

func TestUnfinishedStopOrWaitingCannotBecomeIdle(t *testing.T) {
	c := fixtureClient(t, Options{})
	const turn = "fixture-turn"
	events := func(messages ...wireMessage) { fixtureRPC(t, c, "fixture/events", messages, nil) }
	events(turnEvent("turn/started", fixtureThread, turn, "inProgress"),
		nativeEvent("hook/started", fixtureThread, map[string]any{"turnId": turn, "run": map[string]string{"eventName": "Stop", "status": "running"}}),
		turnEvent("turn/completed", fixtureThread, turn, "completed"), nativeStatus(fixtureThread, "idle"))
	if _, err := c.Remind(context.Background()); !errors.Is(err, ErrNotIdle) {
		t.Fatalf("running Stop allowed a new reminder: %v", err)
	}
	events(nativeEvent("thread/status/changed", fixtureThread, map[string]any{
		"status": map[string]any{"type": "active", "activeFlags": []string{"waitingOnApproval"}},
	}), stopEvent(fixtureThread, turn, "completed"))
	if snap := c.Snapshot(); snap.Status != "waiting" {
		t.Fatalf("Stop finished while native thread is waiting: %+v", snap)
	}
	if _, err := c.Remind(context.Background()); !errors.Is(err, ErrNotIdle) {
		t.Fatalf("native pending approval allowed a reminder: %v", err)
	}
	events(nativeStatus(fixtureThread, "idle"))
	if _, err := c.Remind(context.Background()); err != nil {
		t.Fatalf("idle after Stop and native waiting resolved: %v", err)
	}
}

func TestCompletedTurnKeepsNativeRequestUntilResolved(t *testing.T) {
	c := fixtureClient(t, Options{})
	const turn = "fixture-turn"
	events := func(messages ...wireMessage) { fixtureRPC(t, c, "fixture/events", messages, nil) }
	request := nativeEvent("item/commandExecution/requestApproval", fixtureThread, map[string]any{"turnId": turn})
	request.ID = json.RawMessage(`"pending-approval"`)
	events(turnEvent("turn/started", fixtureThread, turn, "inProgress"), request,
		turnEvent("turn/completed", fixtureThread, turn, "completed"), nativeStatus(fixtureThread, "idle"))
	if snap := c.Snapshot(); snap.Status != "waiting" || len(snap.Pending) != 1 {
		t.Fatalf("completion dropped an unresolved native request: %+v", snap)
	}
	events(nativeEvent("serverRequest/resolved", fixtureThread, map[string]any{"requestId": "pending-approval"}))
	if snap := c.Snapshot(); snap.Status != "idle" || len(snap.Pending) != 0 {
		t.Fatalf("matching native resolution did not release completion: %+v", snap)
	}
}

func TestOwnedTransportExitInvalidatesIdle(t *testing.T) {
	closed := make(chan struct{}, 1)
	c := fixtureClient(t, Options{ObservationSink: func(_ context.Context, cb adapter.Callback) (adapter.Result, error) {
		if cb.Event == "TransportClosed" && cb.Status == "unknown" {
			closed <- struct{}{}
		}
		return adapter.Result{}, nil
	}})
	fixtureRPC(t, c, "fixture/events", []wireMessage{
		turnEvent("turn/started", fixtureThread, "one", "inProgress"), stopEvent(fixtureThread, "one", "completed"),
		nativeStatus(fixtureThread, "idle"), turnEvent("turn/completed", fixtureThread, "one", "completed"),
	}, nil)
	if c.Snapshot().Status != "idle" {
		t.Fatal("expected observed idle")
	}
	if err := c.process.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("missing normalized transport close event")
	}
	if c.Snapshot().Status != "unknown" {
		t.Fatalf("closed transport still idle: %+v", c.Snapshot())
	}
}

func TestAmbiguousReminderTimeoutDoesNotReplay(t *testing.T) {
	c := fixtureClient(t, Options{ThreadID: fixtureThread})
	fixtureRPC(t, c, "fixture/events", []wireMessage{
		turnEvent("turn/started", fixtureThread, "one", "inProgress"), stopEvent(fixtureThread, "one", "completed"),
		nativeStatus(fixtureThread, "idle"), turnEvent("turn/completed", fixtureThread, "one", "completed"),
	}, nil)
	fixtureRPC(t, c, "fixture/hold", nil, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	if _, err := c.Remind(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("reminder not timed out: %v", err)
	}
	if _, err := c.Remind(context.Background()); !errors.Is(err, ErrNotIdle) {
		t.Fatalf("ambiguous reminder was replayable: %v", err)
	}
	var count int
	fixtureRPC(t, c, "fixture/count", nil, &count)
	if count != 1 {
		t.Fatalf("reminder write count %d", count)
	}
	c.Close()
	select {
	case <-c.processDone:
	default:
		t.Fatal("owned server not reaped")
	}
}

func TestNativeReminderRejectionCanBeRetried(t *testing.T) {
	t.Setenv("AGT_CODEX_FIXTURE_THREAD_STATUS", "idle")
	c := fixtureClient(t, Options{})
	fixtureRPC(t, c, "fixture/reject", nil, nil)
	if _, err := c.Remind(context.Background()); !errors.Is(err, ErrReminderRejected) {
		t.Fatalf("native rejection not distinguished: %v", err)
	}
	if turn, err := c.Remind(context.Background()); err != nil || turn != "reminder-turn" {
		t.Fatalf("rejected turn was not retryable: %q %v", turn, err)
	}
}

func TestTimedOutReminderUsesOnlyItsLateRPCReply(t *testing.T) {
	t.Setenv("AGT_CODEX_FIXTURE_THREAD_STATUS", "idle")
	c := fixtureClient(t, Options{})
	fixtureRPC(t, c, "fixture/hold", nil, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	if _, err := c.Remind(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("reminder result: %v", err)
	}
	if _, _, ok := c.ReconcileReminder(); ok {
		t.Fatal("accepted without a native reply")
	}
	fixtureRPC(t, c, "fixture/release", nil, nil)
	if turn, err, ok := c.ReconcileReminder(); !ok || err != nil || turn != "reminder-turn" {
		t.Fatalf("late reply: %q %v %t", turn, err, ok)
	}
	if _, err := c.Remind(context.Background()); !errors.Is(err, ErrNotIdle) {
		t.Fatalf("accepted turn was replayable: %v", err)
	}
}

func TestManagedHooksAndToolScope(t *testing.T) {
	hooks := Hooks{}
	spec := adapter.LaunchSpec{Binding: adapter.Binding{WorkspaceID: 1, RoleID: 2, Generation: 3, Socket: "/workspace/agt.sock"},
		ConfigDir: "/workspace/isolated-codex", WorkspaceDir: "/workspace", PolicyPath: "/workspace/policy.md", HookProgram: "/workspace/agt", MCPProgram: "/workspace/agt-mcp"}
	managed, err := hooks.Configure(spec)
	if err != nil {
		t.Fatal(err)
	}
	if managed.Files == nil {
		t.Fatal("managed files must be writable for launch context")
	}
	conf := strings.Join(managed.Args, " ")
	if strings.Contains(conf, "enabled_tools") {
		t.Fatalf("MCP tool names must stay Hub-owned: %s", conf)
	}
	if !strings.Contains(conf, "default_tools_approval_mode=\"approve\"") ||
		strings.Contains(conf, "approval_policy") || strings.Contains(conf, "sandbox_mode") ||
		managed.Env["CODEX_HOME"] != "" || managed.Env["CODEX_SQLITE_HOME"] != "" || managed.Env["AGT_HUB_SOCKET"] != spec.Binding.Socket {
		t.Fatalf("incorrect managed scope: %s", conf)
	}
	if strings.Contains(conf, "features.hooks") || strings.Contains(conf, "hooks.") || len(managed.Files) != 0 {
		t.Fatalf("managed command hooks must not be configured: %v %v", managed.Args, managed.Files)
	}
	if !strings.Contains(conf, "mcp_servers.agt=") || !strings.Contains(conf, "model_instructions_file="+quote(spec.PolicyPath)) {
		t.Fatalf("managed MCP or policy missing: %s", conf)
	}
	stop, err := hooks.Parse("Stop", []byte(`{"hook_event_name":"Stop","session_id":"one","turn_id":"two","stop_hook_active":true}`))
	if err != nil || !stop.Stop || !stop.ContinuationActive || stop.FullyIdle {
		t.Fatalf("unexpected Stop: %+v %v", stop, err)
	}
	notify, err := hooks.Parse("notify", []byte(`{"type":"agent-turn-complete","thread-id":"one","turn-id":"two"}`))
	if err != nil || notify.Status != "" || notify.FullyIdle || notify.Stop {
		t.Fatalf("notify alone set status: %+v %v", notify, err)
	}
	if reply := hooks.Reply(adapter.Result{Continue: true}); !reflect.DeepEqual(reply, map[string]string{"decision": "block", "reason": adapter.FixedReminder}) {
		t.Fatalf("unexpected native continuation reply: %#v", reply)
	}
}

func TestManagedBindingChangesAcrossRolesAndGenerations(t *testing.T) {
	spec := adapter.LaunchSpec{
		Binding:   adapter.Binding{WorkspaceID: 1, RoleID: 2, Generation: 3, Socket: "/workspace/agt.sock"},
		ConfigDir: "/workspace/instances/1/2/3", WorkspaceDir: "/workspace",
		HookProgram: "/workspace/bin/agt", HookArgs: []string{"hook"}, MCPProgram: "/workspace/bin/agt-mcp",
	}
	first, err := (Hooks{}).Configure(spec)
	if err != nil {
		t.Fatal(err)
	}
	spec.Binding = adapter.Binding{WorkspaceID: 2, RoleID: 4, Generation: 5, Socket: "/another/agt.sock"}
	spec.ConfigDir = "/another/instances/2/4/5"
	spec.WorkspaceDir = "/another"
	second, err := (Hooks{}).Configure(spec)
	if err != nil {
		t.Fatal(err)
	}
	for _, fixture := range []struct {
		managed adapter.Managed
		binding adapter.Binding
	}{
		{first, adapter.Binding{WorkspaceID: 1, RoleID: 2, Generation: 3, Socket: "/workspace/agt.sock"}},
		{second, spec.Binding},
	} {
		conf := strings.Join(fixture.managed.Args, " ")
		if len(fixture.managed.Files) != 0 || strings.Contains(conf, "features.hooks") || strings.Contains(conf, "hooks.") {
			t.Fatalf("unexpected managed command hooks: %+v", fixture.managed)
		}
		if !reflect.DeepEqual(fixture.managed.Env, fixture.binding.Env()) {
			t.Fatalf("incorrect runtime binding: %v", fixture.managed.Env)
		}
		for key, value := range fixture.binding.Env() {
			if !strings.Contains(conf, key+"="+quote(value)) {
				t.Errorf("MCP binding missing %s=%q: %s", key, value, conf)
			}
		}
	}
}

func TestColdTUIProcess(t *testing.T) {
	if os.Getenv("AGT_CODEX_FIXTURE") != "cold-tui" {
		return
	}
	path := os.Getenv("AGT_CODEX_FIXTURE_ROLLOUT")
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("no rollout found: %v", err)
	}
	if n := len(os.Args); n < 4 || !slices.Equal(os.Args[n-4:n-2], []string{"resume", "--remote"}) || os.Args[n-1] != fixtureThread {
		t.Fatalf("incorrect same-thread TUI argv: %v", os.Args)
	}
}

func TestFreshRolloutReadyBeforeNativeTUI(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{"new", "already-persisted", "resumed"} {
		t.Run(state, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "rollout.jsonl")
			if state == "already-persisted" {
				if err := os.WriteFile(path, []byte("existing"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			env := []string{"AGT_CODEX_FIXTURE=enabled", "AGT_CODEX_FIXTURE_THREAD_STATUS=idle", "AGT_CODEX_FIXTURE_ROLLOUT=" + path}
			options := Options{Server: Command{Executable: exe, Args: []string{"-test.run=^TestAppServerProcess$", "--"}, Env: env},
				TUI:           Command{Executable: exe, Args: []string{"-test.run=^TestColdTUIProcess$", "--"}, Env: []string{"AGT_CODEX_FIXTURE=cold-tui", "AGT_CODEX_FIXTURE_ROLLOUT=" + path}},
				EnsureRollout: true,
			}
			if state == "resumed" {
				options.ThreadID = fixtureThread
			}
			c, err := Start(context.Background(), options)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			if status := c.Snapshot().Status; status != "idle" {
				t.Fatalf("rollout initialization replaced native idle: %s", status)
			}
			if state == "resumed" {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatalf("resume unexpectedly wrote a rollout: %v", err)
				}
				return
			}
			tui := c.TUI()
			cmd := exec.Command(tui.Executable, tui.Args...)
			cmd.Env = append(os.Environ(), tui.Env...)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("attach cold TUI: %v\n%s", err, out)
			}
		})
	}
}

func TestStartContextDoesNotBecomeInstanceLifetime(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	options := Options{
		Server: Command{Executable: os.Args[0], Args: []string{"-test.run=^TestAppServerProcess$", "--"},
			Env: []string{"AGT_CODEX_FIXTURE=enabled", "AGT_CODEX_FIXTURE_THREAD_STATUS=idle"}},
	}
	c, err := Start(ctx, options)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	cancel()
	var count int
	fixtureRPC(t, c, "fixture/count", nil, &count)
}

func TestStartRespectsCanceledCaller(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Start(ctx, Options{Server: Command{Executable: "/nonexistent-codex"}}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Start error = %v, want context.Canceled", err)
	}
}

func TestStartRespectsCallerDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	_, err := Start(ctx, Options{Server: Command{Executable: "/bin/sh", Args: []string{"-c", "exec sleep 30"}}})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Start error = %v, want context.DeadlineExceeded", err)
	}
}
