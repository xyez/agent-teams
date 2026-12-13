package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-teams/internal/adapter"
	"agent-teams/internal/hub"
	"agent-teams/internal/store"
)

type fakeGroup struct {
	ready chan Handlers
	mu    sync.Mutex
	cards map[string]Card
}

func (f *fakeGroup) Listen(ctx context.Context, h Handlers) error {
	f.ready <- h
	h.Connect()
	<-ctx.Done()
	return ctx.Err()
}

func (f *fakeGroup) CreateTopic(_ context.Context, _, key, _ string) (Topic, error) {
	return Topic{RootID: "root-" + key, ThreadID: "thread-" + key}, nil
}

func (f *fakeGroup) WriteCard(_ context.Context, target Target, key string, card Card) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if target.MessageID != "" {
		key = target.MessageID
	}
	f.cards[key] = card
	return key, nil
}

func waitFor(t *testing.T, ready func() bool) {
	t.Helper()
	deadline := time.NewTimer(4 * time.Second)
	defer deadline.Stop()
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	for !ready() {
		select {
		case <-deadline.C:
			t.Fatal("timed out waiting for projected state")
		case <-poll.C:
		}
	}
}

func TestFeishuHubInboundAndTerminalAnswerCompetition(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "bridge.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h := hub.New(db)
	workspace, err := h.CreateWorkspace(ctx, "fixture", t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	roleID, err := h.CreateRole(ctx, workspace, "worker", "codex", "")
	if err != nil {
		t.Fatal(err)
	}
	termID, err := h.CreateRole(ctx, workspace, "reviewer", "claude", "")
	if err != nil {
		t.Fatal(err)
	}
	caps, err := json.Marshal([]adapter.Capability{{Name: "prompt_response", Status: "supported"}})
	if err != nil {
		t.Fatal(err)
	}
	a, err := h.Activate(ctx, hub.Actor{WorkspaceID: workspace, RoleID: roleID}, hub.InstanceSpec{Adapter: "codex", Capabilities: caps}, nil)
	if err != nil {
		t.Fatal(err)
	}
	m, err := h.Activate(ctx, hub.Actor{WorkspaceID: workspace, RoleID: termID}, hub.InstanceSpec{Adapter: "claude"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	prompt, err := h.OpenPrompt(ctx, a, hub.PromptSpec{NativeScope: "connection", NativeID: "request", Kind: "command", Display: json.RawMessage(`{"command":"fixture task"}`)})
	if err != nil {
		t.Fatal(err)
	}
	manual, err := h.OpenPrompt(ctx, m, hub.PromptSpec{NativeScope: "other", NativeID: "request", Kind: "permission", Display: json.RawMessage(`{"tool":"fixture"}`), ManualOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	transport := &fakeGroup{ready: make(chan Handlers, 1), cards: make(map[string]Card)}
	bridge := Bridge{Hub: h, Transport: transport, Config: Config{WorkspaceID: workspace, ChatID: "fixture-chat", Operators: []string{"operator"}}}
	done := make(chan error, 1)
	go func() { done <- bridge.Run(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
			t.Errorf("bridge after shutdown: %v", err)
		}
	}()
	var hooks Handlers
	select {
	case hooks = <-transport.ready:
	case <-time.After(4 * time.Second):
		t.Fatal("bridge did not start listening")
	}
	waitFor(t, func() bool {
		cards, err := h.FeishuCards(ctx, workspace)
		return err == nil && cards["overview"].MessageID != "" && cards["prompt:"+strconv.FormatInt(prompt, 10)].MessageID != "" && cards["prompt:"+strconv.FormatInt(manual, 10)].MessageID != ""
	})
	cards, err := h.FeishuCards(ctx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	authCard, manualCard := cards["prompt:"+strconv.FormatInt(prompt, 10)], cards["prompt:"+strconv.FormatInt(manual, 10)]
	transport.mu.Lock()
	authControls := len(transport.cards[authCard.MessageID].Controls)
	manualControls := len(transport.cards[manualCard.MessageID].Controls)
	transport.mu.Unlock()
	if authControls == 0 || manualControls != 0 {
		t.Fatalf("unexpected buttons: native=%d manual=%d", authControls, manualControls)
	}
	topics, err := h.FeishuTopics(ctx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	message := Message{EventID: "feishu-event", MessageID: "om_fixture", ChatID: "fixture-chat", RootID: topics[roleID].RootID, ThreadID: topics[roleID].ThreadID, SenderID: "operator", Text: "task content"}
	for range 2 {
		if err := hooks.Message(ctx, message); err != nil {
			t.Fatal(err)
		}
	}
	redelivery := message
	redelivery.EventID = "different-retry-event"
	if err := hooks.Message(ctx, redelivery); err != nil {
		t.Fatal(err)
	}
	foreign := message
	foreign.EventID, foreign.ChatID = "foreign", "another-chat"
	if err := hooks.Message(ctx, foreign); err != nil {
		t.Fatal(err)
	}
	inbox, err := h.InstanceInbox(ctx, a, 0, 50)
	if err != nil || len(inbox) != 1 {
		t.Fatalf("expected one routed message: %v %v", len(inbox), err)
	}
	action := Action{
		EventID: "card-event", ChatID: "fixture-chat", MessageID: authCard.MessageID, SenderID: "operator",
		Value: map[string]any{"prompt_id": prompt, "generation": a.Generation, "decision": "decline"},
	}
	unauthorized := action
	unauthorized.SenderID = "other"
	if toast, err := hooks.Action(ctx, unauthorized); err != nil || !strings.Contains(toast, "权限") {
		t.Fatalf("unauthorized callback: %q %v", toast, err)
	}
	terminal := make(chan error, 1)
	go func() {
		_, err := h.AnswerPrompt(ctx, a, prompt, json.RawMessage(`{"decision":"accept"}`), "terminal")
		terminal <- err
	}()
	toast, err := hooks.Action(ctx, action)
	if err != nil {
		t.Fatal(err)
	}
	terminalErr := <-terminal
	feishuWon := strings.Contains(toast, "已登记")
	if feishuWon == (terminalErr == nil) || terminalErr != nil && !errors.Is(terminalErr, hub.ErrConflict) {
		t.Fatalf("prompt had an invalid winner: toast=%q terminal=%v", toast, terminalErr)
	}
	if retry, err := hooks.Action(ctx, action); err != nil || retry != toast {
		t.Fatalf("callback replay: %q %v", retry, err)
	}
	pending, err := h.PromptList(ctx, a, 0, 50)
	if err != nil || len(pending) != 1 || pending[0].State != "responding" {
		t.Fatalf("durable pending prompt: %v %v", pending, err)
	}
	if _, err := h.ApplyCallback(ctx, a, adapter.Callback{Adapter: "codex", Event: "serverRequest/resolved", PromptResolved: &adapter.PromptResolution{
		NativeScope: "connection", NativeID: "request", Evidence: "fake native resolution"}}); err != nil {
		t.Fatal(err)
	}
	hooks.Connect()
	waitFor(t, func() bool {
		transport.mu.Lock()
		defer transport.mu.Unlock()
		card := transport.cards[authCard.MessageID]
		return len(card.Controls) == 0 && strings.Contains(card.Markdown, "已")
	})
	events, err := h.Events(ctx, workspace, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	responses := 0
	for _, e := range events {
		if e.Type == "prompt.responding" && e.EntityID == prompt {
			responses++
		}
	}
	if responses != 1 {
		t.Fatalf("expected a single native response reservation: %d", responses)
	}
}

func (*fakeGroup) CreateTopicGroup(context.Context, string, []string) (string, error) {
	return "", fmt.Errorf("unexpected group creation")
}
