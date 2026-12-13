package hub

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestTaskReviewOverrideContract(t *testing.T) {
	ctx := context.Background()
	h, ws, lead, target := roleLifecycleFixture(t)
	guard, err := h.CreateRole(ctx, ws.ID, "guard", "agy", "")
	mustAuto(t, err)
	role, err := h.Role(ctx, ws.ID, target)
	mustAuto(t, err)
	role.Policy = json.RawMessage(`{"review_role":"guard"}`)
	_, err = h.PutRole(ctx, role)
	mustAuto(t, err)
	worker := discussionMember(t, h, ws, target)
	create := func(args map[string]any) int64 {
		args["owner_role_id"] = target
		var created struct{ ID int64 }
		mustAuto(t, json.Unmarshal(discussionCall(t, h, lead, "task_create", args, 200), &created))
		return created.ID
	}
	deliver := func(id, v, reviewer int64) {
		t.Helper()
		mustAuto(t, h.Claim(ctx, worker, id, v))
		mustAuto(t, h.Deliver(ctx, worker, id, v, "evidence"))
		task, err := h.Task(ctx, ws.ID, id)
		mustAuto(t, err)
		if task.State != "delivered" || task.ReviewerRoleID != reviewer {
			t.Fatalf("v%d state=%s reviewer=%d want %d", v, task.State, task.ReviewerRoleID, reviewer)
		}
	}
	deliver(create(map[string]any{"handoff": map[string]string{"review_role": "none"}}), 1, guard)
	id := create(map[string]any{"review_role": "none", "handoff": map[string]string{"goal": "只读取证"}})
	deliver(id, 1, 0)
	discussionCall(t, h, lead, "task_amend", map[string]any{"task_id": id, "contract_version": 1, "handoff": map[string]string{"goal": "实施"}}, 200)
	deliver(id, 2, guard)
	discussionCall(t, h, lead, "task_amend", map[string]any{"task_id": id, "contract_version": 2, "review_role": "lead"}, 200)
	deliver(id, 3, lead.RoleID)
}

func TestTaskReviewOverrideInvalid(t *testing.T) {
	h, _, lead, target := roleLifecycleFixture(t)
	discussionCall(t, h, lead, "task_create", map[string]any{"owner_role_id": target, "review_role": "missing"}, 400)
	var created struct{ ID int64 }
	mustAuto(t, json.Unmarshal(discussionCall(t, h, lead, "task_create", map[string]any{"owner_role_id": target}, 200), &created))
	discussionCall(t, h, lead, "task_amend", map[string]any{"task_id": created.ID, "contract_version": 1, "review_role": "target"}, 400)
}

func TestTaskCreateDiscussionHint(t *testing.T) {
	for _, tool := range commanderTools {
		if tool.Name == "task_create" {
			for _, word := range []string{"discussion_create", "max_rounds=1", "反例", "resolution", "goal", "acceptance"} {
				if !strings.Contains(tool.Description, word) {
					t.Fatalf("missing %s in %q", word, tool.Description)
				}
			}
			return
		}
	}
	t.Fatal("missing task_create")
}
