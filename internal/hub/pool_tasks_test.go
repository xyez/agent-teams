package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"

	"agent-teams/internal/policy"
)

func poolFixture(t *testing.T) (*Hub, Workspace, Actor, Actor, Actor) {
	t.Helper()
	h, ws, lead, a := roleLifecycleFixture(t)
	ctx := context.Background()
	b, err := h.CreateRole(ctx, ws.ID, "peer", "claude", "")
	mustAuto(t, err)
	for _, id := range []int64{a, b} {
		treeTaskCall(t, h, lead, "role_update", map[string]any{"role_id": id, "pools": []string{"dev", "dev"}}, 200)
	}
	activate := func(id int64, sha string) Actor {
		actor, err := h.Activate(ctx, Actor{WorkspaceID: ws.ID, RoleID: id}, InstanceSpec{Adapter: "fixture", Launch: LaunchContext{Policy: &policy.Snapshot{SHA256: sha}}}, nil)
		mustAuto(t, err)
		return actor
	}
	return h, ws, lead, activate(a, "a-policy"), activate(b, "b-policy")
}
func TestPoolTaskClaimListAndReopen(t *testing.T) {
	h, ws, lead, a, b := poolFixture(t)
	ctx := context.Background()
	id := treeTaskCall(t, h, lead, "task_create", map[string]any{"pool": "dev", "handoff": map[string]any{"title": "pool work", "goal": "public summary", "secret": "not listed"}}, 200)
	task, err := h.Task(ctx, ws.ID, id)
	mustAuto(t, err)
	if task.OwnerRoleID != a.RoleID || task.Policy != nil {
		t.Fatal(task)
	}
	for _, actor := range []Actor{a, b} {
		messages, err := h.Inbox(ctx, ws.ID, actor.RoleID, 0, 100)
		mustAuto(t, err)
		if len(messages) != 1 || messages[0].TaskID.Valid || messages[0].Key != fmt.Sprintf("pool-task-open:%d:1:to:%d", id, actor.RoleID) {
			t.Fatal(messages)
		}
		mustAuto(t, h.Acknowledge(ctx, actor, messages[0].ID))
		mustAuto(t, h.ActMany(ctx, actor, []int64{messages[0].ID}))
	}
	listed := discussionCall(t, h, b, "task_list", map[string]any{"pool": "dev", "limit": 1}, 200)
	if strings.Contains(string(listed), "not listed") || !strings.Contains(string(listed), `"title":"pool work"`) || !strings.Contains(string(listed), `"pool":"dev"`) {
		t.Fatal(string(listed))
	}
	mustAuto(t, h.Claim(ctx, b, id, 1))
	task, err = h.Task(ctx, ws.ID, id)
	mustAuto(t, err)
	if task.OwnerRoleID != b.RoleID || task.Policy == nil || task.Policy.SHA256 != "b-policy" {
		t.Fatal(task)
	}
	if err := h.Claim(ctx, a, id, 1); err == nil {
		t.Fatal("pool task claimed twice")
	}
	mustAuto(t, h.Deliver(ctx, b, id, 1, "done"))
	mustAuto(t, h.Reopen(ctx, ws.ID, id, 1, json.RawMessage(`{"goal":"retry"}`)))
	mustAuto(t, h.Claim(ctx, a, id, 2))
	task, err = h.Task(ctx, ws.ID, id)
	mustAuto(t, err)
	if task.OwnerRoleID != a.RoleID || task.Policy.SHA256 != "a-policy" {
		t.Fatal(task)
	}
	for _, args := range []map[string]any{{"owner_role_id": a.RoleID, "pool": "dev"}, {}, {"pool": "missing"}} {
		want := 400
		if args["pool"] == "missing" {
			want = 409
		}
		treeTaskCall(t, h, lead, "task_create", args, want)
	}
	discussionCall(t, h, b, "task_list", map[string]any{"limit": 0}, 400)
	discussionCall(t, h, b, "task_list", map[string]any{"state": "invalid"}, 400)
}
func TestPoolClaimConcurrentAndMembershipFence(t *testing.T) {
	h, ws, lead, a, b := poolFixture(t)
	ctx := context.Background()
	id := treeTaskCall(t, h, lead, "task_create", map[string]any{"pool": "dev"}, 200)
	if err := h.Claim(ctx, lead, id, 1); err == nil {
		t.Fatal("nonmember claimed pool")
	}
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for _, actor := range []Actor{a, b} {
		wg.Add(1)
		go func(actor Actor) { defer wg.Done(); results <- h.Claim(ctx, actor, id, 1) }(actor)
	}
	wg.Wait()
	close(results)
	wins := 0
	for err := range results {
		if err == nil {
			wins++
		}
	}
	if wins != 1 {
		t.Fatal(wins)
	}
	task, err := h.Task(ctx, ws.ID, id)
	mustAuto(t, err)
	if !task.ClaimGeneration.Valid {
		t.Fatal(task)
	}
	// Current policy membership, not the launch snapshot, controls future claims.
	next := treeTaskCall(t, h, lead, "task_create", map[string]any{"pool": "dev"}, 200)
	treeTaskCall(t, h, lead, "role_update", map[string]any{"role_id": b.RoleID, "pools": []string{}}, 200)
	if err := h.Claim(ctx, b, next, 1); err == nil {
		t.Fatal("removed member claimed pool")
	}
}

func TestPoolOpenNoticesFollowDependenciesAndAmend(t *testing.T) {
	h, ws, lead, a, b := poolFixture(t)
	ctx := context.Background()
	p, err := h.CreateTask(ctx, ws.ID, TaskSpec{OwnerRoleID: a.RoleID})
	mustAuto(t, err)
	id := treeTaskCall(t, h, lead, "task_create", map[string]any{"pool": "dev", "prerequisites": []int64{p}}, 200)
	for _, actor := range []Actor{a, b} {
		messages, err := h.Inbox(ctx, ws.ID, actor.RoleID, 0, 100)
		mustAuto(t, err)
		if len(messages) != 0 {
			t.Fatal("blocked pool task notified", messages)
		}
	}
	mustAuto(t, h.Claim(ctx, a, p, 1))
	mustAuto(t, h.Deliver(ctx, a, p, 1, "dependency done"))
	mustAuto(t, h.Amend(ctx, ws.ID, id, 1, TaskAmendment{Handoff: json.RawMessage(`{"goal":"amended pool task"}`)}))
	for _, actor := range []Actor{a, b} {
		messages, err := h.Inbox(ctx, ws.ID, actor.RoleID, 0, 100)
		mustAuto(t, err)
		if len(messages) != 2 {
			t.Fatal(messages)
		}
		for _, message := range messages {
			if message.TaskID.Valid || !strings.HasPrefix(message.Key, fmt.Sprintf("pool-task-open:%d:", id)) {
				t.Fatal(message)
			}
		}
	}
	// Nonmembers neither see the pool nor learn arbitrary handoff fields.
	outsider, err := h.CreateRole(ctx, ws.ID, "outsider", "claude", "")
	mustAuto(t, err)
	actor := discussionMember(t, h, ws, outsider)
	raw := discussionCall(t, h, actor, "task_list", map[string]any{}, 200)
	if !strings.Contains(string(raw), `"items":[]`) {
		t.Fatal(string(raw))
	}
}
