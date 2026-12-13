package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestMCPCommanderVisibilityAndDirectBusinessDispatch(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	h, workspace, actor, _ := roleLifecycleFixture(t)
	ctx := context.Background()
	for _, commander := range []bool{false, true} {
		role, err := h.Role(ctx, workspace.ID, actor.RoleID)
		if err != nil {
			t.Fatal(err)
		}
		role.Policy = json.RawMessage(fmt.Sprintf(`{"commander":%t}`, commander))
		if _, err := h.PutRole(ctx, role); err != nil {
			t.Fatal(err)
		}
		catalog, err := h.mcpTools(ctx, actor)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(catalog.Tools)
		for _, name := range []string{"task_list", "subtask_create", "discussion_read", "discussion_post"} {
			if !strings.Contains(string(raw), `"name":"`+name+`"`) {
				t.Fatal(string(raw))
			}
		}
		for _, name := range []string{"discussion_create", "discussion_close", "role_list", "role_update", "task_create", "task_amend", "feishu_create_group", "role_create", "role_delete", "role_spawn", "role_recycle", "role_retire", "task_cancel"} {
			if strings.Contains(string(raw), `"name":"`+name+`"`) != commander {
				t.Fatalf("commander=%t missing/unexpected %s", commander, name)
			}
		}
	}
	for _, name := range []string{"role_list", "role_create", "role_delete", "role_spawn", "role_recycle", "role_retire", "feishu_create_group", "role_update", "task_create", "task_amend", "task_cancel"} {
		t.Run(name, func(t *testing.T) {
			h, ws, caller, target := roleLifecycleFixture(t)
			input := map[string]any{}
			var task int64
			switch name {
			case "role_create":
				input = map[string]any{"name": "worker", "cli": "agy", "policy_files": []string{"template:roles/dev.md"}, "worktree_repo": ".", "pools": []string{"dev", "dev"}}
			case "role_delete", "role_spawn", "role_recycle", "role_retire":
				input["role_id"] = target
				h.roleLifecycle = func(_ context.Context, workspace Workspace, id int64, action string, _ RoleLifecycleOptions) (string, error) {
					if workspace.ID != ws.ID || id != target || action != strings.TrimPrefix(name, "role_") {
						t.Fatalf("wrong lifecycle identity/action")
					}
					return "native result", nil
				}
			case "feishu_create_group":
				input["name"] = "custom group"
				h.feishuCreate = func(_ context.Context, name string) (string, error) {
					if name != "custom group" {
						t.Fatal(name)
					}
					return "oc_registry", nil
				}
			case "role_update":
				input = map[string]any{"role_id": target, "duties": "maintain", "mode": "on_demand", "cli": "claude", "policy_files": []string{}, "pools": []string{"dev", "dev"}}
			case "task_create":
				dep, err := h.CreateTask(ctx, ws.ID, TaskSpec{OwnerRoleID: target})
				if err != nil {
					t.Fatal(err)
				}
				input = map[string]any{"owner_role_id": target, "handoff": map[string]string{"goal": "work"}, "prerequisites": []int64{dep}, "deadline": "2030-01-02T03:04:05Z"}
			case "task_amend", "task_cancel":
				var err error
				task, err = h.CreateTask(ctx, ws.ID, TaskSpec{OwnerRoleID: target})
				if err != nil {
					t.Fatal(err)
				}
				input = map[string]any{"task_id": task, "contract_version": 1}
				if name == "task_amend" {
					input["handoff"] = map[string]string{"goal": "changed"}
				} else {
					input["evidence"] = "native work stopped"
				}
			}
			raw, _ := json.Marshal(input)
			got := h.mcpCall(ctx, caller, name, raw)
			if got.IsError {
				t.Fatal(got)
			}
			var result map[string]json.RawMessage
			if name != "role_list" {
				if err := json.Unmarshal([]byte(got.Content[0].Text), &result); err != nil {
					t.Fatal(err)
				}
			}
			switch name {
			case "role_create":
				var id int64
				if err := json.Unmarshal(result["id"], &id); err != nil {
					t.Fatal(err)
				}
				role, err := h.Role(ctx, ws.ID, id)
				if err != nil || role.Name != "worker" || role.CLI != "agy" || !strings.Contains(string(role.Policy), "template:roles/dev.md") {
					t.Fatalf("created role %+v err=%v", role, err)
				}
			case "role_delete":
				if _, err := h.Role(ctx, ws.ID, target); err != ErrNotFound {
					t.Fatal("role delete not dispatched")
				}
			case "role_spawn", "role_recycle", "role_retire":
				if string(result["output"]) != `"native result"` {
					t.Fatal(result)
				}
			case "role_update":
				role, err := h.Role(ctx, ws.ID, target)
				if err != nil || role.CLI != "claude" || role.Duties != "maintain" || !strings.Contains(string(role.Policy), `"policy_files":[]`) {
					t.Fatalf("updated role %+v err=%v", role, err)
				}
			case "task_create":
				var id int64
				if err := json.Unmarshal(result["id"], &id); err != nil {
					t.Fatal(err)
				}
				created, err := h.Task(ctx, ws.ID, id)
				if err != nil || created.OwnerRoleID != target || created.State != "blocked" || created.DeadlineAt.String != "2030-01-02T03:04:05.000000000Z" {
					t.Fatalf("created task %+v err=%v", created, err)
				}
			case "task_amend", "task_cancel":
				updated, err := h.Task(ctx, ws.ID, task)
				if err != nil {
					t.Fatal(err)
				}
				if name == "task_amend" && (updated.ContractVersion != 2 || string(updated.Handoff) != `{"goal":"changed"}`) {
					t.Fatal(updated)
				}
				if name == "task_cancel" && updated.State != "cancelled" {
					t.Fatal(updated)
				}
			}
			if name == "role_create" || name == "role_update" {
				input["tool_profile"] = "worker"
				raw, _ = json.Marshal(input)
				denied := h.mcpCall(ctx, caller, name, raw)
				if !denied.IsError || !strings.Contains(denied.Content[0].Text, `"status":400`) {
					t.Fatal(denied)
				}
				delete(input, "tool_profile")
			}
			input["commander"] = true
			raw, _ = json.Marshal(input)
			invalid := h.mcpCall(ctx, caller, name, raw)
			if !invalid.IsError || !strings.Contains(invalid.Content[0].Text, `"status":400`) {
				t.Fatal(invalid)
			}
		})
	}
}

func TestMCPCommanderLifecyclePreservesFailedCLIOutput(t *testing.T) {
	h, _, actor, target := roleLifecycleFixture(t)
	h.roleLifecycle = func(context.Context, Workspace, int64, string, RoleLifecycleOptions) (string, error) {
		return "partial progress", fmt.Errorf("fixture CLI exit")
	}
	raw := json.RawMessage(fmt.Sprintf(`{"role_id":%d}`, target))
	got := h.mcpCall(context.Background(), actor, "role_recycle", raw)
	if !got.IsError || !strings.Contains(got.Content[0].Text, `"output":"partial progress"`) || !strings.Contains(got.Content[0].Text, "fixture CLI exit") {
		t.Fatal(got)
	}
	h.roleLifecycle = nil
	got = h.mcpCall(context.Background(), actor, "role_recycle", raw)
	var failure map[string]json.RawMessage
	if err := json.Unmarshal([]byte(got.Content[0].Text), &failure); err != nil {
		t.Fatal(err)
	}
	if !got.IsError || string(failure["code"]) != `"conflict"` || failure["error"] == nil || len(failure) != 2 {
		t.Fatal(got)
	}
}

func TestMCPHandoffSchemaIsOpenAndAdvisory(t *testing.T) {
	for _, definition := range commanderTools {
		if definition.Name == "task_create" || definition.Name == "task_amend" {
			handoff := definition.Schema["properties"].(map[string]any)["handoff"].(map[string]any)
			if _, restricted := handoff["type"]; restricted || handoff["additionalProperties"] != true {
				t.Fatal("handoff must remain open", handoff)
			}
			fields, ok := handoff["properties"].(map[string]any)
			if !ok {
				t.Fatal(handoff)
			}
			for _, key := range []string{"title", "goal", "acceptance", "context_refs", "owned_paths"} {
				field, ok := fields[key].(map[string]any)
				if !ok {
					t.Fatal(key, fields)
				}
				want := "string"
				if key == "context_refs" || key == "owned_paths" {
					want = "array"
					if field["items"].(map[string]any)["type"] != "string" {
						t.Fatal(field)
					}
				}
				if field["type"] != want {
					t.Fatal(key, field)
				}
			}
		}
	}
	h, ws, actor, target := roleLifecycleFixture(t)
	for _, handoff := range []json.RawMessage{json.RawMessage(`{"title":"work","context_refs":["docs/contract.md"],"owned_paths":["internal/worker/"],"extra":true}`), json.RawMessage(`{"title":"legacy","context_refs":7,"owned_paths":"legacy"}`), json.RawMessage(`["legacy"]`), json.RawMessage(`"legacy"`)} {
		input := map[string]any{"owner_role_id": target, "handoff": handoff}
		raw, _ := json.Marshal(input)
		result := h.mcpCall(context.Background(), actor, "task_create", raw)
		if result.IsError {
			t.Fatal(result)
		}
		var created struct{ ID int64 }
		if err := json.Unmarshal([]byte(result.Content[0].Text), &created); err != nil {
			t.Fatal(err)
		}
		raw, _ = json.Marshal(map[string]any{"task_id": created.ID, "contract_version": 1, "handoff": handoff})
		if result := h.mcpCall(context.Background(), actor, "task_amend", raw); result.IsError {
			t.Fatal(result)
		}
		task, err := h.Task(context.Background(), ws.ID, created.ID)
		if err != nil {
			t.Fatal(err)
		}
		canonical, err := canonicalJSON(handoff)
		if err != nil || string(task.Handoff) != canonical || task.ContractVersion != 2 {
			t.Fatal(task, err)
		}
	}
}
