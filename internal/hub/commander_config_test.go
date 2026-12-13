package hub_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func commanderConfigFixture(t *testing.T, path string) fixture {
	t.Helper()
	f := setup(t)
	role, err := f.hub.Role(f.ctx, f.actor.WorkspaceID, f.actor.RoleID)
	ok(t, err)
	role.Policy = json.RawMessage(`{"commander":true}`)
	_, err = f.hub.PutRole(f.ctx, role)
	ok(t, err)
	ws, err := f.hub.Workspace(f.ctx, f.actor.WorkspaceID)
	ok(t, err)
	ws.Config, _ = json.Marshal(map[string]string{"config_path": path})
	_, err = f.hub.PutWorkspace(f.ctx, ws)
	ok(t, err)
	return f
}

func commanderConfigUpdate(t *testing.T, f fixture) map[string]json.RawMessage {
	t.Helper()
	body := fmt.Sprintf(`{"role_id":%d,"generation":%d,"duties":"new duties","review_role":"guard","mode":"on_demand","subscriptions":{"events":["task.closed"]}}`, f.actor.RoleID, f.actor.Generation)
	raw := commanderRequest(t, f, "POST", fmt.Sprintf("/roles/%d", f.actor.RoleID), body, 200)
	var response map[string]json.RawMessage
	ok(t, json.Unmarshal([]byte(raw), &response))
	return response
}

func TestCommanderConfigSyncPreservesConfiguration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "workspace.json")
	original := `{"key":"room","unknown":{"kept":true},"roles":[{"name":"developer","cli":"codex","commander":true,"env":{"TOKEN":"secret"},"args":["unchanged"],"duties":"old"},{"name":"other","cli":"agy","custom":7}]}`
	ok(t, os.WriteFile(path, []byte(original), 0600))
	f := commanderConfigFixture(t, path)
	response := commanderConfigUpdate(t, f)
	if string(response["ok"]) != "true" || string(response["config_synced"]) != "true" || len(response["config_sync_error"]) != 0 {
		t.Fatal(response)
	}
	raw, err := os.ReadFile(path)
	ok(t, err)
	var before, after map[string]json.RawMessage
	ok(t, json.Unmarshal([]byte(original), &before))
	ok(t, json.Unmarshal(raw, &after))
	if string(before["unknown"]) != string(after["unknown"]) || string(before["key"]) != string(after["key"]) {
		t.Fatalf("top-level fields changed: %s", raw)
	}
	var oldRoles, newRoles []map[string]json.RawMessage
	ok(t, json.Unmarshal(before["roles"], &oldRoles))
	ok(t, json.Unmarshal(after["roles"], &newRoles))
	if !reflect.DeepEqual(oldRoles[1], newRoles[1]) {
		t.Fatalf("other role changed: %s", raw)
	}
	for _, key := range []string{"name", "cli", "commander", "env", "args"} {
		if string(oldRoles[0][key]) != string(newRoles[0][key]) {
			t.Fatalf("%s changed: %s", key, raw)
		}
	}
	for key, want := range map[string]string{"duties": `"new duties"`, "review_role": `"guard"`, "mode": `"on_demand"`, "subscriptions": `{"events":["task.closed"]}`} {
		if string(newRoles[0][key]) != want {
			t.Fatalf("%s=%s want %s", key, newRoles[0][key], want)
		}
	}
	info, err := os.Stat(path)
	ok(t, err)
	if info.Mode().Perm() != 0600 {
		t.Fatalf("permissions changed: %v", info.Mode())
	}
}

func TestCommanderConfigSyncAbsentOrFailedKeepsDBSuccess(t *testing.T) {
	for _, name := range []string{"no path", "missing file", "invalid JSON"} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "workspace.json")
			if name == "no path" {
				path = ""
			}
			if name == "invalid JSON" {
				ok(t, os.WriteFile(path, []byte("{invalid"), 0600))
			}
			f := commanderConfigFixture(t, path)
			response := commanderConfigUpdate(t, f)
			if string(response["ok"]) != "true" || string(response["config_synced"]) != "false" {
				t.Fatal(response)
			}
			if (len(response["config_sync_error"]) > 0) != (name == "invalid JSON") {
				t.Fatal(response)
			}
			role, err := f.hub.Role(f.ctx, f.actor.WorkspaceID, f.actor.RoleID)
			ok(t, err)
			if role.Duties != "new duties" {
				t.Fatal("DB update was lost")
			}
			if name == "invalid JSON" {
				raw, err := os.ReadFile(path)
				ok(t, err)
				if string(raw) != "{invalid" {
					t.Fatalf("original file changed: %s", raw)
				}
			} else if name == "missing file" {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatalf("missing file was created: %v", err)
				}
			}
		})
	}
}
