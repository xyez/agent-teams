package hub_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"agent-teams/internal/hub"
)

func TestCommanderRoleLifecycleSyncsAllowedConfiguration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "workspace.json")
	ok(t, os.WriteFile(path, []byte(`{"key":"room","unknown":{"kept":true},"roles":[{"name":"developer","cli":"codex","commander":true,"env":{"TOKEN":"kept"}}]}`), 0600))
	f := commanderConfigFixture(t, path)
	binding := fmt.Sprintf(`"role_id":%d,"generation":%d`, f.actor.RoleID, f.actor.Generation)
	created := commanderRequest(t, f, "POST", "/roles", `{`+binding+`,"name":"worker","cli":"agy","duties":"build","mode":"on_demand","pools":["dev","dev"],"review_role":"guard","subscriptions":{"events":["task.closed"]},"policy_files":["role.md"],"worktree_repo":"."}`, 201)
	var receipt struct {
		ID int64 `json:"id"`
	}
	var fields map[string]json.RawMessage
	ok(t, json.Unmarshal([]byte(created), &fields))
	ok(t, json.Unmarshal(fields["id"], &receipt.ID))
	if string(fields["ok"]) != "true" || string(fields["config_synced"]) != "true" {
		t.Fatal(created)
	}
	role, err := f.hub.Role(f.ctx, f.actor.WorkspaceID, receipt.ID)
	ok(t, err)
	var metadata map[string]json.RawMessage
	ok(t, json.Unmarshal(role.Policy, &metadata))
	for _, forbidden := range []string{"commander", "program", "env", "args"} {
		if _, ok := metadata[forbidden]; ok {
			t.Fatalf("create included forbidden %s", forbidden)
		}
	}
	if role.Name != "worker" || role.CLI != "agy" || role.Duties != "build" || string(metadata["pools"]) != `["dev"]` || string(metadata["name"]) != `"worker"` || string(metadata["policy_files"]) != `["role.md"]` || string(metadata["worktree_repo"]) != `"."` {
		t.Fatal(role)
	}
	commanderRequest(t, f, "POST", fmt.Sprintf("/roles/%d", receipt.ID), `{`+binding+`,"cli":"claude","pools":["review","review"],"policy_files":[]}`, 200)
	role, err = f.hub.Role(f.ctx, f.actor.WorkspaceID, receipt.ID)
	ok(t, err)
	ok(t, json.Unmarshal(role.Policy, &metadata))
	if role.CLI != "claude" || role.CurrentGeneration != 0 || string(metadata["pools"]) != `["review"]` || string(metadata["cli"]) != `"claude"` || string(metadata["policy_files"]) != `[]` || string(metadata["worktree_repo"]) != `"."` {
		t.Fatal(role)
	}
	raw, err := os.ReadFile(path)
	ok(t, err)
	var config struct {
		Unknown map[string]bool
		Roles   []map[string]json.RawMessage
	}
	ok(t, json.Unmarshal(raw, &config))
	if !config.Unknown["kept"] || len(config.Roles) != 2 || string(config.Roles[0]["env"]) != `{"TOKEN":"kept"}` || string(config.Roles[1]["pools"]) != `["review"]` || string(config.Roles[1]["cli"]) != `"claude"` || string(config.Roles[1]["policy_files"]) != `[]` {
		t.Fatalf("config update lost fields: %s", raw)
	}
	_, err = f.hub.Activate(f.ctx, hub.Actor{WorkspaceID: f.actor.WorkspaceID, RoleID: receipt.ID}, hub.InstanceSpec{Adapter: "claude", Status: "offline"}, nil)
	ok(t, err)
	history, err := f.hub.CreateTask(f.ctx, f.actor.WorkspaceID, hub.TaskSpec{OwnerRoleID: receipt.ID})
	ok(t, err)
	ok(t, f.hub.Cancel(f.ctx, f.actor.WorkspaceID, history, 1, ""))
	_, err = f.hub.Send(f.ctx, hub.Actor{WorkspaceID: f.actor.WorkspaceID}, hub.MessageSpec{RecipientRoleID: receipt.ID, Key: "history", Payload: json.RawMessage(`{}`)})
	ok(t, err)
	commanderRequest(t, f, "POST", fmt.Sprintf("/roles/%d/delete", receipt.ID), `{`+binding+`}`, 200)
	raw, err = os.ReadFile(path)
	ok(t, err)
	ok(t, json.Unmarshal(raw, &config))
	if len(config.Roles) != 1 || string(config.Roles[0]["name"]) != `"developer"` || !config.Unknown["kept"] {
		t.Fatalf("config delete lost fields: %s", raw)
	}
	commanderRequest(t, f, "POST", "/roles", `{`+binding+`,"name":"worker","cli":"agy"}`, 409)
}

func TestCommanderRoleDeleteRejectsSelfLiveAndUnfinishedTasks(t *testing.T) {
	for _, kind := range []string{"self", "live instance", "owner task", "reviewer task"} {
		t.Run(kind, func(t *testing.T) {
			f := commanderConfigFixture(t, "")
			target, err := f.hub.CreateRole(f.ctx, f.actor.WorkspaceID, "target", "codex", "")
			ok(t, err)
			switch kind {
			case "self":
				target = f.actor.RoleID
			case "live instance":
				_, err = f.hub.Activate(f.ctx, hub.Actor{WorkspaceID: f.actor.WorkspaceID, RoleID: target}, hub.InstanceSpec{Adapter: "codex", Status: "idle"}, nil)
				ok(t, err)
			case "owner task":
				_, err = f.hub.CreateTask(f.ctx, f.actor.WorkspaceID, hub.TaskSpec{OwnerRoleID: target})
				ok(t, err)
			case "reviewer task":
				role, err := f.hub.Role(f.ctx, f.actor.WorkspaceID, f.actor.RoleID)
				ok(t, err)
				role.Policy = json.RawMessage(`{"commander":true,"review_role":"target"}`)
				_, err = f.hub.PutRole(f.ctx, role)
				ok(t, err)
				task := f.task(t)
				ok(t, f.hub.Claim(f.ctx, f.actor, task, 1))
				ok(t, f.hub.Deliver(f.ctx, f.actor, task, 1, "commit"))
			}
			binding := fmt.Sprintf(`"role_id":%d,"generation":%d`, f.actor.RoleID, f.actor.Generation)
			commanderRequest(t, f, "POST", fmt.Sprintf("/roles/%d/delete", target), `{`+binding+`}`, 409)
			_, err = f.hub.Role(f.ctx, f.actor.WorkspaceID, target)
			ok(t, err)
		})
	}
}

func TestCommanderRoleContractsRejectForbiddenFieldsAndInvalidCLI(t *testing.T) {
	f := commanderConfigFixture(t, "")
	binding := fmt.Sprintf(`"role_id":%d,"generation":%d`, f.actor.RoleID, f.actor.Generation)
	for _, tc := range []struct{ path, fields string }{
		{"/roles", `"name":"new","cli":"codex","program":"/not-allowed"`},
		{"/roles", `"name":"new","cli":"other"`},
		{"/roles", `"name":"new","cli":"codex","tool_profile":"worker"`},
		{fmt.Sprintf("/roles/%d", f.actor.RoleID), `"tool_profile":"worker"`},
		{fmt.Sprintf("/roles/%d", f.actor.RoleID), `"worktree_repo":"not-allowed"`},
		{fmt.Sprintf("/roles/%d", f.actor.RoleID), `"cli":"other"`},
	} {
		commanderRequest(t, f, "POST", tc.path, `{`+binding+`,`+tc.fields+`}`, 400)
	}
}

func TestCommanderRoleSyncDoesNotOverwriteDuplicateOrRewriteAbsentDelete(t *testing.T) {
	path := filepath.Join(t.TempDir(), "workspace.json")
	original := `{"roles":[{"name":"worker","cli":"codex","env":{"KEEP":"private"}}]}`
	ok(t, os.WriteFile(path, []byte(original), 0600))
	f := commanderConfigFixture(t, path)
	binding := fmt.Sprintf(`"role_id":%d,"generation":%d`, f.actor.RoleID, f.actor.Generation)
	response := commanderRequest(t, f, "POST", "/roles", `{`+binding+`,"name":"worker","cli":"agy"}`, 201)
	var created struct {
		ID     int64  `json:"id"`
		OK     bool   `json:"ok"`
		Synced bool   `json:"config_synced"`
		Error  string `json:"config_sync_error"`
	}
	ok(t, json.Unmarshal([]byte(response), &created))
	if !created.OK || created.Synced || created.Error == "" {
		t.Fatal(response)
	}
	raw, err := os.ReadFile(path)
	ok(t, err)
	if string(raw) != original {
		t.Fatal("create overwrote existing config role")
	}
	absent := `{ "roles": [], "unknown": true }` + "\n"
	ok(t, os.WriteFile(path, []byte(absent), 0600))
	response = commanderRequest(t, f, "POST", fmt.Sprintf("/roles/%d/delete", created.ID), `{`+binding+`}`, 200)
	var deleted map[string]json.RawMessage
	ok(t, json.Unmarshal([]byte(response), &deleted))
	if string(deleted["config_synced"]) != "true" {
		t.Fatal(response)
	}
	raw, err = os.ReadFile(path)
	ok(t, err)
	if string(raw) != absent {
		t.Fatal("delete unnecessarily rewrote absent role")
	}
}
