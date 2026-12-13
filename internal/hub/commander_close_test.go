package hub_test

import (
	"encoding/json"
	"testing"

	"agent-teams/internal/hub"
)

func TestCommanderClosesOtherOwnersDeliveredTask(t *testing.T) {
	f := setup(t)
	role, err := f.hub.Role(f.ctx, f.actor.WorkspaceID, f.actor.RoleID)
	ok(t, err)
	role.Policy = json.RawMessage(`{"commander":true}`)
	_, err = f.hub.PutRole(f.ctx, role)
	ok(t, err)
	owner := nextOwner(t, f)
	id, err := f.hub.CreateTask(f.ctx, f.actor.WorkspaceID, hub.TaskSpec{OwnerRoleID: owner.RoleID})
	ok(t, err)
	ok(t, f.hub.Claim(f.ctx, owner, id, 1))
	ok(t, f.hub.Deliver(f.ctx, owner, id, 1, "commit done"))
	ok(t, f.hub.CloseWithMessage(f.ctx, f.actor, id, 1, 0))
	task, err := f.hub.Task(f.ctx, f.actor.WorkspaceID, id)
	ok(t, err)
	if task.State != "closed" {
		t.Fatal(task)
	}
	events, err := f.hub.Events(f.ctx, f.actor.WorkspaceID, 0, 100)
	ok(t, err)
	count := 0
	for _, event := range events {
		if event.Type == "task.closed" && event.EntityID == id {
			count++
			if !event.RoleID.Valid || event.RoleID.Int64 != f.actor.RoleID || !event.Generation.Valid || event.Generation.Int64 != f.actor.Generation {
				t.Fatalf("wrong closing actor: %+v", event)
			}
		}
	}
	if count != 1 {
		t.Fatalf("task.closed count=%d", count)
	}
}

func TestCommanderCloseRejectsUnauthorizedOrReviewedTask(t *testing.T) {
	for _, name := range []string{"ordinary nonowner", "old commander", "assigned reviewer"} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			role, err := f.hub.Role(f.ctx, f.actor.WorkspaceID, f.actor.RoleID)
			ok(t, err)
			if name != "ordinary nonowner" {
				role.Policy = json.RawMessage(`{"commander":true}`)
				_, err = f.hub.PutRole(f.ctx, role)
				ok(t, err)
			}
			owner := nextOwner(t, f)
			if name == "assigned reviewer" {
				_, err = f.hub.CreateRole(f.ctx, f.actor.WorkspaceID, "reviewer", "codex", "")
				ok(t, err)
				worker, err := f.hub.Role(f.ctx, f.actor.WorkspaceID, owner.RoleID)
				ok(t, err)
				worker.Policy = json.RawMessage(`{"review_role":"reviewer"}`)
				_, err = f.hub.PutRole(f.ctx, worker)
				ok(t, err)
			}
			id, err := f.hub.CreateTask(f.ctx, f.actor.WorkspaceID, hub.TaskSpec{OwnerRoleID: owner.RoleID})
			ok(t, err)
			ok(t, f.hub.Claim(f.ctx, owner, id, 1))
			ok(t, f.hub.Deliver(f.ctx, owner, id, 1, "commit done"))
			if name == "old commander" {
				_, err = f.hub.Activate(f.ctx, f.actor, hub.InstanceSpec{Adapter: "fixture"}, json.RawMessage(`{}`))
				ok(t, err)
			}
			conflict(t, f.hub.CloseWithMessage(f.ctx, f.actor, id, 1, 0))
			task, err := f.hub.Task(f.ctx, f.actor.WorkspaceID, id)
			ok(t, err)
			if task.State != "delivered" || countEvents(t, f, "task.closed", id) != 0 {
				t.Fatalf("rejected close changed task: %+v", task)
			}
		})
	}
}
