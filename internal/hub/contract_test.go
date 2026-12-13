package hub_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"agent-teams/internal/hub"
	"agent-teams/internal/store"
)

const (
	crashCode    = 37
	crashDBEnv   = "AGT_TEST_CRASH_DB"
	crashWSEnv   = "AGT_TEST_CRASH_WORKSPACE"
	crashRoleEnv = "AGT_TEST_CRASH_ROLE"
)

type fixture struct {
	ctx   context.Context
	path  string
	store *store.Store
	hub   *hub.Hub
	actor hub.Actor
}

func setup(t *testing.T) fixture {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "agt.db")
	db, err := store.Open(ctx, path)
	ok(t, err)
	t.Cleanup(func() { _ = db.Close() })
	h := hub.New(db)
	workspace, err := h.CreateWorkspace(ctx, "room", t.TempDir(), nil)
	ok(t, err)
	role, err := h.CreateRole(ctx, workspace, "developer", "codex", "")
	ok(t, err)
	actor, err := h.Activate(ctx, hub.Actor{WorkspaceID: workspace, RoleID: role}, hub.InstanceSpec{Adapter: "fixture"}, nil)
	ok(t, err)
	return fixture{ctx: ctx, path: path, store: db, hub: h, actor: actor}
}

func ok(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func conflict(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, hub.ErrConflict) {
		t.Fatalf("want conflict (HTTP 409), got %v", err)
	}
}

func (f fixture) task(t *testing.T, prerequisites ...int64) int64 {
	t.Helper()
	id, err := f.hub.CreateTask(f.ctx, f.actor.WorkspaceID,
		hub.TaskSpec{OwnerRoleID: f.actor.RoleID, Prerequisites: prerequisites})
	ok(t, err)
	return id
}

func (f fixture) send(t *testing.T, key, payload string) int64 {
	t.Helper()
	id, err := f.hub.Send(f.ctx, hub.Actor{WorkspaceID: f.actor.WorkspaceID},
		hub.MessageSpec{RecipientRoleID: f.actor.RoleID, Key: key, Payload: json.RawMessage(payload)})
	ok(t, err)
	return id
}

func countEvents(t *testing.T, f fixture, kind string, entityID int64) int {
	t.Helper()
	events, err := f.hub.Events(f.ctx, f.actor.WorkspaceID, 0, 100)
	ok(t, err)
	total := 0
	for _, event := range events {
		if event.EntityID == entityID && event.Type == kind {
			total++
		}
	}
	return total
}

func TestWALPoolAndWorkspaceForeignKeys(t *testing.T) {
	f := setup(t)
	// Read PRAGMAs on two simultaneous pool users, holding the first result open.
	openRows := make([]*sql.Rows, 0, 2)
	for range 2 {
		rows, err := f.store.Reader().QueryContext(f.ctx, `SELECT journal_mode,foreign_keys,timeout
			FROM pragma_journal_mode(),pragma_foreign_keys(),pragma_busy_timeout()`)
		ok(t, err)
		defer rows.Close()
		openRows = append(openRows, rows)
	}
	for _, rows := range openRows {
		if !rows.Next() {
			t.Fatalf("missing pragma row: %v", rows.Err())
		}
		var mode string
		var foreignKeys, busyTimeout int
		ok(t, rows.Scan(&mode, &foreignKeys, &busyTimeout))
		if mode != "wal" || foreignKeys != 1 || busyTimeout != 5000 {
			t.Fatalf("unexpected pragmas: mode=%q foreign_keys=%d busy_timeout=%d", mode, foreignKeys, busyTimeout)
		}
		ok(t, rows.Close())
	}

	other, err := f.hub.CreateWorkspace(f.ctx, "other", t.TempDir(), nil)
	ok(t, err)
	otherRole, err := f.hub.CreateRole(f.ctx, other, "developer", "claude", "")
	ok(t, err)
	_, err = f.hub.Send(f.ctx, hub.Actor{WorkspaceID: f.actor.WorkspaceID},
		hub.MessageSpec{RecipientRoleID: otherRole, Key: "foreign"})
	if err == nil {
		t.Fatal("cross-workspace message succeeded")
	}
	var count int
	ok(t, f.store.Reader().QueryRowContext(f.ctx, "SELECT count(*) FROM messages").Scan(&count))
	if count != 0 {
		t.Fatalf("unexpected persisted messages: %d", count)
	}
}

func TestConcurrentClaimExactlyOneWinner(t *testing.T) {
	f := setup(t)
	id := f.task(t)
	other, err := store.Open(f.ctx, f.path)
	ok(t, err)
	defer other.Close()
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, h := range []*hub.Hub{f.hub, hub.New(other)} {
		go func() {
			<-start
			results <- h.Claim(f.ctx, f.actor, id, 1)
		}()
	}
	close(start)
	var wins int
	for range 2 {
		if err := <-results; err == nil {
			wins++
		} else {
			conflict(t, err)
		}
	}
	task, err := f.hub.Task(f.ctx, f.actor.WorkspaceID, id)
	ok(t, err)
	if wins != 1 || task.State != "claimed" || countEvents(t, f, "task.claimed", id) != 1 {
		t.Fatalf("wins=%d task=%+v", wins, task)
	}
}

func TestIdempotentSendAndActivation(t *testing.T) {
	f := setup(t)
	id := f.send(t, "external-123", `{"b":2,"a":1}`)
	if repeat := f.send(t, "external-123", ` { "a":1, "b":2 } `); repeat != id {
		t.Fatalf("different receipt: %d != %d", repeat, id)
	}
	_, err := f.hub.Send(f.ctx, hub.Actor{WorkspaceID: f.actor.WorkspaceID},
		hub.MessageSpec{RecipientRoleID: f.actor.RoleID, Key: "external-123", Payload: json.RawMessage(`{"a":3}`)})
	conflict(t, err)
	other, err := f.hub.CreateWorkspace(f.ctx, "other-keys", t.TempDir(), nil)
	ok(t, err)
	otherRole, err := f.hub.CreateRole(f.ctx, other, "developer", "claude", "")
	ok(t, err)
	otherID, err := f.hub.Send(f.ctx, hub.Actor{WorkspaceID: other},
		hub.MessageSpec{RecipientRoleID: otherRole, Key: "external-123"})
	ok(t, err)
	if otherID == id || countEvents(t, f, "message.queued", id) != 1 {
		t.Fatal("queued receipt or workspace idempotency scope is wrong")
	}

	retry := time.Now().Add(time.Minute)
	failure := hub.Activation{Attempt: 1, Error: "adapter disconnected", RetryAt: &retry}
	ok(t, f.hub.RecordActivation(f.ctx, f.actor, id, failure))
	ok(t, f.hub.RecordActivation(f.ctx, f.actor, id, failure))
	m, err := f.hub.Message(f.ctx, f.actor.WorkspaceID, id)
	ok(t, err)
	if m.State != "queued" || !m.RetryAt.Valid || m.LastError.String != failure.Error {
		t.Fatalf("failed activation corrupted queue: %+v", m)
	}
	conflict(t, f.hub.RecordActivation(f.ctx, f.actor, id, hub.Activation{Attempt: 1}))
	conflict(t, f.hub.Act(f.ctx, f.actor, id))
	ok(t, f.hub.RecordActivation(f.ctx, f.actor, id, hub.Activation{Attempt: 2}))
	pending, err := f.hub.Inbox(f.ctx, f.actor.WorkspaceID, f.actor.RoleID, 0, 10)
	ok(t, err)
	if len(pending) != 1 || pending[0].State != "notified" || pending[0].PulledAt.Valid {
		t.Fatalf("inbox reading incorrectly pulled message: %+v", pending)
	}
	ok(t, f.hub.Acknowledge(f.ctx, f.actor, id))
	ok(t, f.hub.Acknowledge(f.ctx, f.actor, id))
	ok(t, f.hub.Act(f.ctx, f.actor, id))
	ok(t, f.hub.Act(f.ctx, f.actor, id))
	for _, kind := range []string{"message.activation_failed", "message.notified", "message.pulled", "message.acted"} {
		if countEvents(t, f, kind, id) != 1 {
			t.Fatalf("expected exactly one %s event", kind)
		}
	}
}

func TestTaskDependenciesRevisionAndStopEvidence(t *testing.T) {
	f := setup(t)
	first, second := f.task(t), f.task(t)
	dependent := f.task(t, first, second, first)
	conflict(t, f.hub.Claim(f.ctx, f.actor, dependent, 1))
	ok(t, f.hub.Claim(f.ctx, f.actor, first, 1))
	ok(t, f.hub.Deliver(f.ctx, f.actor, first, 1, "artifact"))
	task, err := f.hub.Task(f.ctx, f.actor.WorkspaceID, dependent)
	ok(t, err)
	if task.State != "blocked" || !task.BlockedBy.Valid || task.BlockedBy.Int64 != second {
		t.Fatalf("remaining dependency lost: %+v", task)
	}
	ok(t, f.hub.Claim(f.ctx, f.actor, second, 1))
	ok(t, f.hub.Deliver(f.ctx, f.actor, second, 1, "artifact"))
	task, err = f.hub.Task(f.ctx, f.actor.WorkspaceID, dependent)
	ok(t, err)
	if task.State != "open" || task.ClaimGeneration.Valid || countEvents(t, f, "task.dependencies_satisfied", dependent) != 1 {
		t.Fatalf("delivery did not open dependency without claiming: %+v", task)
	}

	ok(t, f.hub.Reopen(f.ctx, f.actor.WorkspaceID, second, 1, json.RawMessage(`{"scope":"revised prerequisite"}`)))
	conflict(t, f.hub.Claim(f.ctx, f.actor, dependent, 1))
	ok(t, f.hub.Claim(f.ctx, f.actor, second, 2))
	ok(t, f.hub.Deliver(f.ctx, f.actor, second, 2, "revised artifact"))
	ok(t, f.hub.CloseTask(f.ctx, f.actor.WorkspaceID, second, 2))
	conflict(t, f.hub.CloseTask(f.ctx, f.actor.WorkspaceID, second, 2))
	if countEvents(t, f, "task.dependencies_satisfied", dependent) != 1 {
		t.Fatal("re-delivery emitted a duplicate dependency notification")
	}

	ok(t, f.hub.Claim(f.ctx, f.actor, dependent, 1))
	ok(t, f.hub.Block(f.ctx, f.actor, dependent, 1, "waiting on reviewer"))
	conflict(t, f.hub.Deliver(f.ctx, f.actor, dependent, 1, "wrong phase"))
	ok(t, f.hub.Unblock(f.ctx, f.actor, dependent, 1))
	ok(t, f.hub.Deliver(f.ctx, f.actor, dependent, 1, "old artifact"))
	ok(t, f.hub.Reopen(f.ctx, f.actor.WorkspaceID, dependent, 1, json.RawMessage(`{"scope":"revised"}`)))
	conflict(t, f.hub.Claim(f.ctx, f.actor, dependent, 1))
	ok(t, f.hub.Claim(f.ctx, f.actor, dependent, 2))
	conflict(t, f.hub.Cancel(f.ctx, f.actor.WorkspaceID, dependent, 2, "no request yet"))
	ok(t, f.hub.RequestCancellation(f.ctx, f.actor.WorkspaceID, dependent, 2))
	ok(t, f.hub.RequestCancellation(f.ctx, f.actor.WorkspaceID, dependent, 2))
	conflict(t, f.hub.Cancel(f.ctx, f.actor.WorkspaceID, dependent, 2, ""))
	ok(t, f.hub.Cancel(f.ctx, f.actor.WorkspaceID, dependent, 2, "native stop confirmed"))
	end, err := f.hub.Task(f.ctx, f.actor.WorkspaceID, dependent)
	ok(t, err)
	if end.State != "cancelled" || end.ContractVersion != 2 || end.DeliveryRef.Valid ||
		countEvents(t, f, "task.cancellation_requested", dependent) != 1 ||
		countEvents(t, f, "task.delivered", dependent) != 1 {
		t.Fatalf("bad reopened/cancelled task: %+v", end)
	}
}

func TestCrashReopenHandoffAndGenerationFence(t *testing.T) {
	f := setup(t)
	pulled := f.send(t, "pulled", `{"state":"pulled"}`)
	ok(t, f.hub.Acknowledge(f.ctx, f.actor, pulled))
	acted := f.send(t, "acted", "{}")
	ok(t, f.hub.Acknowledge(f.ctx, f.actor, acted))
	ok(t, f.hub.Act(f.ctx, f.actor, acted))
	id := f.task(t)
	ok(t, f.hub.Claim(f.ctx, f.actor, id, 1))
	next, err := f.hub.Activate(f.ctx, f.actor, hub.InstanceSpec{Adapter: "replacement"},
		json.RawMessage(`{"last_message":2,"note":"confirm before acting"}`))
	ok(t, err)
	ok(t, f.store.Close())

	child := exec.Command(os.Args[0], "-test.run=^TestCrashHelper$")
	child.Env = append(os.Environ(), crashDBEnv+"="+f.path,
		crashWSEnv+"="+strconv.FormatInt(f.actor.WorkspaceID, 10),
		crashRoleEnv+"="+strconv.FormatInt(f.actor.RoleID, 10))
	out, runErr := child.CombinedOutput()
	var unexpected *exec.ExitError
	if !errors.As(runErr, &unexpected) || unexpected.ExitCode() != crashCode {
		t.Fatalf("helper did not crash at transaction boundary: %v\n%s", runErr, out)
	}

	reopened, err := store.Open(f.ctx, f.path)
	ok(t, err)
	defer reopened.Close()
	f.hub = hub.New(reopened)
	conflict(t, f.hub.Deliver(f.ctx, f.actor, id, 1, "stale instance"))
	conflict(t, f.hub.Act(f.ctx, f.actor, pulled))
	_, err = f.hub.Activate(f.ctx, f.actor, hub.InstanceSpec{Adapter: "stale"}, json.RawMessage("{}"))
	conflict(t, err)
	snapshot, err := f.hub.Recover(f.ctx, next)
	ok(t, err)
	if next.Generation != f.actor.Generation+1 || snapshot.Handoff == nil ||
		snapshot.Handoff.FromGeneration != f.actor.Generation || snapshot.Handoff.ToGeneration != next.Generation ||
		string(snapshot.Handoff.Payload) != `{"last_message":2,"note":"confirm before acting"}` {
		t.Fatalf("invalid handoff: %+v", snapshot.Handoff)
	}
	if len(snapshot.Inbox) != 2 || snapshot.Inbox[0].State != "pulled" ||
		snapshot.Inbox[1].State != "queued" || snapshot.Inbox[1].Key != "lost-response" ||
		len(snapshot.Tasks) != 1 || snapshot.Tasks[0].State != "claimed" ||
		snapshot.Tasks[0].ClaimGeneration.Int64 != f.actor.Generation {
		t.Fatalf("incorrect recovery: %+v", snapshot)
	}
	if replay := f.send(t, "lost-response", "{}"); replay != snapshot.Inbox[1].ID {
		t.Fatalf("lost-response replay created another message: %d", replay)
	}
	ok(t, f.hub.Act(f.ctx, next, pulled))
	ok(t, f.hub.Deliver(f.ctx, next, id, 1, "replacement delivery"))
	events, err := f.hub.Events(f.ctx, next.WorkspaceID, snapshot.EventSeq, 10)
	ok(t, err)
	if len(events) != 2 || events[0].Type != "message.acted" || events[1].Type != "task.delivered" ||
		events[1].Generation.Int64 != next.Generation {
		t.Fatalf("unexpected post-snapshot events: %+v", events)
	}
}

func TestCrashHelper(t *testing.T) {
	path := os.Getenv(crashDBEnv)
	if path == "" {
		return
	}
	ctx := context.Background()
	workspace, err := strconv.ParseInt(os.Getenv(crashWSEnv), 10, 64)
	ok(t, err)
	role, err := strconv.ParseInt(os.Getenv(crashRoleEnv), 10, 64)
	ok(t, err)
	db, err := store.Open(ctx, path)
	ok(t, err)
	_, err = hub.New(db).Send(ctx, hub.Actor{WorkspaceID: workspace},
		hub.MessageSpec{RecipientRoleID: role, Key: "lost-response"})
	ok(t, err)
	err = db.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO messages(workspace_id,recipient_role_id,payload_json,state,idempotency_key)
			VALUES(?,?,'{}','queued','rollback-on-crash')`, workspace, role)
		if err == nil {
			os.Exit(crashCode)
		}
		return err
	})
	t.Fatalf("unexpected helper return: %v", err)
}
