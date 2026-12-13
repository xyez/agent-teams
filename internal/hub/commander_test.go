package hub_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"agent-teams/internal/hub"
)

func commanderRequest(t *testing.T, f fixture, method, path, body string, want int) string {
	t.Helper()
	response := httptest.NewRecorder()
	hub.NewHTTPHandler(f.hub).ServeHTTP(response, httptest.NewRequest(method, fmt.Sprintf("/v1/workspaces/%d/commander%s", f.actor.WorkspaceID, path), strings.NewReader(body)))
	if response.Code != want {
		t.Fatalf("%s %s: HTTP %d want %d: %s", method, path, response.Code, want, response.Body.String())
	}
	return response.Body.String()
}

func TestCommanderTaskAndRoleMetadata(t *testing.T) {
	f := setup(t)
	role, err := f.hub.Role(f.ctx, f.actor.WorkspaceID, f.actor.RoleID)
	ok(t, err)
	role.Policy = json.RawMessage(`{"tool_profile":"orchestrator","commander":true,"program":"secret","env":{"TOKEN":"private"},"worktree_repo":".","args":["kept"]}`)
	_, err = f.hub.PutRole(f.ctx, role)
	ok(t, err)
	identity := fmt.Sprintf(`"role_id":%d,"generation":%d`, f.actor.RoleID, f.actor.Generation)
	list := commanderRequest(t, f, "GET", fmt.Sprintf("/roles?role_id=%d&generation=%d", f.actor.RoleID, f.actor.Generation), "", 200)
	if strings.Contains(list, "secret") || strings.Contains(list, "private") || strings.Contains(list, "worktree_repo") {
		t.Fatal("unsafe role list: " + list)
	}
	if !strings.Contains(list, `"tool_profile":"orchestrator"`) {
		t.Fatal(list)
	}
	created := commanderRequest(t, f, "POST", "/tasks", fmt.Sprintf(`{%s,"owner_role_id":%d,"handoff":{"goal":"first"}}`, identity, f.actor.RoleID), 201)
	var response struct {
		ID int64 `json:"id"`
	}
	ok(t, json.Unmarshal([]byte(created), &response))
	if countEvents(t, f, "task.created", response.ID) != 1 {
		t.Fatal("missing task.created event")
	}
	path := fmt.Sprintf("/tasks/%d/amend", response.ID)
	commanderRequest(t, f, "POST", path, `{`+identity+`,"contract_version":1,"handoff":{"goal":"revised"}}`, 200)
	commanderRequest(t, f, "POST", path, `{`+identity+`,"contract_version":1,"handoff":{"goal":"stale"}}`, 409)
	task, err := f.hub.Task(f.ctx, f.actor.WorkspaceID, response.ID)
	ok(t, err)
	if task.ContractVersion != 2 || string(task.Handoff) != `{"goal":"revised"}` {
		t.Fatal(task)
	}
	if len(amendmentMessages(t, f, f.actor.RoleID)) != 1 {
		t.Fatal("missing amendment notification")
	}
	commanderRequest(t, f, "POST", fmt.Sprintf("/roles/%d", role.ID), `{`+identity+`,"duties":"new","review_role":"guard","mode":"on_demand","subscriptions":{"events":["task.closed"]}}`, 200)
	updated, err := f.hub.Role(f.ctx, f.actor.WorkspaceID, role.ID)
	ok(t, err)
	var policy map[string]json.RawMessage
	ok(t, json.Unmarshal(updated.Policy, &policy))
	var previous map[string]json.RawMessage
	ok(t, json.Unmarshal(role.Policy, &previous))
	for _, key := range []string{"tool_profile", "commander", "program", "env", "worktree_repo", "args"} {
		if string(policy[key]) != string(previous[key]) {
			t.Fatalf("restricted %s changed: %s", key, updated.Policy)
		}
	}
	if updated.Duties != "new" || string(policy["review_role"]) != `"guard"` || string(policy["mode"]) != `"on_demand"` || string(updated.Subscriptions) != `{"events":["task.closed"]}` {
		t.Fatal(updated)
	}
	commanderRequest(t, f, "POST", fmt.Sprintf("/roles/%d", role.ID), `{`+identity+`,"commander":false}`, 400)
}

func TestCommanderRejectsOrdinaryAndStaleActors(t *testing.T) {
	f := setup(t)
	id := f.task(t)
	target, err := f.hub.CreateRole(f.ctx, f.actor.WorkspaceID, "delete-target", "codex", "")
	ok(t, err)
	role, err := f.hub.Role(f.ctx, f.actor.WorkspaceID, f.actor.RoleID)
	ok(t, err)
	for _, commander := range []bool{false, true} {
		role.Policy = json.RawMessage(fmt.Sprintf(`{"commander":%t}`, commander))
		_, err = f.hub.PutRole(f.ctx, role)
		ok(t, err)
		generation := f.actor.Generation
		if commander {
			_, err = f.hub.Activate(f.ctx, f.actor, hub.InstanceSpec{Adapter: "fixture"}, json.RawMessage(`{}`))
			ok(t, err)
		}
		identity := fmt.Sprintf(`"role_id":%d,"generation":%d`, role.ID, generation)
		commanderRequest(t, f, http.MethodGet, fmt.Sprintf("/roles?role_id=%d&generation=%d", role.ID, generation), "", 409)
		commanderRequest(t, f, "POST", "/tasks", fmt.Sprintf(`{%s,"owner_role_id":%d}`, identity, role.ID), 409)
		commanderRequest(t, f, "POST", fmt.Sprintf("/roles/%d", role.ID), `{`+identity+`,"duties":"forbidden"}`, 409)
		commanderRequest(t, f, "POST", fmt.Sprintf("/tasks/%d/amend", id), `{`+identity+`,"contract_version":1,"handoff":{"goal":"forbidden"}}`, 409)
		commanderRequest(t, f, "POST", "/roles", `{`+identity+`,"name":"forbidden","cli":"codex"}`, 409)
		commanderRequest(t, f, "POST", fmt.Sprintf("/roles/%d/delete", target), `{`+identity+`}`, 409)
	}
}
