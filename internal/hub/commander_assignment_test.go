package hub_test

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"agent-teams/internal/hub"
)

func TestCommanderCreateQueuesAssignment(t *testing.T) {
	for _, dependencies := range []bool{false, true} {
		t.Run(fmt.Sprintf("dependencies=%t", dependencies), func(t *testing.T) {
			f := setup(t)
			commander, err := f.hub.Role(f.ctx, f.actor.WorkspaceID, f.actor.RoleID)
			ok(t, err)
			commander.Policy = json.RawMessage(`{"commander":true}`)
			_, err = f.hub.PutRole(f.ctx, commander)
			ok(t, err)
			owner := nextOwner(t, f)
			prerequisite, err := f.hub.CreateTask(f.ctx, f.actor.WorkspaceID, hub.TaskSpec{OwnerRoleID: owner.RoleID})
			ok(t, err)
			messages, err := f.hub.Inbox(f.ctx, f.actor.WorkspaceID, owner.RoleID, 0, 100)
			ok(t, err)
			if len(messages) != 0 {
				t.Fatal("operator create unexpectedly queued assignment")
			}
			spec := hub.TaskSpec{OwnerRoleID: owner.RoleID, Handoff: json.RawMessage(`{"title":"inspect dispatch","goal":"verify native wake","unrelated":"not copied"}`)}
			if dependencies {
				spec.Prerequisites = []int64{prerequisite}
			}
			changed := f.hub.Changed()
			id, err := f.hub.CommanderCreateTask(f.ctx, f.actor, spec)
			ok(t, err)
			select {
			case <-changed:
			default:
				t.Fatal("committed create did not notify dispatcher")
			}
			messages, err = f.hub.Inbox(f.ctx, f.actor.WorkspaceID, owner.RoleID, 0, 100)
			ok(t, err)
			if len(messages) != 1 {
				t.Fatalf("want one assignment, got %+v", messages)
			}
			message := messages[0]
			if !message.SenderRoleID.Valid || message.SenderRoleID.Int64 != f.actor.RoleID || message.RecipientRoleID != owner.RoleID || !message.TaskID.Valid || message.TaskID.Int64 != id || message.State != "queued" || message.Key != fmt.Sprintf("task-assigned:%d", id) {
				t.Fatalf("incorrect assignment: %+v", message)
			}
			var payload struct {
				Subject, Body string
				Version       int64 `json:"contract_version"`
			}
			ok(t, json.Unmarshal(message.Payload, &payload))
			if !strings.Contains(payload.Subject, "inspect dispatch") || !strings.Contains(payload.Subject, fmt.Sprint(id)) || !strings.Contains(payload.Body, "verify native wake") || !strings.Contains(payload.Body, fmt.Sprint(id)) || payload.Version != 1 || strings.Contains(string(message.Payload), "not copied") {
				t.Fatalf("incorrect summary: %s", message.Payload)
			}
			if countEvents(t, f, "message.queued", message.ID) != 1 {
				t.Fatal("assignment audit missing or duplicated")
			}
		})
	}
}

func TestCommanderAssignmentFailureRollsBackTask(t *testing.T) {
	f := setup(t)
	role, err := f.hub.Role(f.ctx, f.actor.WorkspaceID, f.actor.RoleID)
	ok(t, err)
	role.Policy = json.RawMessage(`{"commander":true}`)
	_, err = f.hub.PutRole(f.ctx, role)
	ok(t, err)
	ok(t, f.store.Write(f.ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(f.ctx, `CREATE TRIGGER fail_assignment BEFORE INSERT ON messages WHEN NEW.idempotency_key LIKE 'task-assigned:%' BEGIN SELECT RAISE(ABORT,'fixture assignment failure'); END`)
		return err
	}))
	id, err := f.hub.CommanderCreateTask(f.ctx, f.actor, hub.TaskSpec{OwnerRoleID: role.ID, Handoff: json.RawMessage(`{"goal":"rollback"}`)})
	if err == nil || id != 0 {
		t.Fatalf("assignment failure committed task: id=%d err=%v", id, err)
	}
	for _, query := range []string{"SELECT count(*) FROM tasks", "SELECT count(*) FROM messages", "SELECT count(*) FROM events WHERE type IN ('task.created','message.queued')"} {
		var count int
		ok(t, f.store.Reader().QueryRowContext(f.ctx, query).Scan(&count))
		if count != 0 {
			t.Fatalf("transaction escaped rollback: %s count=%d", query, count)
		}
	}
}
