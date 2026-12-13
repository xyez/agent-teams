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

func TestAdoptionFencesPaneAndPreviousRole(t *testing.T) {
	f := setup(t)
	workspace := f.actor.WorkspaceID
	first, err := f.hub.CreateRole(f.ctx, workspace, "native", "agy", "")
	ok(t, err)
	second, err := f.hub.CreateRole(f.ctx, workspace, "other", "agy", "")
	ok(t, err)
	h := hub.NewHTTPHandler(f.hub)
	spec := hub.InstanceSpec{
		Adapter: "agy", Pane: "%42", Launch: hub.LaunchContext{CWD: t.TempDir()},
		Process: json.RawMessage(`{"tmux_server_pid":801,"pane_pid":802}`),
	}
	request := func(role, generation int64, spec hub.InstanceSpec, activation hub.InstanceActivation, status int) []byte {
		t.Helper()
		body, err := json.Marshal(struct {
			hub.InstanceSpec
			Generation int64                  `json:"generation"`
			Activation hub.InstanceActivation `json:"activation"`
		}{spec, generation, activation})
		ok(t, err)
		response := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/v1/workspaces/%d/roles/%d/instances/adopt", workspace, role), bytes.NewReader(body))
		h.ServeHTTP(response, req)
		if response.Code != status {
			t.Fatalf("adopt role %d generation %d: got %d want %d: %s", role, generation, response.Code, status, response.Body)
		}
		return response.Body.Bytes()
	}
	var actor hub.Actor
	ok(t, json.Unmarshal(request(first, 0, spec, hub.InstanceActivation{}, http.StatusCreated), &actor))
	if actor.Generation != 1 || actor.RoleID != first {
		t.Fatalf("unexpected actor %+v", actor)
	}
	request(second, 0, spec, hub.InstanceActivation{}, http.StatusConflict)
	for _, test := range []struct {
		query string
		code  int
	}{
		{"pane_pid=802&server_pid=801", http.StatusOK},
		{"pane_pid=809&server_pid=801", http.StatusNotFound},
		{"pane_pid=802&server_pid=809", http.StatusNotFound},
	} {
		response := httptest.NewRecorder()
		h.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/v1/panes/%2542/binding?"+test.query, nil))
		if response.Code != test.code {
			t.Fatalf("resolve %s: got %d want %d: %s", test.query, response.Code, test.code, response.Body)
		}
	}
	spec.Pane = "%43"
	request(first, 1, spec, hub.InstanceActivation{PreviousPane: "%42"}, http.StatusConflict)
	request(first, 1, spec, hub.InstanceActivation{PreviousPane: "%wrong", PreviousGone: true}, http.StatusConflict)
	request(first, 0, spec, hub.InstanceActivation{}, http.StatusConflict)
	request(first, 1, spec, hub.InstanceActivation{PreviousPane: "%42", PreviousGone: true}, http.StatusCreated)
	conflict(t, f.hub.SetInstanceStatus(f.ctx, actor, "idle"))

	var instanceRole hub.DashboardRole
	dashboard, err := f.hub.Dashboard(f.ctx, workspace)
	ok(t, err)
	for _, entry := range dashboard.Roles {
		if entry.Role.ID == first {
			instanceRole = entry
		}
	}
	if instanceRole.Instance == nil || instanceRole.Instance.Pane != "%43" || instanceRole.Instance.Status != "unknown" {
		t.Fatalf("unexpected adopted instance: %+v", instanceRole.Instance)
	}
	var process hub.AdoptedProcess
	ok(t, json.Unmarshal(instanceRole.Instance.Process, &process))
	if !process.Adopted || process.TmuxServerPID != 801 || process.PanePID != 802 {
		t.Fatalf("missing adopted process identity: %+v", process)
	}
}
