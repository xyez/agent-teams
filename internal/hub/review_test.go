package hub_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"agent-teams/internal/hub"
	"agent-teams/internal/policy"
)

func TestReviewIsAssignedAtDeliveryAndFencesClosure(t *testing.T) {
	f := setup(t)
	ws, err := f.hub.Workspace(f.ctx, f.actor.WorkspaceID)
	ok(t, err)
	ok(t, os.WriteFile(filepath.Join(ws.Root, "rules.md"), []byte("fixture project rule"), 0600))
	ws.Config = json.RawMessage(`{"policy_files":["rules.md"]}`)
	_, err = f.hub.PutWorkspace(f.ctx, ws)
	ok(t, err)
	snapshot, _, err := policy.Load(ws.Root, ws.Config)
	ok(t, err)
	snapshot.Entry = filepath.Join(ws.Root, "managed.md")
	reviewerID, err := f.hub.CreateRole(f.ctx, ws.ID, "review", "codex", "")
	ok(t, err)
	reviewer, err := f.hub.Activate(f.ctx, hub.Actor{WorkspaceID: ws.ID, RoleID: reviewerID}, hub.InstanceSpec{Adapter: "fixture"}, nil)
	ok(t, err)
	role, err := f.hub.Role(f.ctx, ws.ID, f.actor.RoleID)
	ok(t, err)
	role.Policy = json.RawMessage(`{"review_role":"review"}`)
	_, err = f.hub.PutRole(f.ctx, role)
	ok(t, err)
	f.actor, err = f.hub.Activate(f.ctx, f.actor, hub.InstanceSpec{Adapter: "fixture", Launch: hub.LaunchContext{Policy: snapshot, CWD: ws.Root}}, json.RawMessage(`{}`))
	ok(t, err)
	ok(t, os.WriteFile(filepath.Join(ws.Root, "rules.md"), []byte("later edit"), 0600))
	id, dependent := f.task(t), int64(0)
	dependent = f.task(t, id)
	ok(t, f.hub.Claim(f.ctx, f.actor, id, 1))
	ok(t, f.hub.Deliver(f.ctx, f.actor, id, 1, "commit abc"))
	task, err := f.hub.Task(f.ctx, ws.ID, id)
	ok(t, err)
	if task.ReviewerRoleID != reviewerID || task.ReviewVersion != 1 || task.Policy == nil ||
		task.Policy.SHA256 != snapshot.SHA256 || task.Policy.Entry != "" {
		t.Fatalf("review/policy snapshot: %+v", task)
	}
	inbox, err := f.hub.Inbox(f.ctx, ws.ID, reviewerID, 0, 10)
	ok(t, err)
	if len(inbox) != 1 {
		t.Fatalf("review notifications: %+v", inbox)
	}
	conflict(t, f.hub.CloseTask(f.ctx, ws.ID, id, 1))
	conflict(t, f.hub.CloseWithMessage(f.ctx, f.actor, id, 1, 0))
	conflict(t, f.hub.Claim(f.ctx, f.actor, dependent, 1))
	ok(t, f.hub.ReturnTask(f.ctx, reviewer, id, 1, 0, "verify output"))
	conflict(t, f.hub.CloseWithMessage(f.ctx, reviewer, id, 1, 0))
	task, err = f.hub.Task(f.ctx, ws.ID, id)
	ok(t, err)
	if task.State != "open" || task.ContractVersion != 2 || task.ReviewerRoleID != 0 {
		t.Fatalf("returned task: %+v", task)
	}
	ok(t, f.hub.Claim(f.ctx, f.actor, id, 2))
	ok(t, f.hub.Deliver(f.ctx, f.actor, id, 2, "commit def"))
	role.Policy = json.RawMessage(`{}`)
	_, err = f.hub.PutRole(f.ctx, role)
	ok(t, err)
	conflict(t, f.hub.CloseTask(f.ctx, ws.ID, id, 2))
	ok(t, f.hub.CloseWithMessage(f.ctx, reviewer, id, 2, 0))
	ok(t, f.hub.Claim(f.ctx, f.actor, dependent, 1))
}
