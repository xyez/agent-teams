package hub_test

import (
	"database/sql"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"agent-teams/internal/hub"
)

func TestTaskClosedNoticeCarriesBoundedDeliveryAndActs(t *testing.T) {
	f := setup(t)
	role, err := f.hub.Role(f.ctx, f.actor.WorkspaceID, f.actor.RoleID)
	ok(t, err)
	role.Subscriptions = json.RawMessage(`{"events":["task.closed"]}`)
	_, err = f.hub.PutRole(f.ctx, role)
	ok(t, err)
	handoff, err := json.Marshal(map[string]string{"title": "  完成\n\t" + strings.Repeat("任务", 60)})
	ok(t, err)
	id, err := f.hub.CreateTask(f.ctx, f.actor.WorkspaceID, hub.TaskSpec{OwnerRoleID: f.actor.RoleID, Handoff: handoff})
	ok(t, err)
	ok(t, f.hub.Claim(f.ctx, f.actor, id, 1))
	ok(t, f.hub.Deliver(f.ctx, f.actor, id, 1, strings.Repeat("交付", 400)))
	ok(t, f.hub.CloseTask(f.ctx, f.actor.WorkspaceID, id, 1))
	inbox, err := f.hub.Inbox(f.ctx, f.actor.WorkspaceID, f.actor.RoleID, 0, 10)
	ok(t, err)
	if len(inbox) != 1 {
		t.Fatal(inbox)
	}
	var notice struct{ Data map[string]any }
	ok(t, json.Unmarshal(inbox[0].Payload, &notice))
	var raw string
	ok(t, f.store.Reader().QueryRowContext(f.ctx, "SELECT data_json FROM events WHERE type='task.closed' AND entity_id=?", id).Scan(&raw))
	var data map[string]any
	ok(t, json.Unmarshal([]byte(raw), &data))
	title := []rune("完成 " + strings.Repeat("任务", 60))
	delivery := []rune(strings.Repeat("交付", 400))
	want := map[string]any{"owner_role_id": float64(f.actor.RoleID), "contract_version": float64(1), "state": "closed", "title": string(title[:99]) + "…", "delivery_ref": string(delivery[:599]) + "…"}
	if !reflect.DeepEqual(data, want) || !reflect.DeepEqual(notice.Data, want) {
		t.Fatalf("event=%s notice=%s", raw, inbox[0].Payload)
	}
	ok(t, f.hub.Acknowledge(f.ctx, f.actor, inbox[0].ID))
	ok(t, f.hub.Act(f.ctx, f.actor, inbox[0].ID))
	message, err := f.hub.Message(f.ctx, f.actor.WorkspaceID, inbox[0].ID)
	ok(t, err)
	if message.State != "acted" {
		t.Fatal(message)
	}
}

func TestTaskClosedNoticeOmitsAbsentOrNonStringSummary(t *testing.T) {
	for _, handoff := range []string{`{}`, `{"title":42}`, `[]`} {
		t.Run(handoff, func(t *testing.T) {
			f := setup(t)
			id, err := f.hub.CreateTask(f.ctx, f.actor.WorkspaceID, hub.TaskSpec{OwnerRoleID: f.actor.RoleID, Handoff: json.RawMessage(handoff)})
			ok(t, err)
			// Existing delivered rows may have no delivery reference.
			ok(t, f.store.Write(f.ctx, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(f.ctx, "UPDATE tasks SET state='delivered' WHERE id=?", id)
				return err
			}))
			ok(t, f.hub.CloseTask(f.ctx, f.actor.WorkspaceID, id, 1))
			var raw string
			ok(t, f.store.Reader().QueryRowContext(f.ctx, "SELECT data_json FROM events WHERE type='task.closed' AND entity_id=?", id).Scan(&raw))
			var data map[string]any
			ok(t, json.Unmarshal([]byte(raw), &data))
			if data["title"] != nil || data["delivery_ref"] != nil || data["owner_role_id"] != float64(f.actor.RoleID) || data["state"] != "closed" {
				t.Fatal(raw)
			}
		})
	}
}
