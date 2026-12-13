package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"agent-teams/internal/store"
)

func roleLifecycleFixture(t *testing.T) (*Hub, Workspace, Actor, int64) {
	t.Helper()
	ctx := context.Background()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	h := New(db)
	root := t.TempDir()
	config, _ := json.Marshal(map[string]string{"config_path": filepath.Join(root, "workspace.json")})
	wsID, err := h.CreateWorkspace(ctx, "room", root, config)
	if err != nil {
		t.Fatal(err)
	}
	role, err := h.CreateRole(ctx, wsID, "lead", "codex", "")
	if err != nil {
		t.Fatal(err)
	}
	actor, err := h.Activate(ctx, Actor{WorkspaceID: wsID, RoleID: role}, InstanceSpec{Adapter: "fixture"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	metadata, err := h.Role(ctx, wsID, role)
	if err != nil {
		t.Fatal(err)
	}
	metadata.Policy = json.RawMessage(`{"commander":true}`)
	if _, err := h.PutRole(ctx, metadata); err != nil {
		t.Fatal(err)
	}
	target, err := h.CreateRole(ctx, wsID, "target", "claude", "")
	if err != nil {
		t.Fatal(err)
	}
	ws, err := h.Workspace(ctx, wsID)
	if err != nil {
		t.Fatal(err)
	}
	return h, ws, actor, target
}

func roleLifecycleRequest(t *testing.T, h *Hub, actor Actor, target int64, action string) *httptest.ResponseRecorder {
	t.Helper()
	body := fmt.Sprintf(`{"role_id":%d,"generation":%d}`, actor.RoleID, actor.Generation)
	response := httptest.NewRecorder()
	NewHTTPHandler(h).ServeHTTP(response, httptest.NewRequest("POST", fmt.Sprintf("/v1/workspaces/%d/commander/roles/%d/%s", actor.WorkspaceID, target, action), strings.NewReader(body)))
	return response
}

func TestCommanderRoleLifecycleInvokesOutsideTransaction(t *testing.T) {
	for _, action := range []string{"spawn", "recycle", "retire", "spawn-self"} {
		t.Run(action, func(t *testing.T) {
			h, ws, actor, target := roleLifecycleFixture(t)
			requested := action
			if action == "spawn-self" {
				requested = "spawn"
				target = actor.RoleID
			}
			calls := 0
			h.roleLifecycle = func(ctx context.Context, workspace Workspace, id int64, command string, _ RoleLifecycleOptions) (string, error) {
				calls++
				if workspace.ID != ws.ID || workspace.Root != ws.Root || string(workspace.Config) != string(ws.Config) || id != target || command != requested {
					t.Fatalf("callback %+v id=%d action=%s", workspace, id, command)
				}
				_, err := h.CreateRole(ctx, ws.ID, "callback-write", "codex", "")
				return "native result", err
			}
			response := roleLifecycleRequest(t, h, actor, target, requested)
			if response.Code != 200 || calls != 1 {
				t.Fatalf("calls=%d HTTP %d %s", calls, response.Code, response.Body)
			}
			var result struct {
				OK     bool
				Output string
			}
			if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			if !result.OK || result.Output != "native result" {
				t.Fatal(result)
			}
		})
	}
}

func TestCommanderRoleLifecycleRejectsUnsafeRequestsAndPreservesFailureOutput(t *testing.T) {
	for _, kind := range []string{"ordinary", "old generation", "foreign target", "deleted target", "recycle self", "retire self", "unconfigured", "CLI failure"} {
		t.Run(kind, func(t *testing.T) {
			h, ws, actor, target := roleLifecycleFixture(t)
			ctx := context.Background()
			action := "spawn"
			calls := 0
			h.roleLifecycle = func(context.Context, Workspace, int64, string, RoleLifecycleOptions) (string, error) {
				calls++
				return "partial progress", errors.New("fixture CLI exit")
			}
			switch kind {
			case "ordinary":
				role, err := h.Role(ctx, ws.ID, actor.RoleID)
				if err != nil {
					t.Fatal(err)
				}
				role.Policy = json.RawMessage(`{}`)
				if _, err := h.PutRole(ctx, role); err != nil {
					t.Fatal(err)
				}
			case "old generation":
				if _, err := h.Activate(ctx, actor, InstanceSpec{Adapter: "fixture"}, json.RawMessage(`{}`)); err != nil {
					t.Fatal(err)
				}
			case "foreign target":
				other, err := h.CreateWorkspace(ctx, "other", t.TempDir(), nil)
				if err != nil {
					t.Fatal(err)
				}
				target, err = h.CreateRole(ctx, other, "target", "codex", "")
				if err != nil {
					t.Fatal(err)
				}
			case "deleted target":
				if err := h.DeleteRole(ctx, ws.ID, target); err != nil {
					t.Fatal(err)
				}
			case "recycle self":
				target = actor.RoleID
				action = "recycle"
			case "retire self":
				target = actor.RoleID
				action = "retire"
			case "unconfigured":
				h.roleLifecycle = nil
			}
			response := roleLifecycleRequest(t, h, actor, target, action)
			if response.Code != 409 {
				t.Fatalf("HTTP %d %s", response.Code, response.Body)
			}
			if kind == "CLI failure" {
				if calls != 1 {
					t.Fatalf("calls=%d", calls)
				}
				var result struct {
					OK            bool
					Output, Error string
				}
				if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
					t.Fatal(err)
				}
				if result.OK || result.Output != "partial progress" || !strings.Contains(result.Error, "fixture CLI exit") {
					t.Fatal(result)
				}
			} else if calls != 0 {
				t.Fatalf("unsafe request executed callback: %d", calls)
			}
		})
	}
}

func TestCommanderRoleLifecycleResumeOptions(t *testing.T) {
	h, _, actor, target := roleLifecycleFixture(t)
	calls := 0
	h.roleLifecycle = func(_ context.Context, _ Workspace, id int64, action string, options RoleLifecycleOptions) (string, error) {
		calls++
		if id != target || action != "recycle" || !options.Resume {
			t.Fatal(id, action, options)
		}
		return "resumed", nil
	}
	for _, action := range []string{"recycle", "spawn", "retire"} {
		body := fmt.Sprintf(`{"role_id":%d,"generation":%d,"resume":true}`, actor.RoleID, actor.Generation)
		response := httptest.NewRecorder()
		NewHTTPHandler(h).ServeHTTP(response, httptest.NewRequest("POST", fmt.Sprintf("/v1/workspaces/%d/commander/roles/%d/%s", actor.WorkspaceID, target, action), strings.NewReader(body)))
		want := 400
		if action == "recycle" {
			want = 200
		}
		if response.Code != want {
			t.Fatal(response.Code, response.Body)
		}
	}
	result := h.mcpCall(context.Background(), actor, "role_recycle", json.RawMessage(fmt.Sprintf(`{"role_id":%d,"resume":true}`, target)))
	if result.IsError || calls != 2 {
		t.Fatal(calls, result)
	}
	for _, raw := range []string{fmt.Sprintf(`{"role_id":%d,"resume":"yes"}`, target), fmt.Sprintf(`{"role_id":%d,"confirm_stopped":true}`, target)} {
		if result := h.mcpCall(context.Background(), actor, "role_recycle", json.RawMessage(raw)); !result.IsError {
			t.Fatal(result)
		}
	}
}
