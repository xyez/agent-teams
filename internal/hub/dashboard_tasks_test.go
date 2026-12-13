package hub_test

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"agent-teams/internal/hub"
)

func TestDashboardRecentTasksAreBoundedOrderedAndWorkspaceScoped(t *testing.T) {
	f := setup(t)
	active := f.task(t)
	var ids []int64
	for i := 0; i < 7; i++ {
		id := f.task(t)
		ids = append(ids, id)
		ok(t, f.hub.Cancel(f.ctx, f.actor.WorkspaceID, id, 1, ""))
	}
	// Equal timestamps exercise the deterministic ID tie-break; one closed task
	// also ensures both terminal states are included.
	ok(t, f.store.Write(f.ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(f.ctx, "UPDATE tasks SET updated_at=? WHERE state='cancelled'", "2026-01-01T00:00:00Z")
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(f.ctx, "UPDATE tasks SET state='closed' WHERE id=?", ids[6])
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(f.ctx, "UPDATE tasks SET updated_at=? WHERE id=?", "2026-02-01T00:00:00Z", ids[0])
		return err
	}))
	other, err := f.hub.CreateWorkspace(f.ctx, "other", t.TempDir(), nil)
	ok(t, err)
	role, err := f.hub.CreateRole(f.ctx, other, "other", "codex", "")
	ok(t, err)
	foreign, err := f.hub.CreateTask(f.ctx, other, hub.TaskSpec{OwnerRoleID: role})
	ok(t, err)
	ok(t, f.hub.Cancel(f.ctx, other, foreign, 1, ""))
	dashboard, err := f.hub.Dashboard(f.ctx, f.actor.WorkspaceID)
	ok(t, err)
	if len(dashboard.Tasks) != 1 || dashboard.Tasks[0].ID != active {
		t.Fatalf("active tasks changed: %+v", dashboard.Tasks)
	}
	if len(dashboard.RecentTasks) != 5 {
		t.Fatalf("recent tasks: %+v", dashboard.RecentTasks)
	}
	wantIDs := []int64{ids[0], ids[6], ids[5], ids[4], ids[3]}
	for i, task := range dashboard.RecentTasks {
		if want := wantIDs[i]; task.ID != want {
			t.Errorf("recent[%d]=%d want %d", i, task.ID, want)
		}
	}
	if dashboard.Roles[0].LatestTask == nil || dashboard.Roles[0].LatestTask.ID != ids[0] {
		t.Fatal(fmt.Sprint(dashboard.Roles))
	}
}

func TestDashboardOpenDiscussionsAreScopedBoundedAndCounted(t *testing.T) {
	f := setup(t)
	worker := nextOwner(t, f)
	other, err := f.hub.CreateWorkspace(f.ctx, "other-discussions", t.TempDir(), nil)
	ok(t, err)
	otherRole, err := f.hub.CreateRole(f.ctx, other, "outside", "codex", "")
	ok(t, err)
	var first int64
	ok(t, f.store.Write(f.ctx, func(tx *sql.Tx) error {
		for i := 0; i < 23; i++ {
			ws, role, state := f.actor.WorkspaceID, f.actor.RoleID, "open"
			if i == 0 {
				state = "closed"
			}
			if i == 1 {
				ws, role = other, otherRole
			}
			var id int64
			err := tx.QueryRowContext(f.ctx, "INSERT INTO discussions(workspace_id,host_role_id,topic,state,max_rounds,created_at) VALUES(?,?,?,?,2,'now') RETURNING id", ws, role, fmt.Sprintf("topic-%d", i), state).Scan(&id)
			if err != nil {
				return err
			}
			if i == 2 {
				first = id
				if _, err := tx.ExecContext(f.ctx, "INSERT INTO discussion_participants(workspace_id,discussion_id,role_id) VALUES(?,?,?)", ws, id, role); err != nil {
					return err
				}
				if _, err := tx.ExecContext(f.ctx, "INSERT INTO discussion_participants(workspace_id,discussion_id,role_id) VALUES(?,?,?)", ws, id, worker.RoleID); err != nil {
					return err
				}
				// The host's round-zero opening is a post, not a participant round.
				for _, post := range []struct {
					role  int64
					round int
				}{{role, 0}, {role, 1}, {worker.RoleID, 1}, {worker.RoleID, 2}} {
					if _, err := tx.ExecContext(f.ctx, "INSERT INTO discussion_posts(workspace_id,discussion_id,role_id,round,body,created_at) VALUES(?,?,?,?, 'private body','now')", ws, id, post.role, post.round); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}))
	dashboard, err := f.hub.Dashboard(f.ctx, f.actor.WorkspaceID)
	ok(t, err)
	raw, err := json.Marshal(dashboard)
	ok(t, err)
	var envelope struct {
		Discussions []struct {
			ID           int64
			Topic        string
			HostRoleID   int64 `json:"host_role_id"`
			MaxRounds    int   `json:"max_rounds"`
			Participants int   `json:"participant_count"`
			Completed    int   `json:"completed_participants"`
			Posts        int   `json:"post_count"`
		} `json:"discussions"`
	}
	ok(t, json.Unmarshal(raw, &envelope))
	if len(envelope.Discussions) != 20 {
		t.Fatalf("discussion summary count: %s", raw)
	}
	d := envelope.Discussions[0]
	if d.ID != first || d.Topic != "topic-2" || d.HostRoleID != f.actor.RoleID || d.MaxRounds != 2 || d.Participants != 2 || d.Completed != 1 || d.Posts != 4 {
		t.Fatalf("summary: %+v", d)
	}
	for i, d := range envelope.Discussions {
		if d.ID != first+int64(i) {
			t.Fatal("not ID ordered", envelope)
		}
	}
	if strings.Contains(string(raw), "private body") {
		t.Fatal("leaked discussion body")
	}
	ok(t, f.store.Write(f.ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(f.ctx, "UPDATE discussions SET state='closed' WHERE workspace_id=?", f.actor.WorkspaceID)
		return err
	}))
	dashboard, err = f.hub.Dashboard(f.ctx, f.actor.WorkspaceID)
	ok(t, err)
	raw, err = json.Marshal(dashboard)
	ok(t, err)
	if strings.Contains(string(raw), `"discussions"`) {
		t.Fatalf("empty discussions not omitted: %s", raw)
	}
}

func TestDashboardRecentActivity(t *testing.T) {
	f := setup(t)
	var id int64
	for range 6 {
		id = f.task(t)
	}
	const at = "2099-01-01T00:00:00Z"
	ok(t, f.store.Write(f.ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(f.ctx, `INSERT INTO events(workspace_id,role_id,type,entity_id,source,happened_at,recorded_at,data_json)
 VALUES(?,?,'instance.callback',1,'adapter',?,?,'{"event":"Stop"}')`, f.actor.WorkspaceID, f.actor.RoleID, at, at)
		return err
	}))
	d, err := f.hub.Dashboard(f.ctx, f.actor.WorkspaceID)
	ok(t, err)
	if d.Roles[0].LastActiveAt != at || len(d.RecentActivity) != 5 {
		t.Fatalf("activity %s %+v", d.Roles[0].LastActiveAt, d.RecentActivity)
	}
	for i, a := range d.RecentActivity {
		if a.RoleName != "developer" || a.HappenedAt == "" || a.Summary != fmt.Sprintf("建单 #%d", id-int64(i)) {
			t.Errorf("activity %d: %+v", i, a)
		}
	}
}
