package hub_test

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"agent-teams/internal/hub"
)

func deliveredReturnFixture(t *testing.T, f fixture, review bool) (int64, hub.Actor) {
	t.Helper()
	var reviewer hub.Actor
	if review {
		reviewer = nextOwner(t, f)
		role, err := f.hub.Role(f.ctx, f.actor.WorkspaceID, f.actor.RoleID)
		ok(t, err)
		role.Policy = json.RawMessage(`{"review_role":"next"}`)
		_, err = f.hub.PutRole(f.ctx, role)
		ok(t, err)
	}
	id := f.task(t)
	ok(t, f.hub.Claim(f.ctx, f.actor, id, 1))
	ok(t, f.hub.Deliver(f.ctx, f.actor, id, 1, "commit fixture"))
	return id, reviewer
}

func TestTaskReturnQueuesOwnerNoticeForReviewerAndOperator(t *testing.T) {
	for _, review := range []bool{true, false} {
		t.Run(fmt.Sprintf("reviewer=%t", review), func(t *testing.T) {
			f := setup(t)
			id, reviewer := deliveredReturnFixture(t, f, review)
			changed := f.hub.Changed()
			reason := "任务已重新打开"
			if review {
				reason = "please fix the focused test"
				ok(t, f.hub.ReturnTask(f.ctx, reviewer, id, 1, 0, reason))
			} else {
				ok(t, f.hub.Reopen(f.ctx, f.actor.WorkspaceID, id, 1, json.RawMessage(`{"goal":"rework"}`)))
			}
			select {
			case <-changed:
			default:
				t.Fatal("return did not publish committed change")
			}
			messages, err := f.hub.Inbox(f.ctx, f.actor.WorkspaceID, f.actor.RoleID, 0, 100)
			ok(t, err)
			if len(messages) != 1 {
				t.Fatalf("want one owner notice: %+v", messages)
			}
			message := messages[0]
			if message.SenderRoleID.Int64 != reviewer.RoleID || message.SenderRoleID.Valid != review || message.RecipientRoleID != f.actor.RoleID || message.TaskID.Int64 != id || !message.TaskID.Valid || message.State != "queued" || message.Key != fmt.Sprintf("task-returned:%d:2", id) {
				t.Fatalf("wrong return notice: %+v", message)
			}
			var payload struct {
				Type, Subject, Body, Reason string
				Version                     int64 `json:"contract_version"`
			}
			ok(t, json.Unmarshal(message.Payload, &payload))
			if payload.Type != "task.returned" || payload.Version != 2 || payload.Reason != reason || !strings.Contains(payload.Body, reason) || !strings.Contains(payload.Subject, fmt.Sprint(id)) {
				t.Fatalf("wrong payload: %s", message.Payload)
			}
			if countEvents(t, f, "message.queued", message.ID) != 1 {
				t.Fatal("notice event missing or repeated")
			}
			ok(t, f.hub.Claim(f.ctx, f.actor, id, 2))
		})
	}
}

func TestTaskReturnNoticeFailureRollsBackTaskAndLinkedReceipt(t *testing.T) {
	f := setup(t)
	id, reviewer := deliveredReturnFixture(t, f, true)
	inbox, err := f.hub.Inbox(f.ctx, f.actor.WorkspaceID, reviewer.RoleID, 0, 100)
	ok(t, err)
	if len(inbox) != 1 {
		t.Fatalf("review request missing: %+v", inbox)
	}
	linked := inbox[0].ID
	ok(t, f.hub.Acknowledge(f.ctx, reviewer, linked))
	before, err := f.hub.Task(f.ctx, f.actor.WorkspaceID, id)
	ok(t, err)
	events, err := f.hub.Events(f.ctx, f.actor.WorkspaceID, 0, 100)
	ok(t, err)
	ok(t, f.store.Write(f.ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(f.ctx, `CREATE TRIGGER fail_return_notice BEFORE INSERT ON messages WHEN NEW.idempotency_key LIKE 'task-returned:%' BEGIN SELECT RAISE(ABORT,'fixture return notice failure'); END`)
		return err
	}))
	if err := f.hub.ReturnTask(f.ctx, reviewer, id, 1, linked, "fix rollback"); err == nil {
		t.Fatal("failed notice committed task return")
	}
	after, err := f.hub.Task(f.ctx, f.actor.WorkspaceID, id)
	ok(t, err)
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("task changed after failed notice: %+v -> %+v", before, after)
	}
	message, err := f.hub.Message(f.ctx, f.actor.WorkspaceID, linked)
	ok(t, err)
	if message.State != "pulled" || message.ActedAt.Valid {
		t.Fatalf("linked receipt escaped rollback: %+v", message)
	}
	afterEvents, err := f.hub.Events(f.ctx, f.actor.WorkspaceID, 0, 100)
	ok(t, err)
	if !reflect.DeepEqual(events, afterEvents) {
		t.Fatal("return audit escaped rollback")
	}
	var count int
	ok(t, f.store.Reader().QueryRowContext(f.ctx, "SELECT count(*) FROM messages").Scan(&count))
	if count != 1 {
		t.Fatalf("notice escaped rollback: messages=%d", count)
	}
}
