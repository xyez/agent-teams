package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func treeTaskCall(t *testing.T, h *Hub, actor Actor, name string, input any, want int) int64 {
	t.Helper()
	raw, _ := json.Marshal(input)
	result := h.mcpCall(context.Background(), actor, name, raw)
	if want != 200 {
		if !result.IsError || !strings.Contains(result.Content[0].Text, fmt.Sprintf(`"status":%d`, want)) {
			t.Fatalf("%s %+v want %d", name, result, want)
		}
		return 0
	}
	if result.IsError {
		t.Fatalf("%s %+v", name, result)
	}
	var response struct{ ID int64 }
	if err := json.Unmarshal([]byte(result.Content[0].Text), &response); err != nil {
		t.Fatal(err)
	}
	return response.ID
}
func subtaskFixture(t *testing.T) (*Hub, Workspace, Actor, Actor, Actor, int64) {
	t.Helper()
	h, ws, lead, ownerID := roleLifecycleFixture(t)
	ctx := context.Background()
	owner := discussionMember(t, h, ws, ownerID)
	workerID, err := h.CreateRole(ctx, ws.ID, "worker", "claude", "")
	mustAuto(t, err)
	worker := discussionMember(t, h, ws, workerID)
	parent := treeTaskCall(t, h, lead, "task_create", map[string]any{"owner_role_id": ownerID, "allow_subtasks": true}, 200)
	mustAuto(t, h.Claim(ctx, owner, parent, 1))
	return h, ws, lead, owner, worker, parent
}
func TestSubtaskLocalReviewAndParentDelivery(t *testing.T) {
	h, ws, _, owner, worker, parent := subtaskFixture(t)
	ctx := context.Background()
	// A new current generation can continue the earlier parent's claim.
	var err error
	owner, err = h.Activate(ctx, owner, InstanceSpec{Adapter: "fixture"}, json.RawMessage(`{}`))
	mustAuto(t, err)
	child := treeTaskCall(t, h, owner, "subtask_create", map[string]any{"parent_task_id": parent, "contract_version": 1, "owner_role_id": worker.RoleID, "handoff": map[string]string{"goal": "child work"}}, 200)
	// Parent revisions do not revoke already-created child contracts.
	mustAuto(t, h.Amend(ctx, ws.ID, parent, 1, TaskAmendment{Handoff: json.RawMessage(`{"goal":"revised parent"}`)}))
	task, err := h.Task(ctx, ws.ID, child)
	mustAuto(t, err)
	encoded, _ := json.Marshal(task)
	var tree struct {
		Parent int64 `json:"parent_task_id"`
		Allow  bool  `json:"allow_subtasks"`
	}
	mustAuto(t, json.Unmarshal(encoded, &tree))
	if tree.Parent != parent || tree.Allow {
		t.Fatal(string(encoded))
	}
	if err := h.Deliver(ctx, owner, parent, 2, "too early"); err == nil {
		t.Fatal("unfinished child did not block parent delivery")
	}
	messages, err := h.Inbox(ctx, ws.ID, worker.RoleID, 0, 100)
	mustAuto(t, err)
	if len(messages) != 1 || messages[0].SenderRoleID.Int64 != owner.RoleID || messages[0].TaskID.Int64 != child {
		t.Fatal(messages)
	}
	reviewMessage := func(version int64) int64 {
		t.Helper()
		messages, err := h.Inbox(ctx, ws.ID, owner.RoleID, 0, 100)
		mustAuto(t, err)
		key := fmt.Sprintf("subtask-delivered:%d:%d", child, version)
		for _, m := range messages {
			if m.Key == key {
				if m.TaskID.Int64 != child || m.SenderRoleID.Int64 != worker.RoleID {
					t.Fatal(m)
				}
				mustAuto(t, h.Acknowledge(ctx, owner, m.ID))
				return m.ID
			}
		}
		t.Fatal("missing local review notice", messages)
		return 0
	}
	mustAuto(t, h.Claim(ctx, worker, child, 1))
	mustAuto(t, h.Deliver(ctx, worker, child, 1, "first delivery"))
	mustAuto(t, h.ReturnTask(ctx, owner, child, 1, reviewMessage(1), "revise"))
	mustAuto(t, h.Claim(ctx, worker, child, 2))
	mustAuto(t, h.Deliver(ctx, worker, child, 2, "revised delivery"))
	mustAuto(t, h.CloseWithMessage(ctx, owner, child, 2, reviewMessage(2)))
	mustAuto(t, h.Deliver(ctx, owner, parent, 2, "parent delivery"))
	var remaining int
	mustAuto(t, h.store.Reader().QueryRowContext(ctx, "SELECT count(*) FROM messages WHERE idempotency_key LIKE ? AND state<>'acted'", fmt.Sprintf("subtask-delivered:%d:%%", child)).Scan(&remaining))
	if remaining != 0 {
		t.Fatal("local review receipt was not acted", remaining)
	}
}
func TestSubtaskAuthorityAndDepthBoundaries(t *testing.T) {
	for _, kind := range []string{"disabled", "blocked", "wrong owner", "stale", "amended", "two levels", "reassigned", "parent blocked", "formal reviewer"} {
		t.Run(kind, func(t *testing.T) {
			h, ws, lead, owner, worker, parent := subtaskFixture(t)
			ctx := context.Background()
			input := map[string]any{"parent_task_id": parent, "contract_version": 1, "owner_role_id": worker.RoleID}
			switch kind {
			case "disabled":
				parent = treeTaskCall(t, h, lead, "task_create", map[string]any{"owner_role_id": owner.RoleID}, 200)
				mustAuto(t, h.Claim(ctx, owner, parent, 1))
				input["parent_task_id"] = parent
			case "blocked":
				mustAuto(t, h.Block(ctx, owner, parent, 1, "wait"))
			case "wrong owner":
				owner = worker
			case "stale":
				_, err := h.Activate(ctx, owner, InstanceSpec{Adapter: "fixture"}, json.RawMessage(`{}`))
				mustAuto(t, err)
			case "amended":
				mustAuto(t, h.Amend(ctx, ws.ID, parent, 1, TaskAmendment{Handoff: json.RawMessage(`{"goal":"new"}`)}))
			case "two levels", "reassigned", "parent blocked", "formal reviewer":
				if kind == "formal reviewer" {
					role, err := h.Role(ctx, ws.ID, worker.RoleID)
					mustAuto(t, err)
					role.Policy = json.RawMessage(`{"review_role":"lead"}`)
					_, err = h.PutRole(ctx, role)
					mustAuto(t, err)
				}
				child := treeTaskCall(t, h, owner, "subtask_create", input, 200)
				if kind == "two levels" {
					treeTaskCall(t, h, lead, "task_create", map[string]any{"parent_task_id": child, "owner_role_id": worker.RoleID}, 409)
					treeTaskCall(t, h, lead, "task_create", map[string]any{"parent_task_id": parent, "owner_role_id": worker.RoleID, "allow_subtasks": true}, 409)
					mustAuto(t, h.Claim(ctx, worker, child, 1))
					input["parent_task_id"] = child
					owner = worker
				} else {
					mustAuto(t, h.Claim(ctx, worker, child, 1))
					mustAuto(t, h.Deliver(ctx, worker, child, 1, "delivery"))
					if kind == "reassigned" {
						newOwner := worker.RoleID
						mustAuto(t, h.Amend(ctx, ws.ID, parent, 1, TaskAmendment{OwnerRoleID: &newOwner}))
					} else {
						mustAuto(t, h.Block(ctx, owner, parent, 1, "wait"))
					}
					if err := h.CloseWithMessage(ctx, owner, child, 1, 0); err == nil {
						t.Fatal("local close authority survived")
					}
					if err := h.ReturnTask(ctx, owner, child, 1, 0, "reject"); err == nil {
						t.Fatal("local return authority survived")
					}
					if kind == "formal reviewer" {
						mustAuto(t, h.CloseWithMessage(ctx, lead, child, 1, 0))
					} else {
						mustAuto(t, h.CloseWithMessage(ctx, worker, child, 1, 0))
					}
					return
				}
			}
			treeTaskCall(t, h, owner, "subtask_create", input, 409)
			if kind == "amended" {
				input["contract_version"] = 2
				treeTaskCall(t, h, owner, "subtask_create", input, 200)
			}
		})
	}
	// Commander may attach to a top-level nonterminal parent without local delegation.
	h, _, lead, owner, worker, _ := subtaskFixture(t)
	parent := treeTaskCall(t, h, lead, "task_create", map[string]any{"owner_role_id": owner.RoleID}, 200)
	treeTaskCall(t, h, lead, "task_create", map[string]any{"parent_task_id": parent, "owner_role_id": worker.RoleID}, 200)
	// Existing REST and task_amend inputs must not become delegation entrances.
	treeTaskCall(t, h, lead, "task_amend", map[string]any{"task_id": parent, "contract_version": 1, "allow_subtasks": true}, 400)
	response := httptest.NewRecorder()
	NewHTTPHandler(h).ServeHTTP(response, httptest.NewRequest("POST", fmt.Sprintf("/v1/workspaces/%d/tasks", lead.WorkspaceID), strings.NewReader(fmt.Sprintf(`{"owner_role_id":%d,"allow_subtasks":true}`, owner.RoleID))))
	if response.Code != 400 {
		t.Fatal(response.Code, response.Body)
	}
	other, err := h.CreateWorkspace(context.Background(), "other", t.TempDir(), nil)
	mustAuto(t, err)
	otherRole, err := h.CreateRole(context.Background(), other, "other", "claude", "")
	mustAuto(t, err)
	foreign, err := h.CreateTask(context.Background(), other, TaskSpec{OwnerRoleID: otherRole})
	mustAuto(t, err)
	treeTaskCall(t, h, lead, "task_create", map[string]any{"parent_task_id": foreign, "owner_role_id": worker.RoleID}, 404)
	treeTaskCall(t, h, owner, "subtask_create", map[string]any{"parent_task_id": foreign, "contract_version": 1, "owner_role_id": worker.RoleID}, 404)
}
func TestSubtaskCreationCompetesWithParentDelivery(t *testing.T) {
	h, ws, _, owner, worker, parent := subtaskFixture(t)
	ctx := context.Background()
	var wg sync.WaitGroup
	results := make(chan bool, 2)
	wg.Add(2)
	go func() { defer wg.Done(); results <- (h.Deliver(ctx, owner, parent, 1, "parent delivery") == nil) }()
	go func() {
		defer wg.Done()
		raw, _ := json.Marshal(map[string]any{"parent_task_id": parent, "contract_version": 1, "owner_role_id": worker.RoleID})
		results <- !h.mcpCall(ctx, owner, "subtask_create", raw).IsError
	}()
	wg.Wait()
	close(results)
	wins := 0
	for won := range results {
		if won {
			wins++
		}
	}
	if wins != 1 {
		t.Fatal(wins)
	}
	task, err := h.Task(ctx, ws.ID, parent)
	mustAuto(t, err)
	if task.State != "claimed" && task.State != "delivered" {
		t.Fatal(task)
	}
}
