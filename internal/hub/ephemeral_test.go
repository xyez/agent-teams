package hub

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestEphemeralCreateAtomicLimitAndConfiguration(t *testing.T) {
	h, ws, lead, _ := roleLifecycleFixture(t)
	ctx := context.Background()
	path := filepath.Join(ws.Root, "workspace.json")
	const original = `{"roles":[]}`
	mustAuto(t, os.WriteFile(path, []byte(original), 0600))
	for i := 0; i < 4; i++ {
		raw := discussionCall(t, h, lead, "task_create", map[string]any{"ephemeral_cli": "claude", "review_role": "lead", "handoff": map[string]string{"goal": "work"}}, 200)
		var result struct{ ID int64 }
		mustAuto(t, json.Unmarshal(raw, &result))
		task, err := h.Task(ctx, ws.ID, result.ID)
		mustAuto(t, err)
		role, err := h.Role(ctx, ws.ID, task.OwnerRoleID)
		mustAuto(t, err)
		var meta map[string]any
		mustAuto(t, json.Unmarshal(role.Policy, &meta))
		if meta["ephemeral"] != true || meta["mode"] != "on_demand" || meta["review_role"] != "lead" {
			t.Fatal(meta)
		}
		messages, err := h.Inbox(ctx, ws.ID, role.ID, 0, 100)
		mustAuto(t, err)
		if len(messages) != 1 || messages[0].TaskID.Int64 != task.ID {
			t.Fatal(messages)
		}
		out, err := h.CommanderUpdateRole(ctx, lead, role.ID, RoleUpdate{Duties: ptrString("updated")})
		mustAuto(t, err)
		if out.ConfigSynced || out.ConfigSyncError != "" {
			t.Fatal(out)
		}
		role, err = h.Role(ctx, ws.ID, role.ID)
		mustAuto(t, err)
		meta = nil
		mustAuto(t, json.Unmarshal(role.Policy, &meta))
		if meta["ephemeral"] != true {
			t.Fatal("update dropped ephemeral", meta)
		}
	}
	discussionCall(t, h, lead, "task_create", map[string]any{"ephemeral_cli": "claude"}, 409)
	for _, args := range []map[string]any{{"ephemeral_cli": "claude", "owner_role_id": lead.RoleID}, {"ephemeral_cli": "bad"}, {"ephemeral_cli": "claude", "review_role": "missing"}, {"owner_role_id": lead.RoleID, "review_role": "lead"}} {
		discussionCall(t, h, lead, "task_create", args, 400)
	}
	discussionCall(t, h, lead, "role_create", map[string]any{"name": "forbidden", "cli": "claude", "ephemeral": true}, 400)
	discussionCall(t, h, lead, "role_update", map[string]any{"role_id": lead.RoleID, "ephemeral": false}, 400)
	// Manual deletion also leaves the configuration untouched.
	var taskID, roleID int64
	mustAuto(t, h.store.Reader().QueryRowContext(ctx, "SELECT id,owner_role_id FROM tasks ORDER BY id LIMIT 1").Scan(&taskID, &roleID))
	mustAuto(t, h.CommanderCancelTask(ctx, lead, taskID, 1, ""))
	deleted, err := h.CommanderDeleteRole(ctx, lead, roleID)
	mustAuto(t, err)
	if deleted.ConfigSynced || deleted.ConfigSyncError != "" {
		t.Fatal(deleted)
	}
	b, err := os.ReadFile(path)
	mustAuto(t, err)
	if string(b) != original {
		t.Fatal(string(b))
	}
}
func ptrString(s string) *string { return &s }

func TestEphemeralCreateConcurrentLimitAndRollback(t *testing.T) {
	h, ws, lead, _ := roleLifecycleFixture(t)
	ctx := context.Background()
	// An invalid dependency rolls back the new role along with its task.
	_, err := h.createTaskTree(ctx, ws.ID, TaskSpec{Prerequisites: []int64{9999}}, &lead, taskTreeOptions{}, nil, &ephemeralTaskSpec{CLI: "codex"})
	if err == nil {
		t.Fatal("expected dependency failure")
	}
	var count int
	mustAuto(t, h.store.Reader().QueryRowContext(ctx, "SELECT count(*) FROM roles WHERE json_extract(policy_json,'$.ephemeral')=1").Scan(&count))
	if count != 0 {
		t.Fatal(count)
	}
	results := make(chan error, 8)
	for i := 0; i < 8; i++ {
		go func() {
			_, err := h.createTaskTree(ctx, ws.ID, TaskSpec{}, &lead, taskTreeOptions{}, nil, &ephemeralTaskSpec{CLI: "codex"})
			results <- err
		}()
	}
	success := 0
	for i := 0; i < 8; i++ {
		err := <-results
		if err == nil {
			success++
		} else if !errors.Is(err, ErrConflict) {
			t.Fatal(err)
		}
	}
	if success != 4 {
		t.Fatal(success)
	}
}

func TestEphemeralAutoSpawnAndDualEventRecycle(t *testing.T) {
	h, ws, lead, _ := roleLifecycleFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := make(chan string, 8)
	releases := make(chan struct{})
	h.roleLifecycle = func(ctx context.Context, w Workspace, id int64, action string, opts RoleLifecycleOptions) (string, error) {
		if opts.Resume {
			return "", fmt.Errorf("unexpected resume")
		}
		if action == "spawn" {
			_, err := h.Activate(ctx, Actor{WorkspaceID: w.ID, RoleID: id}, InstanceSpec{Adapter: "fixture", Status: "busy"}, nil)
			calls <- action
			return "", err
		}
		if action != "retire" {
			return "", fmt.Errorf("unexpected action")
		}
		calls <- action
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-releases:
		}
		return "", h.store.Write(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, "UPDATE instances SET status='offline' WHERE role_id=?", id)
			return err
		})
	}
	cursor, err := h.autoSpawnCursor(ctx)
	mustAuto(t, err)
	done := make(chan error, 1)
	go func() { done <- h.RunAutoSpawn(ctx, cursor) }()
	defer func() { cancel(); <-done }()
	raw := discussionCall(t, h, lead, "task_create", map[string]any{"ephemeral_cli": "codex"}, 200)
	var created struct{ ID int64 }
	mustAuto(t, json.Unmarshal(raw, &created))
	task, err := h.Task(ctx, ws.ID, created.ID)
	mustAuto(t, err)
	select {
	case action := <-calls:
		if action != "spawn" {
			t.Fatal(action)
		}
	case <-time.After(time.Second):
		t.Fatal("no automatic spawn")
	}
	mustAuto(t, h.CommanderCancelTask(ctx, lead, task.ID, 1, ""))
	select {
	case action := <-calls:
		t.Fatal("busy worker retired", action)
	case <-time.After(30 * time.Millisecond):
	}
	// A later native idle transition triggers retirement. Extra events share in-flight reservation.
	mustAuto(t, h.store.Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "UPDATE instances SET status='idle' WHERE role_id=?", task.OwnerRoleID); err != nil {
			return err
		}
		return event(ctx, tx, Actor{WorkspaceID: ws.ID, RoleID: task.OwnerRoleID, Generation: 1}, "adapter", "instance.callback", 1, "", currentTime(), map[string]any{"status": "idle", "status_changed": true})
	}))
	select {
	case action := <-calls:
		if action != "retire" {
			t.Fatal(action)
		}
	case <-time.After(time.Second):
		t.Fatal("no idle retirement")
	}
	mustAuto(t, h.store.Write(ctx, func(tx *sql.Tx) error {
		return event(ctx, tx, lead, "hub", "task.cancelled", task.ID, "", currentTime(), nil)
	}))
	select {
	case action := <-calls:
		t.Fatal("duplicate retire", action)
	case <-time.After(30 * time.Millisecond):
	}
	close(releases)
	timeout := time.NewTimer(time.Second)
	defer timeout.Stop()
	for {
		changed := h.Changed()
		var deleted sql.NullString
		mustAuto(t, h.store.Reader().QueryRowContext(ctx, "SELECT deleted_at FROM roles WHERE id=?", task.OwnerRoleID).Scan(&deleted))
		if deleted.Valid {
			break
		}
		select {
		case <-changed:
		case <-timeout.C:
			t.Fatal("not soft deleted after retire")
		}
	}
}

func TestEphemeralDeleteRechecksTasksAndPrompts(t *testing.T) {
	h, ws, lead, _ := roleLifecycleFixture(t)
	ctx := context.Background()
	for _, state := range []string{"gen0", "offline"} {
		id, err := h.createTaskTree(ctx, ws.ID, TaskSpec{}, &lead, taskTreeOptions{}, nil, &ephemeralTaskSpec{CLI: "agy"})
		mustAuto(t, err)
		task, err := h.Task(ctx, ws.ID, id)
		mustAuto(t, err)
		if state == "offline" {
			_, err := h.Activate(ctx, Actor{WorkspaceID: ws.ID, RoleID: task.OwnerRoleID}, InstanceSpec{Adapter: "fixture"}, nil)
			mustAuto(t, err)
			mustAuto(t, h.store.Write(ctx, func(tx *sql.Tx) error {
				if _, err := tx.ExecContext(ctx, "UPDATE instances SET status='offline' WHERE role_id=?", task.OwnerRoleID); err != nil {
					return err
				}
				_, err := tx.ExecContext(ctx, `INSERT INTO pending_prompts(workspace_id,instance_id,role_id,generation,native_scope,native_id,kind,state,display_json,requested_at) SELECT workspace_id,id,role_id,generation,'scope','1','permission','open','{}','now' FROM instances WHERE role_id=?`, task.OwnerRoleID)
				return err
			}))
		}
		// Active tasks prevent deletion, including tasks newly assigned after a retire candidate was observed.
		mustAuto(t, h.deleteEphemeralRole(ctx, ws.ID, task.OwnerRoleID))
		_, err = h.Role(ctx, ws.ID, task.OwnerRoleID)
		mustAuto(t, err)
		mustAuto(t, h.CommanderCancelTask(ctx, lead, id, 1, ""))
		mustAuto(t, h.deleteEphemeralRole(ctx, ws.ID, task.OwnerRoleID))
		if state == "offline" {
			_, err = h.Role(ctx, ws.ID, task.OwnerRoleID)
			mustAuto(t, err)
			mustAuto(t, h.store.Write(ctx, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, "UPDATE pending_prompts SET state='stale' WHERE role_id=?", task.OwnerRoleID)
				return err
			}))
			mustAuto(t, h.deleteEphemeralRole(ctx, ws.ID, task.OwnerRoleID))
		}
		if _, err = h.Role(ctx, ws.ID, task.OwnerRoleID); !errors.Is(err, ErrNotFound) {
			t.Fatal(err)
		}
	}
}

func TestEphemeralRetireRechecksNewTask(t *testing.T) {
	h, ws, lead, _ := roleLifecycleFixture(t)
	ctx := context.Background()
	id, err := h.createTaskTree(ctx, ws.ID, TaskSpec{}, &lead, taskTreeOptions{}, nil, &ephemeralTaskSpec{CLI: "claude"})
	mustAuto(t, err)
	task, err := h.Task(ctx, ws.ID, id)
	mustAuto(t, err)
	_, err = h.Activate(ctx, Actor{WorkspaceID: ws.ID, RoleID: task.OwnerRoleID}, InstanceSpec{Adapter: "fixture", Status: "idle"}, nil)
	mustAuto(t, err)
	mustAuto(t, h.CommanderCancelTask(ctx, lead, id, 1, ""))
	h.roleLifecycle = func(ctx context.Context, w Workspace, role int64, action string, _ RoleLifecycleOptions) (string, error) {
		// A new assignment arrives after eligibility was observed but before deletion.
		if _, err := h.CreateTask(ctx, w.ID, TaskSpec{OwnerRoleID: role}); err != nil {
			return "", err
		}
		return "", h.store.Write(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, "UPDATE instances SET status='offline' WHERE role_id=?", role)
			return err
		})
	}
	mustAuto(t, h.recycleEphemeralRole(ctx, ws.ID, task.OwnerRoleID))
	_, err = h.Role(ctx, ws.ID, task.OwnerRoleID)
	mustAuto(t, err)
}

func TestEphemeralRecycleEventDuringSpawn(t *testing.T) {
	h, ws, lead, _ := roleLifecycleFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan struct{})
	spawnRelease := make(chan struct{})
	retired := make(chan struct{}, 1)
	h.roleLifecycle = func(ctx context.Context, w Workspace, role int64, action string, _ RoleLifecycleOptions) (string, error) {
		if action == "spawn" {
			_, err := h.Activate(ctx, Actor{WorkspaceID: w.ID, RoleID: role}, InstanceSpec{Adapter: "fixture", Status: "idle"}, nil)
			if err != nil {
				return "", err
			}
			close(started)
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-spawnRelease:
			}
			return "", nil
		}
		err := h.store.Write(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, "UPDATE instances SET status='offline' WHERE role_id=?", role)
			return err
		})
		retired <- struct{}{}
		return "", err
	}
	cursor, err := h.autoSpawnCursor(ctx)
	mustAuto(t, err)
	done := make(chan error, 1)
	go func() { done <- h.RunAutoSpawn(ctx, cursor) }()
	defer func() { cancel(); <-done }()
	id, err := h.createTaskTree(ctx, ws.ID, TaskSpec{}, &lead, taskTreeOptions{}, nil, &ephemeralTaskSpec{CLI: "codex"})
	mustAuto(t, err)
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("no spawn")
	}
	mustAuto(t, h.CommanderCancelTask(ctx, lead, id, 1, ""))
	// Give the event reader the opportunity to see the terminal event while the
	// spawn callback deliberately still owns the in-flight reservation.
	select {
	case <-retired:
		t.Fatal("retirement overlapped spawn")
	case <-time.After(30 * time.Millisecond):
	}
	close(spawnRelease)
	select {
	case <-retired:
	case <-time.After(time.Second):
		t.Fatal("terminal event lost during spawn")
	}
	task, err := h.Task(ctx, ws.ID, id)
	mustAuto(t, err)
	timeout := time.NewTimer(time.Second)
	defer timeout.Stop()
	for {
		changed := h.Changed()
		var deleted sql.NullString
		mustAuto(t, h.store.Reader().QueryRowContext(ctx, "SELECT deleted_at FROM roles WHERE id=?", task.OwnerRoleID).Scan(&deleted))
		if deleted.Valid {
			break
		}
		select {
		case <-changed:
		case <-timeout.C:
			t.Fatal("not soft deleted")
		}
	}
}
