package hub

import (
	"context"
	"database/sql"
	"errors"

	"agent-teams/internal/store"
)

type autoSpawnKey struct{ workspace, role int64 }

func (h *Hub) autoSpawnPool(ctx context.Context, workspace, task int64, kind string) (string, error) {
	var pool string
	err := h.store.Reader().QueryRowContext(ctx, `SELECT pool FROM tasks t WHERE workspace_id=? AND id=? AND state='open' AND claim_generation IS NULL AND pool<>'' AND (?='task.dependencies_satisfied' OR NOT EXISTS(SELECT 1 FROM task_dependencies d WHERE d.task_id=t.id))`, workspace, task, kind).Scan(&pool)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return pool, err
}
func poolCapacity(ctx context.Context, r store.Reader, workspace int64, pool string, inflight map[autoSpawnKey]bool) (int, []poolRole, error) {
	var open int
	if err := r.QueryRowContext(ctx, "SELECT count(*) FROM tasks WHERE workspace_id=? AND pool=? AND state='open' AND claim_generation IS NULL", workspace, pool).Scan(&open); err != nil {
		return 0, nil, err
	}
	roles, err := matchingPoolRoles(ctx, r, workspace, pool)
	if err != nil {
		return 0, nil, err
	}
	var candidates []poolRole
	for _, role := range roles {
		if inflight[autoSpawnKey{workspace, role.ID}] || role.Generation > 0 && (!role.Status.Valid || role.Status.String != "offline") {
			open--
			continue
		}
		demand, err := role.Policy.OnDemand()
		if err != nil {
			return 0, nil, err
		}
		if demand {
			candidates = append(candidates, role)
		}
	}
	return open, candidates, nil
}
func (h *Hub) poolScaleCandidates(ctx context.Context, workspace int64, pool string, inflight map[autoSpawnKey]bool) ([]int64, error) {
	var ids []int64
	err := h.store.View(ctx, func(r store.Reader) error {
		need, candidates, err := poolCapacity(ctx, r, workspace, pool, inflight)
		if err != nil {
			return err
		}
		for _, role := range candidates {
			if need <= 0 {
				break
			}
			ids = append(ids, role.ID)
			need--
		}
		return nil
	})
	return ids, err
}
func (h *Hub) poolSpawnCandidate(ctx context.Context, workspace int64, pool string, target int64) (Workspace, int64, error) {
	var ws Workspace
	var owner int64
	err := h.store.View(ctx, func(r store.Reader) error {
		// Capacity was authorized once while reserving the shared inflight map.
		// Rechecking that budget here would let reservations reject each other.
		var open bool
		if err := r.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM tasks WHERE workspace_id=? AND pool=? AND state='open' AND claim_generation IS NULL)", workspace, pool).Scan(&open); err != nil {
			return err
		}
		if !open {
			return nil
		}
		roles, err := matchingPoolRoles(ctx, r, workspace, pool)
		if err != nil {
			return err
		}
		for _, role := range roles {
			if role.ID != target {
				continue
			}
			demand, err := role.Policy.OnDemand()
			if err != nil {
				return err
			}
			if !demand || role.Generation > 0 && (!role.Status.Valid || role.Status.String != "offline") {
				return nil
			}
			owner = target
		}
		if owner == 0 {
			return nil
		}
		ws, err = workspaceRow(r.QueryRowContext(ctx, "SELECT "+workspaceFields+" FROM workspaces WHERE id=? AND deleted_at IS NULL", workspace))
		if errors.Is(err, ErrNotFound) {
			owner = 0
			return nil
		}
		return err
	})
	return ws, owner, err
}
