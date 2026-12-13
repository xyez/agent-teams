package hub

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"sync"

	"agent-teams/internal/policy"
	"agent-teams/internal/store"
)

func (h *Hub) autoSpawnCursor(ctx context.Context) (int64, error) {
	var after int64
	err := h.store.Reader().QueryRowContext(ctx, "SELECT coalesce(max(seq),0) FROM events").Scan(&after)
	return after, err
}

// autoSpawnCandidate reads the task and its current owner's scheduling evidence
// together. Dependency-bearing tasks use only their satisfied event, so one open
// transition cannot launch twice even when the first launch fails immediately.
// An absent current instance is unknown, not evidence of being offline.
func (h *Hub) autoSpawnCandidate(ctx context.Context, workspace, task int64, kind string) (Workspace, int64, error) {
	var ws Workspace
	var owner int64
	err := h.store.View(ctx, func(r store.Reader) error {
		var raw string
		var generation int64
		var status sql.NullString
		err := r.QueryRowContext(ctx, `SELECT r.id,r.policy_json,r.current_generation,i.status
   FROM tasks t JOIN roles r ON r.id=t.owner_role_id AND r.workspace_id=t.workspace_id
   LEFT JOIN instances i ON i.role_id=r.id AND i.generation=r.current_generation
   WHERE t.workspace_id=? AND t.id=? AND t.state='open' AND t.pool='' AND r.deleted_at IS NULL
   AND (?='task.dependencies_satisfied' OR NOT EXISTS (SELECT 1 FROM task_dependencies d WHERE d.task_id=t.id))`, workspace, task, kind).Scan(&owner, &raw, &generation, &status)
		if errors.Is(err, sql.ErrNoRows) {
			owner = 0
			return nil
		}
		if err != nil {
			return err
		}
		var metadata policy.Role
		if err := json.Unmarshal([]byte(raw), &metadata); err != nil {
			return err
		}
		demand, err := metadata.OnDemand()
		if err != nil {
			return err
		}
		if !demand || (generation != 0 && (!status.Valid || status.String != "offline")) {
			owner = 0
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

// RunAutoSpawn consumes newly committed task and idle lifecycle events. Failed operations are
// not retried by unrelated commits or by restarting the Hub.
func (h *Hub) RunAutoSpawn(ctx context.Context, after int64) error {
	var mu sync.Mutex
	inflight := make(map[autoSpawnKey]bool)
	pendingRecycle := make(map[autoSpawnKey]bool)
	// An event observed during spawn/retire is deferred to that operation's
	// release, not retried or recovered by a later sweep.
	release := func(k autoSpawnKey) {
		for {
			mu.Lock()
			pending := pendingRecycle[k]
			delete(pendingRecycle, k)
			if !pending {
				delete(inflight, k)
			}
			mu.Unlock()
			if !pending {
				return
			}
			if err := h.recycleEphemeralRole(ctx, k.workspace, k.role); err != nil && ctx.Err() == nil {
				log.Printf("ephemeral recycle role %d: %v", k.role, err)
			}
		}
	}
	var workers sync.WaitGroup
	defer workers.Wait()
	for {
		changed := h.Changed()
		type trigger struct {
			seq, workspace, task, role int64
			kind                       string
		}
		var batch []trigger
		err := h.store.View(ctx, func(r store.Reader) error {
			rows, err := r.QueryContext(ctx, "SELECT seq,workspace_id,entity_id,type,coalesce(role_id,0) FROM events WHERE seq>? ORDER BY seq LIMIT 100", after)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var item trigger
				if err := rows.Scan(&item.seq, &item.workspace, &item.task, &item.kind, &item.role); err != nil {
					return err
				}
				batch = append(batch, item)
			}
			return rows.Err()
		})
		if err != nil {
			return err
		}
		for _, item := range batch {
			after = item.seq
			switch item.kind {
			case "task.closed", "task.cancelled", "instance.callback":
				ids, err := h.ephemeralRecycleTargets(ctx, item.workspace, item.task, item.role, item.seq, item.kind)
				if err != nil {
					log.Printf("ephemeral recycle candidates: %v", err)
					continue
				}
				for _, id := range ids {
					k := autoSpawnKey{item.workspace, id}
					mu.Lock()
					busy := inflight[k]
					if busy {
						pendingRecycle[k] = true
					}
					if !busy {
						inflight[k] = true
					}
					mu.Unlock()
					if busy {
						continue
					}
					workers.Add(1)
					go func(k autoSpawnKey) {
						defer workers.Done()
						defer release(k)
						if err := h.recycleEphemeralRole(ctx, k.workspace, k.role); err != nil && ctx.Err() == nil {
							log.Printf("ephemeral recycle role %d: %v", k.role, err)
						}
					}(k)
				}
				continue
			case "task.created", "task.dependencies_satisfied", "task.reopened", "task.amended":
			default:
				continue
			}
			pool, err := h.autoSpawnPool(ctx, item.workspace, item.task, item.kind)
			if err != nil {
				log.Printf("auto-spawn pool task %d: %v", item.task, err)
				continue
			}
			var ids []int64
			if pool != "" {
				mu.Lock()
				ids, err = h.poolScaleCandidates(ctx, item.workspace, pool, inflight)
				if err == nil {
					for _, id := range ids {
						inflight[autoSpawnKey{item.workspace, id}] = true
					}
				}
				mu.Unlock()
			} else {
				var owner int64
				_, owner, err = h.autoSpawnCandidate(ctx, item.workspace, item.task, item.kind)
				if err == nil && owner != 0 {
					k := autoSpawnKey{item.workspace, owner}
					mu.Lock()
					if !inflight[k] {
						inflight[k] = true
						ids = []int64{owner}
					}
					mu.Unlock()
				}
			}
			if err != nil {
				log.Printf("auto-spawn candidate task %d: %v", item.task, err)
				continue
			}
			for _, id := range ids {
				k := autoSpawnKey{item.workspace, id}
				workers.Add(1)
				go func(item trigger, k autoSpawnKey, pool string) {
					defer workers.Done()
					defer release(k)
					var ws Workspace
					var owner int64
					var err error
					if pool != "" {
						ws, owner, err = h.poolSpawnCandidate(ctx, item.workspace, pool, k.role)
					} else {
						ws, owner, err = h.autoSpawnCandidate(ctx, item.workspace, item.task, item.kind)
					}
					if err != nil {
						log.Printf("auto-spawn candidate task %d: %v", item.task, err)
						return
					}
					if owner != k.role || ctx.Err() != nil {
						return
					}
					if output, err := h.roleLifecycle(ctx, ws, owner, "spawn", RoleLifecycleOptions{}); err != nil && ctx.Err() == nil {
						log.Printf("auto-spawn role %d in workspace %d: %v; output: %s", owner, ws.ID, err, output)
					}
				}(item, k, pool)
			}
		}

		if len(batch) == 100 {
			continue
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changed:
		}
	}
}
