package hub

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

type deadline struct {
	kind, at, state                  string
	workspaceID, roleID, id, version int64
}

const nextDeadlineSQL = `
	SELECT 'task',t.deadline_at,t.state,t.workspace_id,t.owner_role_id,t.id,t.contract_version
	FROM tasks t WHERE t.state IN ('open','claimed','blocked') AND t.deadline_at IS NOT NULL
	AND NOT EXISTS(SELECT 1 FROM events e WHERE e.workspace_id=t.workspace_id
	    AND e.dedupe_key=printf('task:%d:deadline:%d:%s',t.id,t.contract_version,t.deadline_at))
	UNION ALL
	SELECT 'prompt',expires_at,state,workspace_id,role_id,id,generation
	FROM pending_prompts WHERE state IN ('open','responding') AND expires_at IS NOT NULL
	ORDER BY 2,3,6 LIMIT 1`

func nextDeadline(ctx context.Context, r storeReader) (deadline, error) {
	var d deadline
	err := r.QueryRowContext(ctx, nextDeadlineSQL).Scan(&d.kind, &d.at, &d.state, &d.workspaceID, &d.roleID, &d.id, &d.version)
	if err == sql.ErrNoRows {
		return deadline{}, nil
	}
	return d, err
}

func (h *Hub) expireDue(ctx context.Context, now time.Time) (bool, error) {
	var fired bool
	err := h.store.Write(ctx, func(tx *sql.Tx) error {
		d, err := nextDeadline(ctx, tx)
		if err != nil || d.at == "" {
			return err
		}
		at, err := time.Parse(time.RFC3339Nano, d.at)
		if err != nil || at.After(now) {
			return err
		}
		fired = true
		actor := Actor{WorkspaceID: d.workspaceID, RoleID: d.roleID}
		if d.kind == "task" {
			key := fmt.Sprintf("task:%d:deadline:%d:%s", d.id, d.version, d.at)
			return event(ctx, tx, actor, "hub", "task.overdue", d.id, key, timestamp(now),
				map[string]any{"contract_version": d.version, "deadline": d.at, "state": d.state, "notify_commander": true})
		}
		actor.Generation = d.version
		if _, err := tx.ExecContext(ctx, "UPDATE pending_prompts SET state='stale' WHERE id=?", d.id); err != nil {
			return err
		}
		return event(ctx, tx, actor, "hub", "prompt.stale", d.id, "", timestamp(now), map[string]string{"previous": d.state, "expires_at": d.at})
	})
	return fired, err
}

// ReconcileStartup invalidates volatile CLI observations and processes due deadlines.
func (h *Hub) ReconcileStartup(ctx context.Context) error {
	if err := h.store.Write(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `UPDATE instances SET status='unknown'
   WHERE status IN ('starting','idle','busy') AND EXISTS (
    SELECT 1 FROM roles WHERE roles.id=instances.role_id AND roles.deleted_at IS NULL
    AND roles.current_generation=instances.generation)
   RETURNING id,workspace_id,role_id,generation`)
		if err != nil {
			return err
		}
		type changedInstance struct {
			Actor
			ID int64
		}
		changed, err := readRows(rows, func(r scanner) (changedInstance, error) {
			var entry changedInstance
			err := r.Scan(&entry.ID, &entry.WorkspaceID, &entry.RoleID, &entry.Generation)
			return entry, err
		})
		if err != nil {
			return err
		}
		at := currentTime()
		for _, entry := range changed {
			if err := event(ctx, tx, entry.Actor, "hub", "instance.observation_lost", entry.ID, "", at, map[string]string{"status": "unknown"}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	for {
		fired, err := h.expireDue(ctx, time.Now())
		if err != nil || !fired {
			return err
		}
	}
}

// RunDeadlines arms one timer at the next durable deadline, or waits for a
// commit if none exists. The write transaction rechecks eligibility at firing.
func (h *Hub) RunDeadlines(ctx context.Context) error {
	for ctx.Err() == nil {
		changed := h.store.Changed()
		d, err := nextDeadline(ctx, h.store.Reader())
		if err != nil {
			return err
		}
		var alarm <-chan time.Time
		var timer *time.Timer
		if d.at != "" {
			at, err := time.Parse(time.RFC3339Nano, d.at)
			if err != nil {
				return err
			}
			wait := time.Until(at)
			if wait <= 0 {
				if _, err := h.expireDue(ctx, time.Now()); err != nil {
					return err
				}
				continue
			}
			timer = time.NewTimer(wait)
			alarm = timer.C
		}
		select {
		case <-ctx.Done():
		case <-changed:
		case <-alarm:
		}
		if timer != nil {
			timer.Stop()
		}
	}
	return ctx.Err()
}
