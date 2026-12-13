package hub_test

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"agent-teams/internal/hub"
)

func TestMCPRegistryCatalogIsFencedScopedAndContentVersioned(t *testing.T) {
	f := setup(t)
	roleID := f.actor.RoleID
	list := func(generation int64, want int) (string, json.RawMessage) {
		t.Helper()
		response := httptest.NewRecorder()
		hub.NewHTTPHandler(f.hub).ServeHTTP(response, httptest.NewRequest("GET", fmt.Sprintf("/v1/workspaces/%d/mcp/tools?role_id=%d&generation=%d", f.actor.WorkspaceID, roleID, generation), nil))
		if response.Code != want {
			t.Fatalf("HTTP %d: %s", response.Code, response.Body)
		}
		if want != 200 {
			return "", nil
		}
		var catalog struct {
			Version string
			Tools   json.RawMessage
		}
		ok(t, json.Unmarshal(response.Body.Bytes(), &catalog))
		if fmt.Sprintf("%x", sha256.Sum256(catalog.Tools)) != catalog.Version {
			t.Fatalf("catalog version is not visible JSON SHA: %s", response.Body)
		}
		return catalog.Version, catalog.Tools
	}
	fresh, err := f.hub.CreateRole(f.ctx, f.actor.WorkspaceID, "fresh", "claude", "")
	ok(t, err)
	roleID = fresh
	first, _ := list(1, 200)
	list(0, 400)
	list(2, 409)
	roleID = f.actor.RoleID
	ordinary, tools := list(f.actor.Generation, 200)
	if ordinary != first {
		t.Fatal("first generation catalog differs from same-policy current role")
	}
	candidate, _ := list(f.actor.Generation+1, 200)
	if candidate != ordinary {
		t.Fatal("candidate catalog differs from current")
	}
	list(f.actor.Generation+2, 409)
	var names []struct{ Name string }
	ok(t, json.Unmarshal(tools, &names))
	if len(names) != 15 {
		t.Fatalf("ordinary tools=%d", len(names))
	}
	role, err := f.hub.Role(f.ctx, f.actor.WorkspaceID, f.actor.RoleID)
	ok(t, err)
	role.Policy = json.RawMessage(`{"commander":true}`)
	_, err = f.hub.PutRole(f.ctx, role)
	ok(t, err)
	commander, tools := list(f.actor.Generation, 200)
	ok(t, json.Unmarshal(tools, &names))
	if len(names) != 28 || ordinary == commander {
		t.Fatalf("commander tools=%d versions %s %s", len(names), ordinary, commander)
	}
	candidate, _ = list(f.actor.Generation+1, 200)
	if candidate != commander {
		t.Fatal("commander candidate catalog differs from current")
	}

	f.hub = hub.New(f.store)
	restarted, _ := list(f.actor.Generation, 200)
	if restarted != commander {
		t.Fatal("unchanged registry changed version after reconstruction")
	}
	_, err = f.hub.Activate(f.ctx, f.actor, hub.InstanceSpec{Adapter: "fixture"}, json.RawMessage(`{}`))
	ok(t, err)
	list(f.actor.Generation, 409)
}

func TestMCPRegistryCallRejectsOperatorIdentityAndReturnsToolErrors(t *testing.T) {
	f := setup(t)
	for _, tc := range []struct {
		role, generation int64
		name, arguments  string
		want             int
		toolError        bool
	}{
		{0, 1, "message_send", `{}`, 400, false},
		{f.actor.RoleID, 0, "task_close", `{}`, 400, false},
		{f.actor.RoleID, f.actor.Generation, "role_list", `{}`, 200, true},
		{f.actor.RoleID, f.actor.Generation + 1, "inbox_list", `{}`, 200, true},
		{f.actor.RoleID, f.actor.Generation + 1, "message_send", fmt.Sprintf(`{"to_role_id":%d,"body":"candidate cannot write"}`, f.actor.RoleID), 200, true},
		{f.actor.RoleID, f.actor.Generation, "inbox_list", `{}`, 200, false},
	} {
		body := fmt.Sprintf(`{"role_id":%d,"generation":%d,"name":%q,"arguments":%s}`, tc.role, tc.generation, tc.name, tc.arguments)
		response := httptest.NewRecorder()
		hub.NewHTTPHandler(f.hub).ServeHTTP(response, httptest.NewRequest("POST", fmt.Sprintf("/v1/workspaces/%d/mcp/call", f.actor.WorkspaceID), strings.NewReader(body)))
		if response.Code != tc.want {
			t.Fatalf("HTTP %d want %d: %s", response.Code, tc.want, response.Body)
		}
		if tc.want == 200 {
			var result struct {
				IsError bool
				Content []struct{ Text string }
			}
			ok(t, json.Unmarshal(response.Body.Bytes(), &result))
			if result.IsError != tc.toolError || len(result.Content) != 1 || tc.toolError && !strings.Contains(result.Content[0].Text, `"status":409`) {
				t.Fatal(response.Body)
			}
		}
	}
}
