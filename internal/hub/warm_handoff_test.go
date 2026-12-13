package hub_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"agent-teams/internal/hub"
)

func TestWarmActivationClosesOnlyLostNativePrompts(t *testing.T) {
	f := setup(t)
	prompt, err := f.hub.OpenPrompt(f.ctx, f.actor, hub.PromptSpec{
		NativeScope: "prior-session", NativeID: "prior-prompt", Kind: "permission", ManualOnly: true,
	})
	ok(t, err)
	handler := hub.NewHTTPHandler(f.hub)
	path := fmt.Sprintf("/v1/workspaces/%d/roles/%d/instances/activate", f.actor.WorkspaceID, f.actor.RoleID)
	activate := func(gone bool) *httptest.ResponseRecorder {
		t.Helper()
		input := struct {
			hub.InstanceSpec
			Generation int64                  `json:"generation"`
			Handoff    json.RawMessage        `json:"handoff"`
			Activation hub.InstanceActivation `json:"activation"`
		}{
			InstanceSpec: hub.InstanceSpec{Adapter: "agy", Pane: "%41"},
			Generation:   f.actor.Generation, Handoff: json.RawMessage(`{"reason":"test"}`),
			Activation: hub.InstanceActivation{
				Role:         &hub.Role{CLI: "agy", Duties: "new role details", Policy: json.RawMessage(`{"program":"agy-fixture"}`)},
				PreviousGone: gone,
			},
		}
		data, err := json.Marshal(input)
		ok(t, err)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, path, bytes.NewReader(data)))
		return response
	}
	if response := activate(false); response.Code != http.StatusConflict {
		t.Fatalf("live waiting handoff got %d: %s", response.Code, response.Body.String())
	}
	role, err := f.hub.Role(f.ctx, f.actor.WorkspaceID, f.actor.RoleID)
	ok(t, err)
	if role.CurrentGeneration != 1 || role.CLI != "codex" {
		t.Fatalf("failed handoff changed role %+v", role)
	}
	if response := activate(true); response.Code != http.StatusCreated {
		t.Fatalf("lost native handoff got %d: %s", response.Code, response.Body.String())
	}
	role, err = f.hub.Role(f.ctx, f.actor.WorkspaceID, f.actor.RoleID)
	ok(t, err)
	if role.CurrentGeneration != 2 || role.CLI != "agy" || string(role.Policy) != `{"program":"agy-fixture"}` {
		t.Fatalf("unexpected successor %+v", role)
	}
	var state string
	ok(t, f.store.Reader().QueryRowContext(f.ctx, "SELECT state FROM pending_prompts WHERE id=?", prompt).Scan(&state))
	if state != "stale" || countEvents(t, f, "prompt.stale", prompt) != 1 {
		t.Fatalf("lost native prompt state %q or missing stale audit", state)
	}
	conflict(t, f.hub.SetInstanceStatus(f.ctx, f.actor, "idle"))
}
