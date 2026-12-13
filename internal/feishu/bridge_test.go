package feishu

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-teams/internal/adapter"
	"agent-teams/internal/hub"
	"agent-teams/internal/store"
)

type projectionCall struct {
	Target
	key  string
	card Card
}

type projectionTransport struct {
	mu         sync.Mutex
	listens    int
	cards      []projectionCall
	topics     []string
	attached   chan Handlers
	failWrites int
	failTopic  string
	failed     chan struct{}
}

func (t *projectionTransport) Listen(ctx context.Context, handlers Handlers) error {
	t.mu.Lock()
	t.listens++
	t.mu.Unlock()
	handlers.Connect()
	select {
	case t.attached <- handlers:
	case <-ctx.Done():
	}
	<-ctx.Done()
	return nil
}

func (t *projectionTransport) CreateTopic(_ context.Context, _ string, key, _ string) (Topic, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.topics = append(t.topics, key)
	if key == t.failTopic {
		return Topic{}, fmt.Errorf("temporary role topic failure")
	}
	return Topic{RootID: "root-" + key, ThreadID: "thread-" + key}, nil
}

func (t *projectionTransport) WriteCard(_ context.Context, target Target, key string, card Card) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.failWrites > 0 {
		t.failWrites--
		close(t.failed)
		return "", fmt.Errorf("temporary fake REST outage")
	}
	t.cards = append(t.cards, projectionCall{target, key, card})
	if target.MessageID != "" {
		return target.MessageID, nil
	}
	return "message-" + key, nil
}

func (t *projectionTransport) snapshot() ([]projectionCall, []string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]projectionCall(nil), t.cards...), append([]string(nil), t.topics...)
}

func mustProject(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func newProjectionFixture(t *testing.T) (*Bridge, *store.Store, *projectionTransport, []hub.Actor) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()
	db, err := store.Open(ctx, filepath.Join(root, "agt.db"))
	mustProject(t, err)
	t.Cleanup(func() { _ = db.Close() })
	h := hub.New(db)
	ws, err := h.CreateWorkspace(ctx, "atlas", root, nil)
	mustProject(t, err)
	var actors []hub.Actor
	for _, v := range []struct{ name, vendor string }{{"后端", "codex"}, {"页面", "claude"}} {
		role, err := h.CreateRole(ctx, ws, v.name, v.vendor, "")
		mustProject(t, err)
		actor, err := h.Activate(ctx, hub.Actor{WorkspaceID: ws, RoleID: role}, hub.InstanceSpec{Adapter: v.vendor, Status: "idle"}, nil)
		mustProject(t, err)
		actors = append(actors, actor)
	}
	transport := &projectionTransport{attached: make(chan Handlers, 1)}
	b := &Bridge{Hub: h, Config: Config{WorkspaceID: ws, ChatID: "oc_fixture", Operators: []string{"ou_operator"}}, Transport: transport}
	mustProject(t, h.BindFeishuGroup(ctx, ws, b.Config.ChatID))
	return b, db, transport, actors
}

func TestProjectionOnlyWritesMeaningfulStateAndKeepsTopics(t *testing.T) {
	ctx := context.Background()
	b, _, transport, actors := newProjectionFixture(t)
	mustProject(t, projectFixture(b, ctx, true, make(map[string]projectionFailure)))
	cards, topics := transport.snapshot()
	if len(cards) != 3 || len(topics) != 2 || !strings.Contains(cards[0].card.Markdown, "待您处理") ||
		!strings.Contains(cards[0].card.Markdown, "上下文 未知") || cards[0].RootID != "" {
		t.Fatalf("initial projection wrong: cards=%+v topics=%+v", cards, topics)
	}
	usage := 25.0
	_, err := b.Hub.ApplyCallback(ctx, actors[0], adapter.Callback{Adapter: "codex", Event: "thread/tokenUsage/updated", Context: &adapter.ContextSample{Percent: &usage}})
	mustProject(t, err)
	mustProject(t, projectFixture(b, ctx, false, make(map[string]projectionFailure)))
	mustProject(t, projectFixture(b, ctx, true, make(map[string]projectionFailure)))
	cards, _ = transport.snapshot()
	if len(cards) != 3 {
		t.Fatalf("usage or reconnect rewrote cards: %+v", cards)
	}

	task, err := b.Hub.CreateTask(ctx, b.Config.WorkspaceID, hub.TaskSpec{OwnerRoleID: actors[0].RoleID, Handoff: json.RawMessage(`{"title":"修订"}`)})
	mustProject(t, err)
	mustProject(t, projectFixture(b, ctx, false, make(map[string]projectionFailure)))
	cards, topics = transport.snapshot()
	if len(cards) != 5 || len(topics) != 2 || cards[3].MessageID == "" || cards[4].MessageID == "" ||
		!strings.Contains(cards[3].card.Markdown, "修订") || !strings.Contains(cards[3].card.Markdown, "25.0%") {
		t.Fatalf("task updated wrong cards: %+v, topics=%+v", cards, topics)
	}

	mustProject(t, b.Hub.Cancel(ctx, b.Config.WorkspaceID, task, 1, ""))
	mustProject(t, projectFixture(b, ctx, false, make(map[string]projectionFailure)))
	cards, _ = transport.snapshot()
	if !strings.Contains(cards[len(cards)-1].card.Markdown, "已取消") {
		t.Fatalf("terminal task result missing: %+v", cards)
	}
	_, err = b.Hub.Activate(ctx, actors[0], hub.InstanceSpec{Adapter: "codex", Status: "idle"}, json.RawMessage(`{}`))
	mustProject(t, err)
	mustProject(t, projectFixture(b, ctx, false, make(map[string]projectionFailure)))
	cards, topics = transport.snapshot()
	if len(topics) != 2 || !strings.Contains(cards[len(cards)-1].card.Markdown, "代次 2") {
		t.Fatalf("changed role generation replaced its topic: %+v %+v", topics, cards)
	}
	group, err := b.Hub.FeishuGroup(ctx, b.Config.WorkspaceID)
	mustProject(t, err)
	dashboard, err := b.Hub.Dashboard(ctx, b.Config.WorkspaceID)
	mustProject(t, err)
	if group.Seq != dashboard.Seq {
		t.Fatalf("checkpoint = %d, want %d", group.Seq, dashboard.Seq)
	}
}

func TestProjectionReceiptsDoNotWakeDomainConsumers(t *testing.T) {
	ctx := context.Background()
	b, _, transport, actors := newProjectionFixture(t)
	wake := b.Hub.Changed()
	mustProject(t, projectFixture(b, ctx, true, make(map[string]projectionFailure)))
	select {
	case <-wake:
		t.Fatal("projection receipts woke the domain event stream")
	default:
	}
	_, err := b.Hub.ApplyCallback(ctx, actors[0], adapter.Callback{Adapter: "codex", Event: "turn/started", Status: "busy"})
	mustProject(t, err)
	select {
	case <-wake:
	default:
		t.Fatal("native status transition did not wake the domain event stream")
	}
	mustProject(t, projectFixture(b, ctx, false, make(map[string]projectionFailure)))
	cards, _ := transport.snapshot()
	if len(cards) != 5 || !strings.Contains(cards[len(cards)-1].card.Markdown, "处理中") {
		t.Fatalf("native status transition did not update overview and role: %+v", cards)
	}
}

func TestProjectionIsolatesRoleTopicFailures(t *testing.T) {
	ctx := context.Background()
	b, _, transport, actors := newProjectionFixture(t)
	failedKey := fmt.Sprintf("agt:%d:topic:%d", b.Config.WorkspaceID, actors[0].RoleID)
	transport.failTopic = failedKey
	failures := make(map[string]projectionFailure)
	mustProject(t, projectFixture(b, ctx, true, failures))
	cards, topics := transport.snapshot()
	if len(cards) != 2 || len(topics) != 2 || cards[1].key != fmt.Sprintf("agt:%d:card:role:%d", b.Config.WorkspaceID, actors[1].RoleID) {
		t.Fatalf("failed role blocked independent deliveries: %+v %+v", cards, topics)
	}
	group, err := b.Hub.FeishuGroup(ctx, b.Config.WorkspaceID)
	mustProject(t, err)
	if group.Seq != 0 || len(failures) != 1 {
		t.Fatalf("failed delivery lost retry state: %+v %+v", group, failures)
	}
	_, err = b.Hub.CreateTask(ctx, b.Config.WorkspaceID, hub.TaskSpec{OwnerRoleID: actors[1].RoleID, Handoff: json.RawMessage(`{"title":"继续工作"}`)})
	mustProject(t, err)
	mustProject(t, projectFixture(b, ctx, true, failures))
	cards, topics = transport.snapshot()
	if len(topics) != 2 || !strings.Contains(cards[len(cards)-1].card.Markdown, "继续工作") {
		t.Fatalf("topic retried too early or other role missed update: %+v %+v", cards, topics)
	}
	transport.failTopic = ""
	failure := failures[failedKey]
	failure.next = time.Time{}
	failures[failedKey] = failure
	mustProject(t, projectFixture(b, ctx, true, failures))
	group, err = b.Hub.FeishuGroup(ctx, b.Config.WorkspaceID)
	mustProject(t, err)
	dashboard, err := b.Hub.Dashboard(ctx, b.Config.WorkspaceID)
	mustProject(t, err)
	if len(failures) != 0 || group.Seq != dashboard.Seq {
		t.Fatalf("recovered delivery did not clear retries and checkpoint: %+v %+v", group, failures)
	}
}

func TestProjectionResyncsOnConnection(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b, db, transport, actor := newProjectionFixture(t)
	done := make(chan error, 1)
	go func() { done <- b.Run(ctx) }()
	var handlers Handlers
	select {
	case handlers = <-transport.attached:
	case <-time.After(time.Second):
		t.Fatal("did not attach")
	}
	waitCards(t, transport, 3)
	// Simulate an unavailable event tail. The connection signal must reload
	// the read model instead of waiting for another new business event.
	mustProject(t, db.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "UPDATE instances SET status='busy' WHERE role_id=?", actor[0].RoleID)
		return err
	}))
	handlers.Connect()
	waitCards(t, transport, 5)
	cancel()
	select {
	case err := <-done:
		mustProject(t, err)
	case <-time.After(time.Second):
		t.Fatal("bridge did not stop")
	}
}

func TestProjectionResumesAfterRESTFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b, _, transport, _ := newProjectionFixture(t)
	transport.failWrites = 1
	transport.failed = make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- b.Run(ctx) }()
	select {
	case <-transport.failed:
	case <-time.After(time.Second):
		t.Fatal("fixture did not fail its first card")
	}
	var handlers Handlers
	select {
	case handlers = <-transport.attached:
	case <-time.After(time.Second):
		t.Fatal("connector exited on REST failure")
	}
	handlers.Connect()
	waitCards(t, transport, 3)
	cancel()
	select {
	case err := <-done:
		mustProject(t, err)
	case <-time.After(time.Second):
		t.Fatal("bridge did not stop")
	}
	_, topics := transport.snapshot()
	if len(topics) != 2 {
		t.Fatalf("recovery duplicated topics: %+v", topics)
	}
}

func waitCards(t *testing.T, transport *projectionTransport, count int) {
	t.Helper()
	until := time.NewTimer(3 * time.Second)
	defer until.Stop()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		current, _ := transport.snapshot()
		if len(current) >= count {
			return
		}
		select {
		case <-until.C:
			t.Fatalf("writes = %d, want %d: %s", len(current), count, fmt.Sprint(current))
		case <-ticker.C:
		}
	}
}

func TestProjectionReusesExpiredPromptCard(t *testing.T) {
	ctx := context.Background()
	b, _, transport, actors := newProjectionFixture(t)
	id, err := b.Hub.OpenPrompt(ctx, actors[1], hub.PromptSpec{Kind: "command", ManualOnly: true,
		NativeScope: "local", NativeID: "abc", Display: json.RawMessage(`{"tool":"Bash","command":"go test"}`)})
	mustProject(t, err)
	mustProject(t, projectFixture(b, ctx, true, make(map[string]projectionFailure)))
	cards, _ := transport.snapshot()
	first := cards[len(cards)-1]
	if first.key != "agt:1:card:prompt:1" || id != 1 || first.RootID == "" ||
		len(first.card.Controls) != 0 || !strings.Contains(first.card.Markdown, "原生终端") {
		t.Fatalf("wrong original prompt card: %+v", first)
	}
	_, err = b.Hub.ApplyCallback(ctx, actors[1], adapter.Callback{Adapter: "claude", Event: "SessionEnd", Status: "offline"})
	mustProject(t, err)
	mustProject(t, projectFixture(b, ctx, false, make(map[string]projectionFailure)))
	cards, _ = transport.snapshot()
	last := cards[len(cards)-1]
	if last.key != first.key || last.MessageID != "message-"+first.key ||
		!strings.Contains(last.card.Markdown, "已失效") || len(last.card.Controls) != 0 {
		t.Fatalf("prompt did not replace existing card: %+v", last)
	}
	receipts, err := b.Hub.FeishuCards(ctx, b.Config.WorkspaceID)
	mustProject(t, err)
	projected, err := b.Hub.FeishuProjectionCards(ctx, b.Config.WorkspaceID)
	mustProject(t, err)
	if receipts["prompt:1"].MessageID == "" || projected["prompt:1"].MessageID != "" {
		t.Fatalf("terminal card should retain its receipt and leave projection: %+v %+v", receipts, projected)
	}
	mustProject(t, projectFixture(b, ctx, true, make(map[string]projectionFailure)))
	after, _ := transport.snapshot()
	if len(after) != len(cards) {
		t.Fatalf("reconnect rewrote terminal prompt card: %+v", after)
	}
}

func TestPromptCardsExposeControlsOnlyForAnswerableOpenPrompts(t *testing.T) {
	prompt := hub.DashboardPrompt{Prompt: hub.Prompt{ID: 3, Generation: 2, State: "open", Kind: "command"}, RoleID: 7}
	card := promptCard(prompt, true)
	if len(card.Controls) != 0 || !strings.Contains(card.Markdown, "原生终端") {
		t.Fatalf("manual card has fake controls: %+v", card)
	}
	prompt.FeishuAnswerable = true
	card = promptCard(prompt, false)
	if len(card.Controls) != 0 {
		t.Fatalf("card with no authorized operator has controls: %+v", card)
	}
	card = promptCard(prompt, true)
	if len(card.Controls) != 3 || card.Controls[0].Value["generation"] != "2" || card.Controls[0].Value["decision"] != "accept" {
		t.Fatalf("invalid approval controls: %+v", card)
	}
	prompt.Kind = "input"
	prompt.Display = json.RawMessage(`{"questions":[{"id":"q1","header":"方向","question":"选择方式"},{"id":"q2","question":"选择范围"}]}`)
	card = promptCard(prompt, true)
	if len(card.Controls) != 1 || len(card.Controls[0].Fields) != 2 || card.Controls[0].Fields[1].QuestionID != "q2" ||
		!strings.Contains(card.Markdown, "选择方式") {
		t.Fatalf("invalid input card: %+v", card)
	}
	prompt.State = "responding"
	if card := promptCard(prompt, true); len(card.Controls) != 0 || !strings.Contains(card.Markdown, "等待原生确认") {
		t.Fatalf("duplicate response offered: %+v", card)
	}
}

func projectFixture(b *Bridge, ctx context.Context, refresh bool, failures map[string]projectionFailure) error {
	group, err := b.Hub.FeishuGroup(ctx, b.Config.WorkspaceID)
	if err != nil {
		return err
	}
	cursor := group.Seq
	return b.project(ctx, &group, &cursor, refresh, failures)
}

func (*projectionTransport) CreateTopicGroup(context.Context, string, []string) (string, error) {
	return "", fmt.Errorf("unexpected group creation")
}

func TestGlobalBridgeProjectsAndRoutesDynamicWorkspaceGroups(t *testing.T) {
	b, _, transport, actors := newProjectionFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	second, err := b.Hub.CreateWorkspace(ctx, "second", t.TempDir(), nil)
	mustProject(t, err)
	secondRole, err := b.Hub.CreateRole(ctx, second, "worker", "claude", "")
	mustProject(t, err)
	mustProject(t, b.Hub.BindFeishuGroup(ctx, second, "oc_second"))
	b.Config = Config{Operators: []string{"ou_operator"}}
	done := make(chan error, 1)
	go func() { done <- b.Run(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	var handlers Handlers
	select {
	case handlers = <-transport.attached:
	case <-time.After(4 * time.Second):
		t.Fatal("global Bot did not start listening without legacy workspace config")
	}
	waitFor(t, func() bool {
		cards, _ := transport.snapshot()
		chats := map[string]bool{}
		for _, card := range cards {
			chats[card.ChatID] = true
		}
		return chats["oc_fixture"] && chats["oc_second"]
	})
	for _, message := range []Message{
		{ChatID: "oc_fixture", EventID: "global-first", MessageID: "m-first", SenderID: "ou_operator", Text: "@后端 first"},
		{ChatID: "oc_second", EventID: "global-second", MessageID: "m-second", SenderID: "ou_operator", Text: "@worker second"},
		{ChatID: "oc_unbound", EventID: "global-foreign", MessageID: "m-foreign", SenderID: "ou_operator", Text: "@worker ignored"},
	} {
		mustProject(t, handlers.Message(ctx, message))
	}
	for _, owner := range []struct{ ws, role int64 }{{actors[0].WorkspaceID, actors[0].RoleID}, {second, secondRole}} {
		inbox, err := b.Hub.Inbox(ctx, owner.ws, owner.role, 0, 100)
		mustProject(t, err)
		if len(inbox) != 1 {
			t.Fatalf("wrong workspace routing: %+v", inbox)
		}
	}
	third, err := b.Hub.CreateWorkspace(ctx, "third", t.TempDir(), nil)
	mustProject(t, err)
	_, err = b.Hub.CreateRole(ctx, third, "worker", "agy", "")
	mustProject(t, err)
	mustProject(t, b.Hub.BindFeishuGroup(ctx, third, "oc_third"))
	waitFor(t, func() bool {
		cards, _ := transport.snapshot()
		for _, card := range cards {
			if card.ChatID == "oc_third" && card.RootID == "" {
				return true
			}
		}
		return false
	})
	transport.mu.Lock()
	listens := transport.listens
	transport.mu.Unlock()
	if listens != 1 {
		t.Fatalf("multiple Bot listeners: %d", listens)
	}
}
