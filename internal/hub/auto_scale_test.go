package hub

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestAutoScaleSharesInflightAndDoesNotRetryFailures(t *testing.T) {
	h, ws, lead, first := roleLifecycleFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	second, err := h.CreateRole(ctx, ws.ID, "second", "claude", "")
	mustAuto(t, err)
	solo, err := h.CreateRole(ctx, ws.ID, "solo", "claude", "")
	mustAuto(t, err)
	for _, id := range []int64{first, second} {
		treeTaskCall(t, h, lead, "role_update", map[string]any{"role_id": id, "mode": "on_demand", "pools": []string{"dev", "other"}}, 200)
	}
	treeTaskCall(t, h, lead, "role_update", map[string]any{"role_id": solo, "mode": "on_demand", "pools": []string{"solo"}}, 200)
	// One persistent active role consumes a shared-pool slot too.
	treeTaskCall(t, h, lead, "role_update", map[string]any{"role_id": lead.RoleID, "pools": []string{"dev"}}, 200)
	treeTaskCall(t, h, lead, "task_create", map[string]any{"pool": "dev"}, 200)
	cursor, err := h.autoSpawnCursor(ctx)
	mustAuto(t, err)
	calls := make(chan int64, 10)
	h.roleLifecycle = func(ctx context.Context, _ Workspace, id int64, action string, _ RoleLifecycleOptions) (string, error) {
		if action != "spawn" {
			return "", fmt.Errorf("wrong action")
		}
		calls <- id
		if id == solo {
			return "fixture output", errors.New("fixture failure")
		}
		<-ctx.Done()
		return "", ctx.Err()
	}
	done := make(chan error, 1)
	go func() { done <- h.RunAutoSpawn(ctx, cursor) }()
	// Existing open tasks alone must not trigger a startup scan.
	select {
	case id := <-calls:
		t.Fatal("old backlog spawned", id)
	case <-time.After(30 * time.Millisecond):
	}
	for range 2 {
		treeTaskCall(t, h, lead, "task_create", map[string]any{"pool": "dev"}, 200)
	}
	seen := map[int64]bool{}
	for range 2 {
		select {
		case id := <-calls:
			if id != first && id != second || seen[id] {
				t.Fatal(id, seen)
			}
			seen[id] = true
		case <-time.After(time.Second):
			t.Fatal("no pool scale", seen)
		}
	}
	treeTaskCall(t, h, lead, "task_create", map[string]any{"pool": "other"}, 200)
	select {
	case id := <-calls:
		t.Fatal("cross-pool double spawn", id)
	case <-time.After(30 * time.Millisecond):
	}
	treeTaskCall(t, h, lead, "task_create", map[string]any{"pool": "solo"}, 200)
	select {
	case id := <-calls:
		if id != solo {
			t.Fatal(id)
		}
	case <-time.After(time.Second):
		t.Fatal("solo not spawned")
	}
	mustAuto(t, h.PublishEvent(ctx, ws.ID, "decision", "fixture-unrelated", nil))
	select {
	case id := <-calls:
		t.Fatal("failure retried", id)
	case <-time.After(30 * time.Millisecond):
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
func TestAutoScaleReservationRechecksOnlyQualificationAndOpen(t *testing.T) {
	h, ws, lead, first := roleLifecycleFixture(t)
	ctx := context.Background()
	second, err := h.CreateRole(ctx, ws.ID, "second", "claude", "")
	mustAuto(t, err)
	for _, id := range []int64{first, second} {
		treeTaskCall(t, h, lead, "role_update", map[string]any{"role_id": id, "mode": "on_demand", "pools": []string{"dev"}}, 200)
	}
	one := treeTaskCall(t, h, lead, "task_create", map[string]any{"pool": "dev"}, 200)
	two := treeTaskCall(t, h, lead, "task_create", map[string]any{"pool": "dev"}, 200)
	reserved := map[autoSpawnKey]bool{}
	ids, err := h.poolScaleCandidates(ctx, ws.ID, "dev", reserved)
	mustAuto(t, err)
	if len(ids) != 2 {
		t.Fatal(ids)
	}
	for _, id := range ids {
		reserved[autoSpawnKey{ws.ID, id}] = true
	}
	mustAuto(t, h.Cancel(ctx, ws.ID, two, 1, ""))
	for _, id := range ids {
		_, got, err := h.poolSpawnCandidate(ctx, ws.ID, "dev", id)
		mustAuto(t, err)
		if got != id {
			t.Fatal("reservations rejected each other", got, id)
		}
	}
	// Active/draining or missing-current-instance roles are not offline capacity.
	mustAuto(t, h.store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "UPDATE roles SET current_generation=1 WHERE id=?", first)
		return err
	}))
	_, got, err := h.poolSpawnCandidate(ctx, ws.ID, "dev", first)
	mustAuto(t, err)
	if got != 0 {
		t.Fatal(got)
	}
	treeTaskCall(t, h, lead, "role_update", map[string]any{"role_id": second, "mode": "persistent"}, 200)
	_, got, err = h.poolSpawnCandidate(ctx, ws.ID, "dev", second)
	mustAuto(t, err)
	if got != 0 {
		t.Fatal(got)
	}
	treeTaskCall(t, h, lead, "role_update", map[string]any{"role_id": second, "mode": "on_demand"}, 200)
	mustAuto(t, h.Cancel(ctx, ws.ID, one, 1, ""))
	_, got, err = h.poolSpawnCandidate(ctx, ws.ID, "dev", second)
	mustAuto(t, err)
	if got != 0 {
		t.Fatal(got)
	}
}
