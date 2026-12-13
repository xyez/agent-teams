package hub

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"agent-teams/internal/adapter"
)

func TestCommanderModelConfiguration(t *testing.T) {
	h, ws, lead, _ := roleLifecycleFixture(t)
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "workspace.json")
	mustAuto(t, os.WriteFile(path, []byte(`{"roles":[]}`), 0600))
	ws.Config, _ = json.Marshal(map[string]string{"config_path": path})
	_, err := h.PutWorkspace(ctx, ws)
	mustAuto(t, err)
	raw := discussionCall(t, h, lead, "role_create", map[string]any{"name": "model-worker", "cli": "codex", "model": "model-v1"}, 200)
	var created struct{ ID int64 }
	mustAuto(t, json.Unmarshal(raw, &created))
	for i, model := range []string{"model-v1", "model-v2", ""} {
		if i > 0 {
			discussionCall(t, h, lead, "role_update", map[string]any{"role_id": created.ID, "model": model}, 200)
		}
		raw := discussionCall(t, h, lead, "role_list", map[string]any{}, 200)
		var roles []RoleMetadata
		mustAuto(t, json.Unmarshal(raw, &roles))
		found := false
		for _, role := range roles {
			if role.ID == created.ID {
				found = true
				if role.Model != model {
					t.Fatal(role)
				}
			}
		}
		if !found {
			t.Fatal("role not listed")
		}
		data, err := os.ReadFile(path)
		mustAuto(t, err)
		var config struct{ Roles []struct{ Model string } }
		mustAuto(t, json.Unmarshal(data, &config))
		if len(config.Roles) != 1 || config.Roles[0].Model != model {
			t.Fatal(string(data))
		}
		called := false
		h.roleLifecycle = func(ctx context.Context, _ Workspace, id int64, action string, _ RoleLifecycleOptions) (string, error) {
			called = true
			role, err := h.Role(ctx, ws.ID, id)
			if err != nil {
				return "", err
			}
			var meta struct{ Model string }
			mustAuto(t, json.Unmarshal(role.Policy, &meta))
			if action != "recycle" || meta.Model != model {
				t.Fatalf("%s %+v", action, meta)
			}
			return "recycled", nil
		}
		discussionCall(t, h, lead, "role_recycle", map[string]any{"role_id": created.ID}, 200)
		if !called {
			t.Fatal("not recycled")
		}
	}
	discussionCall(t, h, lead, "role_create", map[string]any{"name": "invalid", "cli": "codex", "model": "-bad"}, 400)
	discussionCall(t, h, lead, "role_update", map[string]any{"role_id": created.ID, "model": "two words"}, 400)
}

func TestEphemeralModelConfiguration(t *testing.T) {
	h, ws, lead, _ := roleLifecycleFixture(t)
	raw := discussionCall(t, h, lead, "task_create", map[string]any{"ephemeral_cli": "claude", "ephemeral_model": "model-v1"}, 200)
	var result struct{ ID int64 }
	mustAuto(t, json.Unmarshal(raw, &result))
	task, err := h.Task(context.Background(), ws.ID, result.ID)
	mustAuto(t, err)
	role, err := h.Role(context.Background(), ws.ID, task.OwnerRoleID)
	mustAuto(t, err)
	var meta struct{ Model string }
	mustAuto(t, json.Unmarshal(role.Policy, &meta))
	if meta.Model != "model-v1" {
		t.Fatal(string(role.Policy))
	}
	discussionCall(t, h, lead, "task_create", map[string]any{"owner_role_id": lead.RoleID, "ephemeral_model": ""}, 400)
	discussionCall(t, h, lead, "task_create", map[string]any{"ephemeral_cli": "codex", "ephemeral_model": "-bad"}, 400)
}

func TestDashboardAGYModelAndStopContext(t *testing.T) {
	ctx := context.Background()
	h, ws, _, _ := roleLifecycleFixture(t)
	id, err := h.PutRole(ctx, Role{WorkspaceID: ws.ID, Name: "observer", CLI: "agy", Policy: json.RawMessage(`{"model":"model-v1"}`)})
	mustAuto(t, err)
	actor, err := h.Activate(ctx, Actor{WorkspaceID: ws.ID, RoleID: id}, InstanceSpec{Adapter: "agy"}, nil)
	mustAuto(t, err)
	for _, tokens := range []int64{151000, 152000} {
		_, err = h.ApplyCallback(ctx, actor, adapter.Callback{Adapter: "agy", Event: "Stop", EventID: "same-stop", Stop: true, FullyIdle: true, Context: &adapter.ContextSample{InputTokens: &tokens}})
		mustAuto(t, err)
	}
	d, err := h.Dashboard(ctx, ws.ID)
	mustAuto(t, err)
	for _, r := range d.Roles {
		if r.Role.ID == id {
			if r.Model != "model-v1" || r.Context == nil || r.Context.InputTokens == nil || *r.Context.InputTokens != 151000 {
				t.Fatalf("model=%q sample=%+v", r.Model, r.Context)
			}
			return
		}
	}
	t.Fatal("missing AGY role")
}
