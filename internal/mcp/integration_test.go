package mcp_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"
)

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func binaries(t *testing.T) (string, string, string) {
	t.Helper()
	root, err := filepath.Abs("../..")
	check(t, err)
	temp := os.Getenv("TMPDIR")
	if temp == "" {
		temp = filepath.Join(root, ".go-tmp")
		check(t, os.MkdirAll(temp, 0700))
	}
	dir, err := os.MkdirTemp(temp, "api-")
	check(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	flags := []string{"build", "-buildvcs=false"}
	if os.Getenv("AGT_TEST_RACE") == "1" {
		flags = append(flags, "-race")
	}
	command := exec.Command("go", append(flags, "-o", dir+"/", "./cmd/agt-hub", "./cmd/agt-mcp")...)
	command.Dir = root
	command.Env = append(os.Environ(), "TMPDIR="+temp)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("build binaries: %v\n%s", err, output)
	}
	return dir, filepath.Join(dir, "agt-hub"), filepath.Join(dir, "agt-mcp")
}

type session struct {
	process *exec.Cmd
	wait    chan error
	output  bytes.Buffer
}

func startHub(t *testing.T, bin, db, socket string) (*session, *http.Client) {
	t.Helper()
	s := &session{process: exec.Command(bin, "--db", db, "--socket", socket, "--feishu-config", ""), wait: make(chan error, 1)}
	s.process.Env = append(os.Environ(), "XDG_CONFIG_HOME="+filepath.Join(filepath.Dir(db), "config"))
	s.process.Stderr = &s.output
	check(t, s.process.Start())
	go func() { s.wait <- s.process.Wait() }()
	dialer := net.Dialer{}
	tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return dialer.DialContext(ctx, "unix", socket)
	}}
	client := &http.Client{Transport: tr, Timeout: 5 * time.Second}
	t.Cleanup(func() {
		tr.CloseIdleConnections()
		_ = s.process.Process.Signal(syscall.SIGTERM)
		select {
		case err := <-s.wait:
			if err != nil {
				t.Errorf("hub shutdown: %v\n%s", err, s.output.String())
			}
		case <-time.After(10 * time.Second):
			_ = s.process.Process.Kill()
			<-s.wait
			t.Errorf("hub did not shut down")
		}
	})
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		response, err := client.Get("http://agt/healthz")
		if err == nil {
			_ = response.Body.Close()
			if response.StatusCode == 200 {
				return s, client
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("hub did not listen on its Unix socket")
	return nil, nil
}

func request(client *http.Client, method, path string, body any, key string) (int, []byte, error) {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, "http://agt"+path, reader)
	if err != nil {
		return 0, nil, err
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	res, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	return res.StatusCode, raw, err
}

func httpCall(t *testing.T, client *http.Client, method, path string, body any, key string, want int) []byte {
	t.Helper()
	code, raw, err := request(client, method, path, body, key)
	check(t, err)
	if code != want {
		t.Fatalf("%s %s: got %d, want %d (%s)", method, path, code, want, raw)
	}
	return raw
}

func getID(t *testing.T, raw []byte) int64 {
	t.Helper()
	var value struct {
		ID int64 `json:"id"`
	}
	check(t, json.Unmarshal(raw, &value))
	if value.ID < 1 {
		t.Fatalf("ID missing in %s", raw)
	}
	return value.ID
}

type peer struct {
	input  io.WriteCloser
	encode *json.Encoder
	decode *json.Decoder
	next   int
}

func startMCP(t *testing.T, bin, socket string, workspace, role, generation int64) *peer {
	t.Helper()
	cmd := exec.Command(bin)
	cmd.Env = append(os.Environ(), "AGT_HUB_SOCKET="+socket, fmt.Sprintf("AGT_WORKSPACE_ID=%d", workspace),
		fmt.Sprintf("AGT_ROLE_ID=%d", role), fmt.Sprintf("AGT_GENERATION=%d", generation))
	stdin, err := cmd.StdinPipe()
	check(t, err)
	stdout, err := cmd.StdoutPipe()
	check(t, err)
	var diagnostics bytes.Buffer
	cmd.Stderr = &diagnostics
	check(t, cmd.Start())
	t.Cleanup(func() {
		_ = stdin.Close()
		wait := make(chan error, 1)
		go func() { wait <- cmd.Wait() }()
		select {
		case err := <-wait:
			if err != nil {
				t.Errorf("MCP shutdown: %v\n%s", err, diagnostics.String())
			}
		case <-time.After(10 * time.Second):
			_ = cmd.Process.Kill()
			<-wait
			t.Error("MCP did not shut down")
		}
	})
	return &peer{input: stdin, encode: json.NewEncoder(stdin), decode: json.NewDecoder(stdout)}
}

func (p *peer) rpc(t *testing.T, method string, params any) json.RawMessage {
	t.Helper()
	p.next++
	check(t, p.encode.Encode(map[string]any{"jsonrpc": "2.0", "id": p.next, "method": method, "params": params}))
	var frame struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      int             `json:"id"`
		Result  json.RawMessage `json:"result"`
		Error   json.RawMessage `json:"error"`
	}
	check(t, p.decode.Decode(&frame))
	if frame.ID != p.next || frame.JSONRPC != "2.0" || len(frame.Error) != 0 {
		t.Fatalf("unexpected stdio response: %+v", frame)
	}
	return frame.Result
}

func (p *peer) call(t *testing.T, name string, args any, wantError bool) []byte {
	t.Helper()
	raw := p.rpc(t, "tools/call", map[string]any{"name": name, "arguments": args})
	var result struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	check(t, json.Unmarshal(raw, &result))
	if result.IsError != wantError || len(result.Content) != 1 {
		t.Fatalf("%s: %s", name, raw)
	}
	return []byte(result.Content[0].Text)
}

func TestUnixHubAndMCP(t *testing.T) {
	dir, hub, mcp := binaries(t)
	socket, db := filepath.Join(dir, "s"), filepath.Join(dir, "db")
	_, client := startHub(t, hub, db, socket)
	file, err := os.Stat(socket)
	check(t, err)
	if file.Mode().Perm() != 0600 {
		t.Fatalf("socket mode %v", file.Mode())
	}
	second := exec.Command(hub, "--db", db, "--socket", filepath.Join(dir, "s2"), "--feishu-config", "")
	if output, err := second.CombinedOutput(); err == nil || !strings.Contains(string(output), "database lease") {
		t.Fatalf("duplicate database writer: %v %s", err, output)
	}
	plain := filepath.Join(dir, "plain")
	check(t, os.WriteFile(plain, []byte("preserve"), 0600))
	collision := exec.Command(hub, "--db", filepath.Join(dir, "other"), "--socket", plain, "--feishu-config", "")
	if output, err := collision.CombinedOutput(); err == nil || !strings.Contains(string(output), "non-socket") {
		t.Fatalf("unsafe socket collision: %v %s", err, output)
	}
	contents, err := os.ReadFile(plain)
	check(t, err)
	if string(contents) != "preserve" {
		t.Fatal("socket collision modified the file")
	}

	workspace := getID(t, httpCall(t, client, "POST", "/v1/workspaces", map[string]any{"key": "one", "root_path": dir}, "", 201))
	base := fmt.Sprintf("/v1/workspaces/%d", workspace)
	role := getID(t, httpCall(t, client, "POST", base+"/roles", map[string]any{"name": "developer", "cli": "fixture"}, "", 201))
	rolePath := fmt.Sprintf("%s/roles/%d", base, role)
	httpCall(t, client, "POST", rolePath+"/instances/register", map[string]any{"adapter": "fixture"}, "", 201)
	task := getID(t, httpCall(t, client, "POST", base+"/tasks", map[string]any{"owner_role_id": role}, "", 201))
	messageInput := map[string]any{"recipient_role_id": role, "task_id": task, "payload": map[string]string{"text": "hello"}}
	id := getID(t, httpCall(t, client, "POST", base+"/messages", messageInput, "key-1", 201))
	if repeat := getID(t, httpCall(t, client, "POST", base+"/messages", messageInput, "key-1", 201)); repeat != id {
		t.Fatal("message dedupe receipt changed")
	}
	messageInput["payload"] = map[string]string{"text": "different"}
	httpCall(t, client, "POST", base+"/messages", messageInput, "key-1", 409)
	peer := startMCP(t, mcp, socket, workspace, role, 1)
	peer.rpc(t, "initialize", map[string]any{"protocolVersion": "2025-03-26"})
	check(t, peer.encode.Encode(map[string]string{"jsonrpc": "2.0", "method": "notifications/initialized"}))
	var catalog struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	check(t, json.Unmarshal(peer.rpc(t, "tools/list", nil), &catalog))
	var names []string
	for _, tool := range catalog.Tools {
		names = append(names, tool.Name)
	}
	sort.Strings(names)
	if strings.Join(names, ",") != "inbox_ack,inbox_act,inbox_list,message_send,prompt_list,task_block,task_claim,task_close,task_deliver,task_return,task_unblock" {
		t.Fatalf("tools: %v", names)
	}
	raw := peer.call(t, "inbox_list", map[string]int{"limit": 2}, false)
	if !strings.Contains(string(raw), `"state":"queued"`) || !strings.Contains(string(raw), fmt.Sprintf(`"cursor":%d`, id)) {
		t.Fatalf("incorrect snapshot: %s", raw)
	}
	peer.call(t, "inbox_ack", map[string][]int64{"ids": {id}}, false)
	if raw := httpCall(t, client, "GET", base+"/messages", nil, "", 200); !strings.Contains(string(raw), `"state":"pulled"`) {
		t.Fatalf("ACK must only pull: %s", raw)
	}
	args := map[string]any{"task_id": task, "contract_version": 1}
	peer.call(t, "task_claim", args, false)
	args["evidence"] = "artifact.json"
	args["message_id"] = id + 1
	peer.call(t, "task_deliver", args, true)
	args["message_id"] = id
	peer.call(t, "task_deliver", args, false)
	if raw := httpCall(t, client, "GET", base+"/messages", nil, "", 200); !strings.Contains(string(raw), `"state":"acted"`) {
		t.Fatalf("linked delivery must act: %s", raw)
	}
	delete(args, "evidence")
	peer.call(t, "task_close", args, false)
	httpCall(t, client, "POST", rolePath+"/instances/activate", map[string]any{"generation": 1, "adapter": "fixture", "handoff": map[string]int{"task": 1}}, "", 201)
	stale := map[string]any{"role_id": role, "generation": 1, "ids": []int64{id}}
	httpCall(t, client, "POST", base+"/messages/ack", stale, "", 409)
	if raw := peer.call(t, "inbox_ack", map[string][]int64{"ids": {id}}, true); !strings.Contains(string(raw), `"status":409`) {
		t.Fatalf("MCP lost conflict status: %s", raw)
	}
	httpCall(t, client, "DELETE", rolePath, nil, "", 409)
	httpCall(t, client, "DELETE", base, nil, "", 409)

	exercisePromptAndDeadlines(t, client, base, role)
}

func exercisePromptAndDeadlines(t *testing.T, client *http.Client, base string, role int64) {
	t.Helper()
	prompt := getID(t, httpCall(t, client, "POST", base+"/prompts", map[string]any{"role_id": role, "generation": 2,
		"native_scope": "fixture-session", "native_id": "req-7", "kind": "confirmation", "display": map[string]string{"text": "Continue?"}}, "", 201))
	path := fmt.Sprintf("%s/prompts/%d/answer", base, prompt)
	results := make(chan int, 2)
	for _, origin := range []string{"tmux", "lark"} {
		go func() {
			status, _, err := request(client, "POST", path, map[string]any{"role_id": role, "generation": 2, "origin": origin, "answer": origin}, "")
			if err != nil {
				status = 0
			}
			results <- status
		}()
	}
	first, second := <-results, <-results
	if first+second != 609 || (first != 200 && second != 200) {
		t.Fatalf("prompt race responses %d %d", first, second)
	}

	raw := httpCall(t, client, "GET", base+"/events?limit=100", nil, "", 200)
	var events []struct {
		Seq int64 `json:"seq"`
	}
	check(t, json.Unmarshal(raw, &events))
	current := events[len(events)-1].Seq
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", fmt.Sprintf("http://agt%s/events/subscribe?after=%d&limit=1", base, current), nil)
	check(t, err)
	res, err := client.Do(req)
	check(t, err)
	defer res.Body.Close()
	if res.StatusCode != 200 || res.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatal("invalid event stream")
	}
	at := time.Now().Add(150 * time.Millisecond)
	getID(t, httpCall(t, client, "POST", base+"/tasks", map[string]any{"owner_role_id": role, "deadline": at}, "", 201))
	reader := bufio.NewScanner(res.Body)
	for reader.Scan() {
		if strings.Contains(reader.Text(), `"type":"task.overdue"`) {
			return
		}
	}
	if err := reader.Err(); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	t.Fatal("event stream missed committed deadline")
}

func TestMCPMessageSendUsesBoundActorAndHubContracts(t *testing.T) {
	dir, hub, mcp := binaries(t)
	socket := filepath.Join(dir, "s")
	_, client := startHub(t, hub, filepath.Join(dir, "db"), socket)
	workspace := getID(t, httpCall(t, client, "POST", "/v1/workspaces", map[string]any{"key": "messages", "root_path": dir}, "", 201))
	base := fmt.Sprintf("/v1/workspaces/%d", workspace)
	sender := getID(t, httpCall(t, client, "POST", base+"/roles", map[string]any{"name": "sender", "cli": "fixture"}, "", 201))
	recipient := getID(t, httpCall(t, client, "POST", base+"/roles", map[string]any{"name": "recipient", "cli": "fixture"}, "", 201))
	rolePath := fmt.Sprintf("%s/roles/%d", base, sender)
	httpCall(t, client, "POST", rolePath+"/instances/register", map[string]any{"adapter": "fixture"}, "", 201)
	task := getID(t, httpCall(t, client, "POST", base+"/tasks", map[string]any{"owner_role_id": recipient}, "", 201))
	peer := startMCP(t, mcp, socket, workspace, sender, 1)
	peer.rpc(t, "initialize", map[string]any{"protocolVersion": "2025-03-26"})
	arguments := map[string]any{"to_role_id": recipient, "body": "hello", "subject": "subject", "task_id": task, "idempotency_key": "explicit-key"}
	type receipt struct {
		ID  int64  `json:"id"`
		Key string `json:"key"`
	}
	send := func(arguments map[string]any) receipt {
		t.Helper()
		var sent receipt
		check(t, json.Unmarshal(peer.call(t, "message_send", arguments, false), &sent))
		if sent.ID <= 0 || sent.Key == "" {
			t.Fatalf("bad receipt %+v", sent)
		}
		return sent
	}
	original := send(arguments)
	if original.Key != "explicit-key" || send(arguments) != original {
		t.Fatal("explicit retry lost receipt")
	}
	arguments["body"] = "changed"
	if raw := peer.call(t, "message_send", arguments, true); !strings.Contains(string(raw), `"status":409`) {
		t.Fatalf("different request not conflict: %s", raw)
	}
	arguments["body"] = "hello"
	delete(arguments, "idempotency_key")
	generated := send(arguments)
	if raw, err := hex.DecodeString(generated.Key); err != nil || len(raw) != 16 {
		t.Fatalf("generated key %q", generated.Key)
	}
	arguments["idempotency_key"] = ""
	another := send(arguments)
	if another.ID == generated.ID || another.Key == generated.Key {
		t.Fatal("generated keys not unique")
	}
	arguments["idempotency_key"] = generated.Key
	if send(arguments) != generated {
		t.Fatal("generated key cannot be explicitly replayed")
	}
	var messages []struct {
		ID        int64             `json:"id"`
		Sender    int64             `json:"sender_role_id"`
		Recipient int64             `json:"recipient_role_id"`
		Task      int64             `json:"task_id"`
		State     string            `json:"state"`
		Payload   map[string]string `json:"payload"`
	}
	check(t, json.Unmarshal(httpCall(t, client, "GET", base+"/messages", nil, "", 200), &messages))
	if len(messages) != 3 {
		t.Fatalf("messages %+v", messages)
	}
	for _, message := range messages {
		if message.Sender != sender || message.Recipient != recipient || message.Task != task || message.State != "queued" || message.Payload["subject"] != "subject" || message.Payload["body"] != "hello" {
			t.Fatalf("bound message %+v", message)
		}
	}
	unlinked := send(map[string]any{"to_role_id": recipient, "body": "unlinked"})
	var optional []struct {
		Task    int64             `json:"task_id"`
		Payload map[string]string `json:"payload"`
	}
	check(t, json.Unmarshal(httpCall(t, client, "GET", fmt.Sprintf("%s/messages?after=%d", base, another.ID), nil, "", 200), &optional))
	if unlinked.ID <= another.ID || len(optional) != 1 || optional[0].Task != 0 || optional[0].Payload["subject"] != "" || optional[0].Payload["body"] != "unlinked" {
		t.Fatalf("optional fields: %+v", optional)
	}
	for _, field := range []string{"workspace_id", "role_id", "generation"} {
		arguments[field] = int64(99)
		if raw := peer.call(t, "message_send", arguments, true); !strings.Contains(string(raw), `"status":400`) {
			t.Fatalf("override %s accepted: %s", field, raw)
		}
		delete(arguments, field)
	}
	other := getID(t, httpCall(t, client, "POST", "/v1/workspaces", map[string]any{"key": "other", "root_path": dir}, "", 201))
	otherBase := fmt.Sprintf("/v1/workspaces/%d", other)
	foreign := getID(t, httpCall(t, client, "POST", otherBase+"/roles", map[string]any{"name": "foreign", "cli": "fixture"}, "", 201))
	arguments["to_role_id"] = foreign
	arguments["idempotency_key"] = "foreign-key"
	if raw := peer.call(t, "message_send", arguments, true); !strings.Contains(string(raw), `"status":404`) {
		t.Fatalf("cross workspace accepted: %s", raw)
	}
	arguments["to_role_id"] = recipient
	arguments["idempotency_key"] = original.Key
	httpCall(t, client, "POST", rolePath+"/instances/activate", map[string]any{"generation": 1, "adapter": "fixture", "handoff": map[string]string{}}, "", 201)
	if raw := peer.call(t, "message_send", arguments, true); !strings.Contains(string(raw), `"status":409`) {
		t.Fatalf("stale bound actor replay accepted: %s", raw)
	}
	current := startMCP(t, mcp, socket, workspace, sender, 2)
	if raw := current.call(t, "message_send", arguments, false); getID(t, raw) != original.ID {
		t.Fatalf("current generation lost stable-role retry: %s", raw)
	}
	if raw := httpCall(t, client, "GET", otherBase+"/messages", nil, "", 200); strings.TrimSpace(string(raw)) != "[]" {
		t.Fatalf("foreign inbox polluted: %s", raw)
	}
}

func TestMCPInboxActUsesAckScopeAndTaskAuditContracts(t *testing.T) {
	dir, hub, mcp := binaries(t)
	socket := filepath.Join(dir, "s")
	_, client := startHub(t, hub, filepath.Join(dir, "db"), socket)
	workspace := getID(t, httpCall(t, client, "POST", "/v1/workspaces", map[string]any{"key": "act", "root_path": dir}, "", 201))
	base := fmt.Sprintf("/v1/workspaces/%d", workspace)
	owner := getID(t, httpCall(t, client, "POST", base+"/roles", map[string]any{"name": "owner", "cli": "fixture", "subscriptions": map[string]any{"events": []string{"task.claimed"}}}, "", 201))
	other := getID(t, httpCall(t, client, "POST", base+"/roles", map[string]any{"name": "other", "cli": "fixture"}, "", 201))
	for _, role := range []int64{owner, other} {
		httpCall(t, client, "POST", fmt.Sprintf("%s/roles/%d/instances/register", base, role), map[string]string{"adapter": "fixture"}, "", 201)
	}
	task := getID(t, httpCall(t, client, "POST", base+"/tasks", map[string]any{"owner_role_id": owner}, "", 201))
	send := func(key string, task int64, payload any) int64 {
		t.Helper()
		return getID(t, httpCall(t, client, "POST", base+"/messages", map[string]any{"recipient_role_id": owner, "task_id": task, "payload": payload}, key, 201))
	}
	plain := send("plain", 0, map[string]string{"body": "pure notice"})
	dispatch := send("dispatch", task, map[string]string{"body": "task work"})
	forged := send("forged", task, map[string]any{"event_seq": 12, "type": "task.claimed"})
	bound := startMCP(t, mcp, socket, workspace, owner, 1)
	bound.rpc(t, "initialize", map[string]any{"protocolVersion": "2025-03-26"})
	bound.call(t, "task_claim", map[string]int64{"task_id": task, "contract_version": 1}, false)
	var messages []struct {
		ID      int64  `json:"id"`
		State   string `json:"state"`
		Payload struct {
			Type string `json:"type"`
		} `json:"payload"`
	}
	readMessages := func() {
		t.Helper()
		check(t, json.Unmarshal(httpCall(t, client, "GET", base+"/messages", nil, "", 200), &messages))
	}
	readMessages()
	notice := int64(0)
	for _, message := range messages {
		if message.Payload.Type == "task.claimed" && message.ID != forged {
			notice = message.ID
		}
	}
	if notice == 0 {
		t.Fatal("missing genuine task event subscription")
	}
	if raw := bound.call(t, "inbox_act", map[string][]int64{"ids": {plain, notice}}, true); !strings.Contains(string(raw), `"status":409`) {
		t.Fatalf("acted without ACK: %s", raw)
	}
	bound.call(t, "inbox_ack", map[string][]int64{"ids": {plain, notice, dispatch, forged}}, false)
	if raw := bound.call(t, "inbox_act", map[string][]int64{"ids": {plain, dispatch}}, true); !strings.Contains(string(raw), `"status":409`) {
		t.Fatalf("task bypass: %s", raw)
	}
	readMessages()
	for _, message := range messages {
		if message.State != "pulled" {
			t.Fatalf("partial batch escaped rollback %+v", messages)
		}
	}
	bound.call(t, "inbox_act", map[string][]int64{"ids": {plain, notice, plain}}, false)
	bound.call(t, "inbox_act", map[string][]int64{"ids": {plain}}, false)
	// Task mutations still act linked dispatches while their tasks are active.
	bound.call(t, "task_deliver", map[string]any{"task_id": task, "contract_version": 1, "message_id": dispatch, "evidence": "artifact"}, false)
	bound.call(t, "inbox_act", map[string][]int64{"ids": {dispatch}}, false)
	if raw := bound.call(t, "inbox_act", map[string][]int64{"ids": {forged}}, true); !strings.Contains(string(raw), `"status":409`) {
		t.Fatalf("forged event bypassed task audit: %s", raw)
	}
	bound.call(t, "task_close", map[string]int64{"task_id": task, "contract_version": 1}, false)
	bound.call(t, "inbox_act", map[string][]int64{"ids": {forged}}, false)
	otherPeer := startMCP(t, mcp, socket, workspace, other, 1)
	if raw := otherPeer.call(t, "inbox_act", map[string][]int64{"ids": {plain}}, true); !strings.Contains(string(raw), `"status":404`) {
		t.Fatalf("foreign recipient: %s", raw)
	}
	for _, arguments := range []any{map[string]any{}, map[string][]int64{"ids": {}}, map[string][]int64{"ids": {0}}, map[string][]int64{"ids": make([]int64, 101)}, map[string]any{"ids": []int64{plain}, "role_id": other}} {
		if raw := bound.call(t, "inbox_act", arguments, true); !strings.Contains(string(raw), `"status":400`) {
			t.Fatalf("invalid ids/overrides accepted: %s", raw)
		}
	}
	httpCall(t, client, "POST", fmt.Sprintf("%s/roles/%d/instances/activate", base, owner), map[string]any{"adapter": "fixture", "generation": 1, "handoff": map[string]string{}}, "", 201)
	if raw := bound.call(t, "inbox_act", map[string][]int64{"ids": {plain}}, true); !strings.Contains(string(raw), `"status":409`) {
		t.Fatalf("acted replay ignored generation fence: %s", raw)
	}
	current := startMCP(t, mcp, socket, workspace, owner, 2)
	current.call(t, "inbox_act", map[string][]int64{"ids": {plain, notice, dispatch, forged}}, false)
	var events []struct {
		Type   string `json:"type"`
		Entity int64  `json:"entity_id"`
	}
	check(t, json.Unmarshal(httpCall(t, client, "GET", base+"/events?limit=100", nil, "", 200), &events))
	counts := map[int64]int{}
	for _, event := range events {
		if event.Type == "message.acted" {
			counts[event.Entity]++
		}
	}
	for _, id := range []int64{plain, notice, dispatch, forged} {
		if counts[id] != 1 {
			t.Fatalf("idempotent audit count %d=%d", id, counts[id])
		}
	}
}
