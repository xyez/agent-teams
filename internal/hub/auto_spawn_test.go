package hub

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"
)

func mustAuto(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestDependenciesSatisfiedQueuesOwnerNotice(t *testing.T) {
	h, ws, actor, owner := roleLifecycleFixture(t)
	ctx := context.Background()
	prerequisite, err := h.CreateTask(ctx, ws.ID, TaskSpec{OwnerRoleID: actor.RoleID})
	mustAuto(t, err)
	id, err := h.CreateTask(ctx, ws.ID, TaskSpec{OwnerRoleID: owner, Prerequisites: []int64{prerequisite}})
	mustAuto(t, err)
	mustAuto(t, h.Claim(ctx, actor, prerequisite, 1))
	mustAuto(t, h.Deliver(ctx, actor, prerequisite, 1, "done"))
	// Replaying dependency evaluation must neither resend nor depend on the initiator being the owner.
	mustAuto(t, h.store.Write(ctx, func(tx *sql.Tx) error { return updateDependencies(ctx, tx, actor, id, 1, currentTime(), false) }))
	messages, err := h.Inbox(ctx, ws.ID, owner, 0, 100)
	mustAuto(t, err)
	if len(messages) != 1 {
		t.Fatalf("messages=%+v", messages)
	}
	m := messages[0]
	if m.SenderRoleID.Valid || m.RecipientRoleID != owner || m.TaskID.Int64 != id || m.Key != fmt.Sprintf("task-dependencies-satisfied:%d:1", id) || m.State != "queued" {
		t.Fatal(m)
	}
	var body struct {
		Type    string
		Version int64 `json:"contract_version"`
	}
	mustAuto(t, json.Unmarshal(m.Payload, &body))
	if body.Type != "task.dependencies_satisfied" || body.Version != 1 {
		t.Fatal(string(m.Payload))
	}
	var count int
	mustAuto(t, h.store.Reader().QueryRowContext(ctx, "SELECT count(*) FROM events WHERE type='message.queued' AND entity_id=?", m.ID).Scan(&count))
	if count != 1 {
		t.Fatal(count)
	}
	task, err := h.Task(ctx, ws.ID, id)
	mustAuto(t, err)
	if task.State != "open" {
		t.Fatal(task.State)
	}
	role, err := h.Role(ctx, ws.ID, owner)
	mustAuto(t, err)
	role.Policy = json.RawMessage(`{"mode":"on_demand"}`)
	_, err = h.PutRole(ctx, role)
	mustAuto(t, err)
	for _, kind := range []string{"task.created", "task.reopened", "task.amended", "task.dependencies_satisfied"} {
		_, candidate, err := h.autoSpawnCandidate(ctx, ws.ID, id, kind)
		mustAuto(t, err)
		if (candidate != 0) != (kind == "task.dependencies_satisfied") {
			t.Fatalf("dependency task has noncanonical spawn trigger: %s candidate=%d", kind, candidate)
		}
	}
}

func TestDependenciesNoticeFailureRollsBackUnlock(t *testing.T) {
	h, ws, actor, owner := roleLifecycleFixture(t)
	ctx := context.Background()
	p, err := h.CreateTask(ctx, ws.ID, TaskSpec{OwnerRoleID: actor.RoleID})
	mustAuto(t, err)
	id, err := h.CreateTask(ctx, ws.ID, TaskSpec{OwnerRoleID: owner, Prerequisites: []int64{p}})
	mustAuto(t, err)
	mustAuto(t, h.Claim(ctx, actor, p, 1))
	mustAuto(t, h.store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `CREATE TRIGGER fail_dependencies BEFORE INSERT ON messages WHEN NEW.idempotency_key LIKE 'task-dependencies-satisfied:%' BEGIN SELECT RAISE(ABORT,'fixture failure'); END`)
		return err
	}))
	if err := h.Deliver(ctx, actor, p, 1, "done"); err == nil {
		t.Fatal("message failure did not roll back")
	}
	for taskID, state := range map[int64]string{p: "claimed", id: "blocked"} {
		task, err := h.Task(ctx, ws.ID, taskID)
		mustAuto(t, err)
		if task.State != state {
			t.Fatal(task)
		}
	}
	var count int
	mustAuto(t, h.store.Reader().QueryRowContext(ctx, "SELECT count(*) FROM events WHERE type IN ('task.delivered','task.dependencies_satisfied','message.queued')").Scan(&count))
	if count != 0 {
		t.Fatal(count)
	}
}

func TestAutoSpawnEventsInflightAndCancellation(t *testing.T) {
	for _, kind := range []string{"task.created", "task.dependencies_satisfied", "task.reopened", "task.amended"} {
		t.Run(kind, func(t *testing.T) {
			h, ws, actor, owner := roleLifecycleFixture(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			role, err := h.Role(ctx, ws.ID, owner)
			mustAuto(t, err)
			role.Policy = json.RawMessage(`{"mode":"on_demand"}`)
			_, err = h.PutRole(ctx, role)
			mustAuto(t, err)
			var id, prerequisite int64
			spec := TaskSpec{OwnerRoleID: owner}
			if kind == "task.dependencies_satisfied" {
				prerequisite, err = h.CreateTask(ctx, ws.ID, TaskSpec{OwnerRoleID: actor.RoleID})
				mustAuto(t, err)
				mustAuto(t, h.Claim(ctx, actor, prerequisite, 1))
				spec.Prerequisites = []int64{prerequisite}
			}
			if kind != "task.created" {
				id, err = h.CreateTask(ctx, ws.ID, spec)
				mustAuto(t, err)
			}
			if kind == "task.reopened" {
				target, err := h.Activate(ctx, Actor{WorkspaceID: ws.ID, RoleID: owner}, InstanceSpec{Adapter: "fixture"}, nil)
				mustAuto(t, err)
				mustAuto(t, h.Claim(ctx, target, id, 1))
				mustAuto(t, h.Deliver(ctx, target, id, 1, "done"))
				mustAuto(t, h.store.Write(ctx, func(tx *sql.Tx) error {
					_, err := tx.ExecContext(ctx, "UPDATE instances SET status='offline' WHERE role_id=?", owner)
					return err
				}))
			}
			calls := make(chan int64, 1)
			h.roleLifecycle = func(ctx context.Context, w Workspace, role int64, action string, _ RoleLifecycleOptions) (string, error) {
				// Reading here also proves execution is outside the business write transaction.
				_, err := h.Workspace(ctx, w.ID)
				if action != "spawn" {
					return "", fmt.Errorf("wrong action %s", action)
				}
				calls <- role
				return "", err
			}
			cursor, err := h.autoSpawnCursor(ctx)
			mustAuto(t, err)
			done := make(chan error, 1)
			go func() { done <- h.RunAutoSpawn(ctx, cursor) }()
			switch kind {
			case "task.created":
				_, err = h.CreateTask(ctx, ws.ID, spec)
			case "task.dependencies_satisfied":
				err = h.Deliver(ctx, actor, prerequisite, 1, "done")
			case "task.reopened":
				err = h.Reopen(ctx, ws.ID, id, 1, json.RawMessage(`{}`))
			case "task.amended":
				err = h.Amend(ctx, ws.ID, id, 1, TaskAmendment{Handoff: json.RawMessage(`{"goal":"updated"}`)})
			}
			mustAuto(t, err)
			select {
			case got := <-calls:
				if got != owner {
					t.Fatal(got)
				}
			case <-time.After(time.Second):
				t.Fatal("no spawn for", kind)
			}
			cancel()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
			case <-time.After(time.Second):
				t.Fatal("cancel hung")
			}
		})
	}
	h, ws, _, owner := roleLifecycleFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	role, err := h.Role(ctx, ws.ID, owner)
	mustAuto(t, err)
	role.Policy = json.RawMessage(`{"mode":"on_demand"}`)
	_, err = h.PutRole(ctx, role)
	mustAuto(t, err)
	calls := make(chan int64, 10)
	releases := make(chan struct{}, 10)
	h.roleLifecycle = func(ctx context.Context, w Workspace, id int64, action string, _ RoleLifecycleOptions) (string, error) {
		if w.ID != ws.ID || action != "spawn" {
			return "", fmt.Errorf("wrong callback")
		}
		calls <- id
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-releases:
			return "", errors.New("fixture spawn failure")
		}
	}
	cursor, err := h.autoSpawnCursor(ctx)
	mustAuto(t, err)
	done := make(chan error, 1)
	go func() { done <- h.RunAutoSpawn(ctx, cursor) }()
	create := func() int64 {
		t.Helper()
		id, err := h.CreateTask(ctx, ws.ID, TaskSpec{OwnerRoleID: owner})
		mustAuto(t, err)
		return id
	}
	first := create()
	select {
	case id := <-calls:
		if id != owner {
			t.Fatal(id)
		}
	case <-time.After(time.Second):
		t.Fatal("no spawn")
	}
	// Another task and all supported event kinds share the same in-flight spawn.
	second := create()
	mustAuto(t, h.store.Write(ctx, func(tx *sql.Tx) error {
		for _, kind := range []string{"task.dependencies_satisfied", "task.reopened", "task.amended"} {
			if err := event(ctx, tx, Actor{WorkspaceID: ws.ID}, "hub", kind, first, "", currentTime(), nil); err != nil {
				return err
			}
		}
		return nil
	}))
	select {
	case <-calls:
		t.Fatal("duplicate in-flight spawn")
	case <-time.After(50 * time.Millisecond):
	}
	releases <- struct{}{}
	// An unrelated commit cannot retry the failed trigger.
	time.Sleep(20 * time.Millisecond)
	mustAuto(t, h.store.Write(ctx, func(tx *sql.Tx) error {
		return event(ctx, tx, Actor{WorkspaceID: ws.ID}, "hub", "fixture.unrelated", second, "", currentTime(), nil)
	}))
	select {
	case <-calls:
		t.Fatal("failed trigger retried")
	case <-time.After(50 * time.Millisecond):
	}
	// A genuinely new eligible event can request another spawn; cancellation waits for it.
	mustAuto(t, h.store.Write(ctx, func(tx *sql.Tx) error {
		return event(ctx, tx, Actor{WorkspaceID: ws.ID}, "hub", "task.amended", second, "", currentTime(), nil)
	}))
	select {
	case <-calls:
	case <-time.After(time.Second):
		t.Fatal("new event did not spawn")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("cancel hung")
	}
}

func TestAutoSpawnQualification(t *testing.T) {
	for _, state := range []string{"never-started", "offline", "persistent", "draining", "idle", "busy", "waiting", "starting", "unknown", "missing-instance", "dependency-blocked"} {
		t.Run(state, func(t *testing.T) {
			h, ws, _, owner := roleLifecycleFixture(t)
			ctx := context.Background()
			role, err := h.Role(ctx, ws.ID, owner)
			mustAuto(t, err)
			if state != "persistent" {
				role.Policy = json.RawMessage(`{"mode":"on_demand"}`)
			}
			_, err = h.PutRole(ctx, role)
			mustAuto(t, err)
			if state == "missing-instance" {
				mustAuto(t, h.store.Write(ctx, func(tx *sql.Tx) error {
					_, err := tx.ExecContext(ctx, "UPDATE roles SET current_generation=1 WHERE id=?", owner)
					return err
				}))
			} else if state != "never-started" && state != "persistent" && state != "dependency-blocked" {
				actor, err := h.Activate(ctx, Actor{WorkspaceID: ws.ID, RoleID: owner}, InstanceSpec{Adapter: "fixture"}, nil)
				mustAuto(t, err)
				mustAuto(t, h.store.Write(ctx, func(tx *sql.Tx) error {
					_, err := tx.ExecContext(ctx, "UPDATE instances SET status=? WHERE role_id=? AND generation=?", state, owner, actor.Generation)
					return err
				}))
			}
			spec := TaskSpec{OwnerRoleID: owner}
			if state == "dependency-blocked" {
				p, err := h.CreateTask(ctx, ws.ID, spec)
				mustAuto(t, err)
				spec.Prerequisites = []int64{p}
			}
			id, err := h.CreateTask(ctx, ws.ID, spec)
			mustAuto(t, err)
			_, got, err := h.autoSpawnCandidate(ctx, ws.ID, id, "task.created")
			mustAuto(t, err)
			want := state == "never-started" || state == "offline"
			if (got != 0) != want {
				t.Fatalf("candidate=%d want=%t", got, want)
			}
		})
	}
}
