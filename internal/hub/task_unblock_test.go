package hub_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"agent-teams/internal/hub"
)

func blockedTask(t *testing.T, f fixture) int64 {
	t.Helper()
	id := f.task(t)
	ok(t, f.hub.Claim(f.ctx, f.actor, id, 1))
	ok(t, f.hub.Block(f.ctx, f.actor, id, 1, "waiting for operator"))
	return id
}

func unblockCase(t *testing.T, f fixture, name string) (int64, hub.Actor, int64) {
	t.Helper()
	id := blockedTask(t, f)
	actor, version := f.actor, int64(1)
	switch name {
	case "operator":
		actor = hub.Actor{WorkspaceID: actor.WorkspaceID}
	case "wrong version":
		version++
		actor = hub.Actor{WorkspaceID: actor.WorkspaceID}
	case "wrong owner", "commander":
		role, err := f.hub.CreateRole(f.ctx, actor.WorkspaceID, "other", "codex", "")
		ok(t, err)
		actor, err = f.hub.Activate(f.ctx, hub.Actor{WorkspaceID: actor.WorkspaceID, RoleID: role}, hub.InstanceSpec{Adapter: "fixture"}, nil)
		ok(t, err)
		if name == "commander" {
			config, err := f.hub.Role(f.ctx, actor.WorkspaceID, actor.RoleID)
			ok(t, err)
			config.Policy = json.RawMessage(`{"commander":true}`)
			_, err = f.hub.PutRole(f.ctx, config)
			ok(t, err)
		}
	case "stale generation":
		_, err := f.hub.Activate(f.ctx, actor, hub.InstanceSpec{Adapter: "fixture"}, json.RawMessage(`{}`))
		ok(t, err)
	case "dependency":
		id = f.task(t, f.task(t))
		actor = hub.Actor{WorkspaceID: actor.WorkspaceID}
	case "generation without role":
		actor.RoleID = 0
	}
	return id, actor, version
}

func TestOperatorUnblockPreservesTaskFences(t *testing.T) {
	for _, name := range []string{"operator", "instance", "commander", "wrong version", "wrong owner", "stale generation", "dependency"} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			id, actor, version := unblockCase(t, f, name)
			err := f.hub.Unblock(f.ctx, actor, id, version)
			if name != "operator" && name != "instance" && name != "commander" {
				if !errors.Is(err, hub.ErrConflict) {
					t.Fatalf("want conflict, got %v", err)
				}
				task, readErr := f.hub.Task(f.ctx, f.actor.WorkspaceID, id)
				ok(t, readErr)
				if task.State != "blocked" {
					t.Fatalf("rejected unblock changed state: %+v", task)
				}
				return
			}
			ok(t, err)
			task, err := f.hub.Task(f.ctx, actor.WorkspaceID, id)
			ok(t, err)
			if task.State != "claimed" || task.BlockReason.Valid || !task.ClaimGeneration.Valid {
				t.Fatalf("bad unblocked task: %+v", task)
			}
		})
	}
}

func TestHTTPUnblockOperatorAndInstanceValidation(t *testing.T) {
	for _, name := range []string{"operator", "instance", "commander", "wrong version", "wrong owner", "stale generation", "dependency", "generation without role"} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			id, actor, version := unblockCase(t, f, name)
			data, err := json.Marshal(map[string]int64{"role_id": actor.RoleID, "generation": actor.Generation, "contract_version": version})
			ok(t, err)
			response := httptest.NewRecorder()
			hub.NewHTTPHandler(f.hub).ServeHTTP(response, httptest.NewRequest(http.MethodPost,
				fmt.Sprintf("/v1/workspaces/%d/tasks/%d/unblock", actor.WorkspaceID, id), bytes.NewReader(data)))
			want := http.StatusConflict
			if name == "operator" || name == "instance" || name == "commander" {
				want = http.StatusOK
			}
			if name == "generation without role" {
				want = http.StatusBadRequest
			}
			if response.Code != want {
				t.Fatalf("HTTP %d, want %d: %s", response.Code, want, response.Body.String())
			}
		})
	}
}

func TestHTTPReopenRemainsVersionedOperatorAction(t *testing.T) {
	for _, name := range []string{"operator", "instance", "wrong version", "generation without role"} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			id := f.task(t)
			ok(t, f.hub.Claim(f.ctx, f.actor, id, 1))
			ok(t, f.hub.Deliver(f.ctx, f.actor, id, 1, "artifact"))
			actor := hub.Actor{WorkspaceID: f.actor.WorkspaceID}
			version, want := int64(1), http.StatusOK
			switch name {
			case "instance":
				actor, want = f.actor, http.StatusConflict
			case "wrong version":
				version, want = 2, http.StatusConflict
			case "generation without role":
				actor.Generation, want = f.actor.Generation, http.StatusBadRequest
			}
			handoff := json.RawMessage(`{"goal":"revised","unknown":{"number":9007199254740993}}`)
			data, err := json.Marshal(struct {
				Role       int64           `json:"role_id"`
				Generation int64           `json:"generation"`
				Version    int64           `json:"contract_version"`
				Handoff    json.RawMessage `json:"handoff"`
			}{actor.RoleID, actor.Generation, version, handoff})
			ok(t, err)
			response := httptest.NewRecorder()
			hub.NewHTTPHandler(f.hub).ServeHTTP(response, httptest.NewRequest(http.MethodPost,
				fmt.Sprintf("/v1/workspaces/%d/tasks/%d/reopen", actor.WorkspaceID, id), bytes.NewReader(data)))
			if response.Code != want {
				t.Fatalf("HTTP %d, want %d: %s", response.Code, want, response.Body.String())
			}
			task, err := f.hub.Task(f.ctx, actor.WorkspaceID, id)
			ok(t, err)
			if want == http.StatusOK {
				if task.State != "open" || task.ContractVersion != 2 || task.ClaimGeneration.Valid || !bytes.Equal(task.Handoff, handoff) {
					t.Fatalf("bad reopened task: %+v", task)
				}
			} else if task.State != "delivered" || task.ContractVersion != 1 {
				t.Fatalf("rejected reopen changed task: %+v", task)
			}
		})
	}
}
