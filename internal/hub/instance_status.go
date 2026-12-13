package hub

import (
	"context"
	"database/sql"
	"fmt"
)

var instanceTransitions = map[string][]string{
	"starting": {"idle", "busy", "waiting", "offline", "unknown"},
	"idle":     {"busy", "waiting", "draining", "offline", "unknown"},
	"busy":     {"idle", "waiting", "draining", "offline", "unknown"},
	"waiting":  {"idle", "busy", "draining", "offline", "unknown"},
	"draining": {"idle", "waiting", "offline", "unknown"},
	"unknown":  {"idle", "busy", "waiting", "draining", "offline"},
	"offline":  {},
}

func (h *Hub) SetInstanceStatus(ctx context.Context, actor Actor, next string) error {
	return h.store.Write(ctx, func(tx *sql.Tx) error {
		if err := fence(ctx, tx, actor); err != nil {
			return err
		}
		var id int64
		var state string
		if err := tx.QueryRowContext(ctx, "SELECT id,status FROM instances WHERE role_id=? AND generation=?", actor.RoleID, actor.Generation).
			Scan(&id, &state); err != nil {
			return notFound(err)
		}
		if state == next {
			return nil
		}
		valid := false
		for _, allowed := range instanceTransitions[state] {
			if allowed == next {
				valid = true
				break
			}
		}
		if !valid {
			return fmt.Errorf("%w: cannot transition instance from %s to %s", ErrConflict, state, next)
		}
		at := currentTime()
		if _, err := tx.ExecContext(ctx, "UPDATE instances SET status=?,ended_at=CASE WHEN ?='offline' THEN ? ELSE ended_at END WHERE id=?",
			next, next, at, id); err != nil {
			return err
		}
		return event(ctx, tx, actor, "adapter", "instance.status_changed", id, "", at,
			map[string]string{"previous": state, "status": next})
	})
}
