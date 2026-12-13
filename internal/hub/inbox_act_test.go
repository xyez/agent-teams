package hub_test

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"agent-teams/internal/hub"
)

func TestInboxActCannotBypassActiveTaskAudit(t *testing.T) {
	f := setup(t)
	task := f.task(t)
	message, err := f.hub.Send(f.ctx, hub.Actor{WorkspaceID: f.actor.WorkspaceID}, hub.MessageSpec{RecipientRoleID: f.actor.RoleID, TaskID: task, Key: "dispatch", Payload: json.RawMessage(`{"body":"do task"}`)})
	ok(t, err)
	ok(t, f.hub.Acknowledge(f.ctx, f.actor, message))
	conflict(t, f.hub.Act(f.ctx, f.actor, message))
}

func linkedInboxMessage(t *testing.T, f fixture, task int64, key string, payload json.RawMessage) int64 {
	t.Helper()
	id, err := f.hub.Send(f.ctx, hub.Actor{WorkspaceID: f.actor.WorkspaceID}, hub.MessageSpec{RecipientRoleID: f.actor.RoleID, TaskID: task, Key: key, Payload: payload})
	ok(t, err)
	return id
}

func TestInboxActRequiresAckAndClosedOrCancelledTask(t *testing.T) {
	for _, state := range []string{"open", "claimed", "blocked", "dependency blocked", "delivered", "closed", "cancelled"} {
		t.Run(state, func(t *testing.T) {
			f := setup(t)
			task, _ := amendmentTask(t, f, state)
			id := linkedInboxMessage(t, f, task, "dispatch", json.RawMessage(`{"body":"task work"}`))
			conflict(t, f.hub.ActMany(f.ctx, f.actor, []int64{id}))
			ok(t, f.hub.Acknowledge(f.ctx, f.actor, id))
			err := f.hub.ActMany(f.ctx, f.actor, []int64{id, id})
			terminal := state == "closed" || state == "cancelled"
			if terminal {
				ok(t, err)
				ok(t, f.hub.Act(f.ctx, f.actor, id))
			} else {
				conflict(t, err)
			}
			message, err := f.hub.Message(f.ctx, f.actor.WorkspaceID, id)
			ok(t, err)
			want := "pulled"
			if terminal {
				want = "acted"
			}
			if message.State != want || message.ActedAt.Valid != terminal {
				t.Fatalf("message %+v", message)
			}
			count := 0
			if terminal {
				count = 1
			}
			if countEvents(t, f, "message.acted", id) != count {
				t.Fatal("incorrect acted event count")
			}
		})
	}
}

func TestInboxActAuthenticatesSubscriptionNoticesNotPayloadImitations(t *testing.T) {
	f := setup(t)
	role, err := f.hub.Role(f.ctx, f.actor.WorkspaceID, f.actor.RoleID)
	ok(t, err)
	role.Subscriptions = json.RawMessage(`{"events":["task.claimed"]}`)
	_, err = f.hub.PutRole(f.ctx, role)
	ok(t, err)
	task := f.task(t)
	ok(t, f.hub.Claim(f.ctx, f.actor, task, 1))
	inbox, err := f.hub.Inbox(f.ctx, f.actor.WorkspaceID, f.actor.RoleID, 0, 100)
	ok(t, err)
	if len(inbox) != 1 || !strings.HasPrefix(inbox[0].Key, "subscription:") || inbox[0].TaskID.Int64 != task {
		t.Fatalf("real subscription missing %+v", inbox)
	}
	notice := inbox[0].ID
	forged := linkedInboxMessage(t, f, task, "ordinary-key", json.RawMessage(`{"event_seq":123,"type":"task.claimed","body":"looks like an event"}`))
	_, err = f.hub.Send(f.ctx, hub.Actor{WorkspaceID: f.actor.WorkspaceID}, hub.MessageSpec{RecipientRoleID: f.actor.RoleID, TaskID: task, Key: fmt.Sprintf("subscription:123:%d", f.actor.RoleID), Payload: json.RawMessage(`{"event_seq":123,"type":"task.claimed"}`)})
	if !errors.Is(err, hub.ErrInvalid) {
		t.Fatalf("reserved subscription key was forgeable: %v", err)
	}
	ok(t, f.hub.AcknowledgeMany(f.ctx, f.actor, []int64{notice, forged}))
	conflict(t, f.hub.ActMany(f.ctx, f.actor, []int64{forged}))
	ok(t, f.hub.ActMany(f.ctx, f.actor, []int64{notice}))
	active, err := f.hub.Task(f.ctx, f.actor.WorkspaceID, task)
	ok(t, err)
	if active.State != "claimed" || active.ContractVersion != 1 {
		t.Fatal(active)
	}
	// A direct internal task.amended notice is not a subscription capability.
	ok(t, f.hub.Amend(f.ctx, f.actor.WorkspaceID, task, 1, hub.TaskAmendment{Handoff: json.RawMessage(`{"goal":"revised"}`)}))
	amended := amendmentMessages(t, f, f.actor.RoleID)
	if len(amended) != 1 {
		t.Fatal(amended)
	}
	ok(t, f.hub.Acknowledge(f.ctx, f.actor, amended[0].ID))
	conflict(t, f.hub.ActMany(f.ctx, f.actor, []int64{amended[0].ID}))
	ok(t, f.hub.Deliver(f.ctx, f.actor, task, 2, "artifact"))
	ok(t, f.hub.CloseTask(f.ctx, f.actor.WorkspaceID, task, 2))
	ok(t, f.hub.ActMany(f.ctx, f.actor, []int64{forged, amended[0].ID}))
}

func TestInboxActSubscriptionKeyMustMatchSequenceAndRecipient(t *testing.T) {
	for _, tc := range []struct{ name, key, payload string }{
		{"wrong sequence", "subscription:5:1", `{"event_seq":6,"type":"task.created"}`},
		{"wrong recipient", "subscription:5:999", `{"event_seq":5,"type":"task.created"}`},
		{"extra key suffix", "subscription:5:1:extra", `{"event_seq":5,"type":"task.created"}`},
		{"missing type", "subscription:5:1", `{"event_seq":5}`},
		{"zero sequence", "subscription:0:1", `{"event_seq":0,"type":"task.created"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			task := f.task(t)
			id := linkedInboxMessage(t, f, task, "ordinary", json.RawMessage(tc.payload))
			ok(t, f.hub.Acknowledge(f.ctx, f.actor, id))
			// Simulate malformed internal data; external Send already rejects this prefix.
			ok(t, f.store.Write(f.ctx, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(f.ctx, "UPDATE messages SET idempotency_key=? WHERE id=?", tc.key, id)
				return err
			}))
			conflict(t, f.hub.ActMany(f.ctx, f.actor, []int64{id}))
		})
	}
}

func TestInboxActBatchesAreAtomicAndKeepRecipientGenerationFences(t *testing.T) {
	f := setup(t)
	plain := f.send(t, "plain", `{"body":"pure message"}`)
	task := f.task(t)
	dispatch := linkedInboxMessage(t, f, task, "dispatch", json.RawMessage(`{"body":"active work"}`))
	ok(t, f.hub.AcknowledgeMany(f.ctx, f.actor, []int64{plain, dispatch}))
	conflict(t, f.hub.ActMany(f.ctx, f.actor, []int64{plain, dispatch}))
	message, err := f.hub.Message(f.ctx, f.actor.WorkspaceID, plain)
	ok(t, err)
	if message.State != "pulled" || message.ActedAt.Valid || countEvents(t, f, "message.acted", plain) != 0 {
		t.Fatalf("partial batch escaped rollback %+v", message)
	}
	nextRole := nextOwner(t, f)
	if err := f.hub.ActMany(f.ctx, nextRole, []int64{plain}); !errors.Is(err, hub.ErrNotFound) {
		t.Fatalf("foreign recipient: %v", err)
	}
	ok(t, f.hub.ActMany(f.ctx, f.actor, []int64{plain, plain}))
	before, err := f.hub.Message(f.ctx, f.actor.WorkspaceID, plain)
	ok(t, err)
	current, err := f.hub.Activate(f.ctx, f.actor, hub.InstanceSpec{Adapter: "fixture"}, json.RawMessage(`{}`))
	ok(t, err)
	conflict(t, f.hub.ActMany(f.ctx, f.actor, []int64{plain}))
	ok(t, f.hub.ActMany(f.ctx, current, []int64{plain, plain}))
	after, err := f.hub.Message(f.ctx, f.actor.WorkspaceID, plain)
	ok(t, err)
	if after.ActedAt != before.ActedAt || countEvents(t, f, "message.acted", plain) != 1 {
		t.Fatal("idempotent act rewrote evidence")
	}
	otherWorkspace, err := f.hub.CreateWorkspace(f.ctx, "other", t.TempDir(), nil)
	ok(t, err)
	role, err := f.hub.CreateRole(f.ctx, otherWorkspace, "other", "codex", "")
	ok(t, err)
	foreign, err := f.hub.Activate(f.ctx, hub.Actor{WorkspaceID: otherWorkspace, RoleID: role}, hub.InstanceSpec{Adapter: "fixture"}, nil)
	ok(t, err)
	if err := f.hub.ActMany(f.ctx, foreign, []int64{plain}); !errors.Is(err, hub.ErrNotFound) {
		t.Fatalf("cross-workspace act: %v", err)
	}
	fresh := f.send(t, "fresh", `{}`)
	ok(t, f.hub.Acknowledge(f.ctx, current, fresh))
	if err := f.hub.ActMany(f.ctx, current, []int64{fresh, 999999}); !errors.Is(err, hub.ErrNotFound) {
		t.Fatalf("missing recipient message: %v", err)
	}
	message, err = f.hub.Message(f.ctx, f.actor.WorkspaceID, fresh)
	ok(t, err)
	if message.State != "pulled" || message.ActedAt.Valid || countEvents(t, f, "message.acted", fresh) != 0 {
		t.Fatal(message)
	}
}

func TestInboxActValidatesRequiredBoundedPositiveIDs(t *testing.T) {
	f := setup(t)
	for _, ids := range [][]int64{nil, {}, make([]int64, 101), {0}, {-1}} {
		if err := f.hub.ActMany(f.ctx, f.actor, ids); !errors.Is(err, hub.ErrInvalid) {
			t.Fatalf("ids=%v err=%v", ids, err)
		}
	}
}

func TestTaskActionsCanStillActOnLinkedActiveTaskMessages(t *testing.T) {
	for _, action := range []string{"deliver", "block", "close"} {
		t.Run(action, func(t *testing.T) {
			f := setup(t)
			task := f.task(t)
			id := linkedInboxMessage(t, f, task, "dispatch", json.RawMessage(`{"body":"task work"}`))
			ok(t, f.hub.Acknowledge(f.ctx, f.actor, id))
			ok(t, f.hub.Claim(f.ctx, f.actor, task, 1))
			switch action {
			case "deliver":
				ok(t, f.hub.DeliverWithMessage(f.ctx, f.actor, task, 1, id, "artifact"))
			case "block":
				ok(t, f.hub.BlockWithMessage(f.ctx, f.actor, task, 1, id, "blocked evidence"))
			case "close":
				ok(t, f.hub.Deliver(f.ctx, f.actor, task, 1, "artifact"))
				ok(t, f.hub.CloseWithMessage(f.ctx, f.actor, task, 1, id))
			}
			message, err := f.hub.Message(f.ctx, f.actor.WorkspaceID, id)
			ok(t, err)
			if message.State != "acted" || countEvents(t, f, "message.acted", id) != 1 {
				t.Fatal(message)
			}
			ok(t, f.hub.ActMany(f.ctx, f.actor, []int64{id}))
		})
	}
}

func TestHTTPInboxActRequiresIDsAndBoundRecipient(t *testing.T) {
	for _, name := range []string{"valid", "missing ids", "stale generation", "foreign recipient"} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			id := f.send(t, "plain", `{}`)
			ok(t, f.hub.Acknowledge(f.ctx, f.actor, id))
			input := map[string]any{"role_id": f.actor.RoleID, "generation": f.actor.Generation, "ids": []int64{id}}
			want := http.StatusOK
			switch name {
			case "missing ids":
				delete(input, "ids")
				want = http.StatusBadRequest
			case "stale generation":
				input["generation"] = f.actor.Generation + 1
				want = http.StatusConflict
			case "foreign recipient":
				other := nextOwner(t, f)
				input["role_id"] = other.RoleID
				input["generation"] = other.Generation
				want = http.StatusNotFound
			}
			raw, err := json.Marshal(input)
			ok(t, err)
			response := httptest.NewRecorder()
			hub.NewHTTPHandler(f.hub).ServeHTTP(response, httptest.NewRequest(http.MethodPost, fmt.Sprintf("/v1/workspaces/%d/messages/act", f.actor.WorkspaceID), bytes.NewReader(raw)))
			if response.Code != want {
				t.Fatalf("HTTP%d want %d: %s", response.Code, want, response.Body.String())
			}
		})
	}
}
