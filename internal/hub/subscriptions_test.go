package hub_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agent-teams/internal/adapter"
	"agent-teams/internal/hub"
)

func TestSubscriptionsRouteCommittedEventsOnce(t *testing.T) {
	f := setup(t)
	workspace := f.actor.WorkspaceID
	docs, err := f.hub.PutRole(f.ctx, hub.Role{WorkspaceID: workspace, Name: "docs", CLI: "codex",
		Subscriptions: json.RawMessage(`{"events":["decision","decision","release","incident","user.message","task.closed"]}`)})
	ok(t, err)
	ops, err := f.hub.PutRole(f.ctx, hub.Role{WorkspaceID: workspace, Name: "ops", CLI: "codex",
		Subscriptions: json.RawMessage(`{"events":["incident"]}`)})
	ok(t, err)
	other, err := f.hub.CreateWorkspace(f.ctx, "parallel", t.TempDir(), nil)
	ok(t, err)
	foreign, err := f.hub.PutRole(f.ctx, hub.Role{WorkspaceID: other, Name: "docs", CLI: "codex",
		Subscriptions: json.RawMessage(`{"events":["decision","release","incident","user.message","task.closed"]}`)})
	ok(t, err)

	for _, kind := range []string{"decision", "release", "incident", "user.message"} {
		for range 2 {
			ok(t, f.hub.PublishEvent(f.ctx, workspace, kind, kind+"-1", json.RawMessage(`{"ref":"docs/notes.md"}`)))
		}
	}
	conflict(t, f.hub.PublishEvent(f.ctx, workspace, "decision", "decision-1", json.RawMessage(`{"ref":"other.md"}`)))
	task := f.task(t)
	ok(t, f.hub.Claim(f.ctx, f.actor, task, 1))
	ok(t, f.hub.Deliver(f.ctx, f.actor, task, 1, "evidence"))
	ok(t, f.hub.CloseTask(f.ctx, workspace, task, 1))

	inbox, err := f.hub.Inbox(f.ctx, workspace, docs, 0, 20)
	ok(t, err)
	want := []string{"decision", "release", "incident", "user.message", "task.closed"}
	if len(inbox) != len(want) {
		t.Fatalf("documentation inbox: %+v", inbox)
	}
	for i, message := range inbox {
		var notice struct {
			Type string `json:"type"`
			Seq  int64  `json:"event_seq"`
		}
		ok(t, json.Unmarshal(message.Payload, &notice))
		if notice.Type != want[i] || notice.Seq == 0 || message.State != "queued" {
			t.Fatalf("notice %d: %+v", i, message)
		}
		if countEvents(t, f, "message.queued", message.ID) != 1 {
			t.Fatalf("inbox message %d has no unique resident wake event", message.ID)
		}
		if notice.Type == "task.closed" && (!message.TaskID.Valid || message.TaskID.Int64 != task) {
			t.Fatalf("task notification lost its binding: %+v", message)
		}
	}
	inbox, err = f.hub.Inbox(f.ctx, workspace, ops, 0, 20)
	ok(t, err)
	if len(inbox) != 1 {
		t.Fatalf("incident-only inbox: %+v", inbox)
	}
	inbox, err = f.hub.Inbox(f.ctx, other, foreign, 0, 20)
	ok(t, err)
	if len(inbox) != 0 {
		t.Fatalf("notification crossed workspace: %+v", inbox)
	}
}

func TestOperatorPublicationEndpoint(t *testing.T) {
	f := setup(t)
	ws := f.actor.WorkspaceID
	role, err := f.hub.PutRole(f.ctx, hub.Role{WorkspaceID: ws, Name: "docs", CLI: "codex",
		Subscriptions: json.RawMessage(`{"events":["release"]}`)})
	ok(t, err)
	handler := hub.NewHTTPHandler(f.hub)
	route := fmt.Sprintf("/v1/workspaces/%d/events", ws)
	for range 2 {
		request := httptest.NewRequest(http.MethodPost, route, strings.NewReader(
			`{"type":"release","key":"v1","data":{"ref":"release.md"}}`))
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusOK {
			t.Fatalf("publication endpoint: %d %s", response.Code, response.Body)
		}
	}
	inbox, err := f.hub.Inbox(f.ctx, ws, role, 0, 10)
	ok(t, err)
	if len(inbox) != 1 {
		t.Fatalf("publication delivered %d messages", len(inbox))
	}
}

func TestTaskDispatchCarriesRecordedPolicyVersion(t *testing.T) {
	f := setup(t)
	ws, err := f.hub.Workspace(f.ctx, f.actor.WorkspaceID)
	ok(t, err)
	rules := filepath.Join(ws.Root, "AGENTS.md")
	ok(t, os.WriteFile(rules, []byte("version one"), 0600))
	ws.Config = json.RawMessage(`{"policy_files":["AGENTS.md"]}`)
	_, err = f.hub.PutWorkspace(f.ctx, ws)
	ok(t, err)
	id := f.task(t)
	task, err := f.hub.Task(f.ctx, ws.ID, id)
	ok(t, err)
	if task.Policy == nil {
		t.Fatal("task has no recorded policy")
	}
	ok(t, os.WriteFile(rules, []byte("version two"), 0600))
	_, err = f.hub.Send(f.ctx, hub.Actor{WorkspaceID: ws.ID}, hub.MessageSpec{
		RecipientRoleID: f.actor.RoleID, TaskID: id, Key: "dispatch", Payload: json.RawMessage(`{"title":"task"}`),
	})
	ok(t, err)
	inbox, err := f.hub.Inbox(f.ctx, ws.ID, f.actor.RoleID, 0, 10)
	ok(t, err)
	if len(inbox) != 1 {
		t.Fatalf("expected one dispatch, got %v", inbox)
	}
	var index struct {
		SHA256 string `json:"sha256"`
	}
	ok(t, json.Unmarshal(inbox[0].TaskPolicy, &index))
	if index.SHA256 != task.Policy.SHA256 || string(inbox[0].Payload) != `{"title":"task"}` {
		t.Fatalf("dispatch did not preserve task policy or payload: %+v", inbox[0])
	}
}

func TestUserMessagePublicationIsExplicitAndSubscriptionIsConsumable(t *testing.T) {
	f := setup(t)
	role, err := f.hub.PutRole(f.ctx, hub.Role{WorkspaceID: f.actor.WorkspaceID, Name: "docs", CLI: "fixture", Subscriptions: json.RawMessage(`{"events":["user.message"]}`)})
	ok(t, err)
	actor, err := f.hub.Activate(f.ctx, hub.Actor{WorkspaceID: f.actor.WorkspaceID, RoleID: role}, hub.InstanceSpec{Adapter: "fixture"}, nil)
	ok(t, err)
	for range 2 {
		ok(t, f.hub.PublishEvent(f.ctx, f.actor.WorkspaceID, "user.message", "user-1", json.RawMessage(`{"body":"confirmed user correction"}`)))
	}
	inbox, err := f.hub.Inbox(f.ctx, actor.WorkspaceID, actor.RoleID, 0, 100)
	ok(t, err)
	if len(inbox) != 1 || !strings.Contains(string(inbox[0].Payload), `"type":"user.message"`) {
		t.Fatal(inbox)
	}
	ok(t, f.hub.Acknowledge(f.ctx, actor, inbox[0].ID))
	ok(t, f.hub.ActMany(f.ctx, actor, []int64{inbox[0].ID}))
	conflict(t, f.hub.PublishEvent(f.ctx, f.actor.WorkspaceID, "user.message", "user-1", json.RawMessage(`{"body":"different"}`)))
	for _, sender := range []hub.Actor{{WorkspaceID: f.actor.WorkspaceID}, f.actor} {
		_, err := f.hub.Send(f.ctx, sender, hub.MessageSpec{RecipientRoleID: actor.RoleID, Key: fmt.Sprintf("ordinary-%d", sender.RoleID), Payload: json.RawMessage(fmt.Sprintf(`{"body":%q}`, adapter.FixedReminder))})
		ok(t, err)
	}
	if countEvents(t, f, "user.message", 0) != 1 {
		t.Fatal("ordinary role/operator send was guessed to be human")
	}
}

func TestExplicitUserMessageHTTPUsesExistingPublicationIdempotency(t *testing.T) {
	f := setup(t)
	docs, err := f.hub.PutRole(f.ctx, hub.Role{WorkspaceID: f.actor.WorkspaceID, Name: "docs", CLI: "codex", Subscriptions: json.RawMessage(`{"events":["user.message"]}`)})
	ok(t, err)
	handler := hub.NewHTTPHandler(f.hub)
	for range 2 {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, fmt.Sprintf("/v1/workspaces/%d/events", f.actor.WorkspaceID), strings.NewReader(`{"type":"user.message","key":"confirmed-user-1","data":{"body":"user-approved text"}}`)))
		if response.Code != http.StatusOK {
			t.Fatalf("HTTP%d %s", response.Code, response.Body.String())
		}
	}
	inbox, err := f.hub.Inbox(f.ctx, f.actor.WorkspaceID, docs, 0, 100)
	ok(t, err)
	if len(inbox) != 1 || inbox[0].TaskID.Valid || !strings.Contains(string(inbox[0].Payload), "user-approved text") {
		t.Fatal(inbox)
	}
}
