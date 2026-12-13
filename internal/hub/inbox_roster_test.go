package hub_test

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"agent-teams/internal/hub"
)

func rosterInbox(t *testing.T, f fixture, roster bool, generation int64) *httptest.ResponseRecorder {
	t.Helper()
	path := fmt.Sprintf("/v1/workspaces/%d/roles/%d/inbox?generation=%d", f.actor.WorkspaceID, f.actor.RoleID, generation)
	if roster {
		path += "&roster=1"
	}
	response := httptest.NewRecorder()
	hub.NewHTTPHandler(f.hub).ServeHTTP(response, httptest.NewRequest("GET", path, nil))
	return response
}

func TestCommanderInboxRosterIsMinimalScopedAndKeepsDefaultArray(t *testing.T) {
	f := setup(t)
	role, err := f.hub.Role(f.ctx, f.actor.WorkspaceID, f.actor.RoleID)
	ok(t, err)
	role.Policy = json.RawMessage(`{"commander":true,"env":{"SECRET":"private"}}`)
	_, err = f.hub.PutRole(f.ctx, role)
	ok(t, err)
	f.send(t, "commander-message", `{"body":"hello"}`)
	worker := nextOwner(t, f)
	worker, err = f.hub.Activate(f.ctx, worker, hub.InstanceSpec{Adapter: "fixture", Status: "waiting"}, json.RawMessage(`{}`))
	ok(t, err)
	role, err = f.hub.Role(f.ctx, f.actor.WorkspaceID, worker.RoleID)
	ok(t, err)
	role.Policy = json.RawMessage(`{"mode":"on_demand","program":"secret-program"}`)
	_, err = f.hub.PutRole(f.ctx, role)
	ok(t, err)
	standby, err := f.hub.CreateRole(f.ctx, f.actor.WorkspaceID, "standby", "agy", "private duties")
	ok(t, err)
	deleted, err := f.hub.CreateRole(f.ctx, f.actor.WorkspaceID, "deleted", "agy", "")
	ok(t, err)
	ok(t, f.hub.DeleteRole(f.ctx, f.actor.WorkspaceID, deleted))
	other, err := f.hub.CreateWorkspace(f.ctx, "outside", t.TempDir(), nil)
	ok(t, err)
	_, err = f.hub.CreateRole(f.ctx, other, "outside-role", "codex", "")
	ok(t, err)
	var tasks []int64
	for range 4 {
		id, err := f.hub.CreateTask(f.ctx, f.actor.WorkspaceID, hub.TaskSpec{OwnerRoleID: worker.RoleID, Handoff: json.RawMessage(`{"goal":"private task detail"}`)})
		ok(t, err)
		tasks = append(tasks, id)
	}
	var messages []int64
	for _, state := range []string{"queued", "notified", "pulled", "acted"} {
		id, err := f.hub.Send(f.ctx, hub.Actor{WorkspaceID: f.actor.WorkspaceID}, hub.MessageSpec{RecipientRoleID: worker.RoleID, Key: "roster-" + state, Payload: json.RawMessage(`{}`)})
		ok(t, err)
		messages = append(messages, id)
	}
	ok(t, f.store.Write(f.ctx, func(tx *sql.Tx) error {
		for i, state := range []string{"queued", "notified", "pulled", "acted"} {
			if _, err := tx.ExecContext(f.ctx, "UPDATE messages SET state=? WHERE id=?", state, messages[i]); err != nil {
				return err
			}
		}
		for i, stamp := range []string{"2030-01-01T00:00:00Z", "2030-01-01T00:00:00Z", "2020-01-01T00:00:00Z", "2040-01-01T00:00:00Z"} {
			state := "open"
			if i == 3 {
				state = "closed"
			}
			if _, err := tx.ExecContext(f.ctx, "UPDATE tasks SET updated_at=?,state=? WHERE id=?", stamp, state, tasks[i]); err != nil {
				return err
			}
		}
		return nil
	}))
	response := rosterInbox(t, f, true, f.actor.Generation)
	if response.Code != 200 {
		t.Fatalf("%d %s", response.Code, response.Body)
	}
	var envelope struct {
		Items  []json.RawMessage            `json:"items"`
		Roster []map[string]json.RawMessage `json:"roster"`
	}
	ok(t, json.Unmarshal(response.Body.Bytes(), &envelope))
	if len(envelope.Items) != 1 || len(envelope.Roster) != 3 {
		t.Fatalf("unexpected summary: %s", response.Body)
	}
	for i, id := range []int64{f.actor.RoleID, worker.RoleID, standby} {
		row := envelope.Roster[i]
		if string(row["id"]) != fmt.Sprint(id) {
			t.Fatalf("roster not ID ordered: %s", response.Body)
		}
		for key := range row {
			switch key {
			case "id", "name", "mode", "status", "task_id", "unread":
			default:
				t.Fatalf("roster leaked %s", key)
			}
		}
	}
	workerRow := envelope.Roster[1]
	if string(workerRow["status"]) != `"waiting"` || string(workerRow["mode"]) != `"on_demand"` || string(workerRow["task_id"]) != fmt.Sprint(tasks[1]) || string(workerRow["unread"]) != "2" {
		t.Fatal(workerRow)
	}
	if string(envelope.Roster[2]["status"]) != `"offline"` || len(envelope.Roster[2]["task_id"]) != 0 {
		t.Fatal(envelope.Roster[2])
	}
	if strings.Contains(response.Body.String(), "private") || strings.Contains(response.Body.String(), "secret-program") {
		t.Fatal("roster leaked private content")
	}
	legacy := rosterInbox(t, f, false, f.actor.Generation)
	var items []json.RawMessage
	if legacy.Code != 200 || json.Unmarshal(legacy.Body.Bytes(), &items) != nil || len(items) != 1 {
		t.Fatalf("legacy array changed: %d %s", legacy.Code, legacy.Body)
	}
}

func TestInboxRosterIsOmittedForOrdinaryAndFencesOldGeneration(t *testing.T) {
	for _, old := range []bool{false, true} {
		t.Run(fmt.Sprintf("old=%t", old), func(t *testing.T) {
			f := setup(t)
			if old {
				role, err := f.hub.Role(f.ctx, f.actor.WorkspaceID, f.actor.RoleID)
				ok(t, err)
				role.Policy = json.RawMessage(`{"commander":true}`)
				_, err = f.hub.PutRole(f.ctx, role)
				ok(t, err)
				_, err = f.hub.Activate(f.ctx, f.actor, hub.InstanceSpec{Adapter: "fixture"}, json.RawMessage(`{}`))
				ok(t, err)
			}
			response := rosterInbox(t, f, true, f.actor.Generation)
			if old {
				if response.Code != 409 {
					t.Fatalf("%d %s", response.Code, response.Body)
				}
			} else {
				var envelope map[string]json.RawMessage
				if response.Code != 200 {
					t.Fatalf("%d %s", response.Code, response.Body)
				}
				ok(t, json.Unmarshal(response.Body.Bytes(), &envelope))
				if _, ok := envelope["items"]; !ok {
					t.Fatal(envelope)
				}
				if _, ok := envelope["roster"]; ok {
					t.Fatal("ordinary role received roster")
				}
			}
		})
	}
}

func TestCommanderRosterContextSamples(t *testing.T) {
	f := setup(t)
	role, err := f.hub.Role(f.ctx, f.actor.WorkspaceID, f.actor.RoleID)
	ok(t, err)
	role.Policy = json.RawMessage(`{"commander":true}`)
	_, err = f.hub.PutRole(f.ctx, role)
	ok(t, err)
	for _, sample := range []string{`{"percent":0,"total_tokens":210000,"input_tokens":123,"context_window":400000}`, `{}`, `null`} {
		ok(t, f.store.Write(f.ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(f.ctx, "UPDATE instances SET context_sample_json=? WHERE role_id=? AND generation=?", sample, f.actor.RoleID, f.actor.Generation)
			return err
		}))
		response := rosterInbox(t, f, true, f.actor.Generation)
		var envelope struct {
			Roster []map[string]json.RawMessage `json:"roster"`
		}
		ok(t, json.Unmarshal(response.Body.Bytes(), &envelope))
		if response.Code != 200 || len(envelope.Roster) != 1 {
			t.Fatalf("%d %s", response.Code, response.Body)
		}
		row := envelope.Roster[0]
		if strings.Contains(sample, "percent") {
			if string(row["context_percent"]) != "0" || string(row["context_tokens"]) != "210000" {
				t.Fatalf("missing context summary: %s", response.Body)
			}
		} else if row["context_percent"] != nil || row["context_tokens"] != nil {
			t.Fatalf("empty sample exposed: %s", response.Body)
		}
		if row["input_tokens"] != nil || row["context_window"] != nil {
			t.Fatal("leaked full sample")
		}
	}
}
