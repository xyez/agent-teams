package hub

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
)

// BeginRetire reserves the current owner's stop boundary. It does not revoke
// existing generation-scoped task permissions; the next activation does that.
func (h *Hub) BeginRetire(ctx context.Context, actor Actor, pane string, confirmed bool) error {
	return h.retire(ctx, actor, pane, retireOptions{confirmed: confirmed})
}

// FinishRetire is called only after the operator has stopped the owned runtime.
func (h *Hub) FinishRetire(ctx context.Context, actor Actor, pane string) error {
	return h.retire(ctx, actor, pane, retireOptions{finish: true})
}

type retireOptions struct {
	confirmed, finish, resume bool
}

func (h *Hub) retire(ctx context.Context, actor Actor, pane string, opts retireOptions) error {
	return h.store.Write(ctx, func(tx *sql.Tx) error {
		if err := fence(ctx, tx, actor); err != nil {
			return err
		}
		var id int64
		var storedPane, state, process string
		if err := tx.QueryRowContext(ctx, `SELECT id,coalesce(tmux_pane,''),status,process_json FROM instances WHERE workspace_id=? AND role_id=? AND generation=?`, actor.WorkspaceID, actor.RoleID, actor.Generation).Scan(&id, &storedPane, &state, &process); err != nil {
			return notFound(err)
		}
		if storedPane != pane {
			return fmt.Errorf("%w: instance pane changed during retirement", ErrConflict)
		}
		var adopted AdoptedProcess
		if err := json.Unmarshal([]byte(process), &adopted); err != nil {
			return err
		}
		if adopted.Adopted {
			return fmt.Errorf("%w: adopted native sessions cannot be retired; close them in their native terminal", ErrConflict)
		}
		var reserved bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE workspace_id=? AND instance_id=? AND source='operator' AND type='instance.retire_requested')`, actor.WorkspaceID, id).Scan(&reserved); err != nil {
			return err
		}
		at := currentTime()
		if opts.finish {
			if !reserved && state == "offline" {
				return nil
			}
			if !reserved || state != "draining" && state != "offline" {
				return fmt.Errorf("%w: instance has no pending retirement", ErrConflict)
			}
			if err := stalePrompts(ctx, tx, actor, id, true, "native instance retired", at); err != nil {
				return err
			}

			var completed bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE workspace_id=? AND instance_id=? AND source='operator' AND type='instance.retired')`, actor.WorkspaceID, id).Scan(&completed); err != nil {
				return err
			}
			if completed {
				return nil
			}
			if state != "offline" {
				if _, err := tx.ExecContext(ctx, "UPDATE instances SET status='offline',ended_at=? WHERE id=?", at, id); err != nil {
					return err
				}
			}
			return event(ctx, tx, actor, "operator", "instance.retired", id, "", at, nil)
		}
		if state == "draining" {
			if reserved {
				return nil
			}
			return fmt.Errorf("%w: instance is draining without an operator retirement", ErrConflict)
		}
		if reserved && state == "offline" {
			return nil
		}
		waiting, err := promptWaiting(ctx, tx, id)
		if err != nil {
			return err
		}
		if opts.resume && (waiting || state != "idle" && !(opts.confirmed && state == "unknown")) {
			return fmt.Errorf("%w: resume requires idle or confirmed unknown with no native prompt (current: %s)", ErrConflict, state)
		}
		if !opts.resume && !opts.confirmed && (state != "idle" || waiting) {
			return fmt.Errorf("%w: retire requires idle with no native prompt (current: %s); inspect the native pane or use --confirm-stopped", ErrConflict, state)
		}
		if _, err := tx.ExecContext(ctx, "UPDATE instances SET status='draining' WHERE id=?", id); err != nil {
			return err
		}
		return event(ctx, tx, actor, "operator", "instance.retire_requested", id, "", at, map[string]any{"previous": state, "confirmed_stopped": opts.confirmed, "pane": pane})
	})
}
