package hub

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"
)

const (
	agyProbeInterval = 2 * time.Second
	agyQuietWindow   = 20 * time.Second
)

type agyPendingInstance struct {
	Actor
	ID                                  int64
	Pane, Root, Config, Status, Adapter string
	LatestEvent                         int64
	LatestEventAt                       time.Time
}

// AGYIdleScreen is read-only evidence from the exact owned pane. The observer
// never edits the terminal. The resident still verifies the composer at send time.
type AGYIdleScreen struct {
	Frame       string
	Interrupted bool
}

type AGYIdleProbe func(context.Context, Workspace, Actor, string, string) AGYIdleScreen

const agyPendingInbox = `EXISTS (
	SELECT 1 FROM messages m WHERE m.workspace_id=i.workspace_id AND m.recipient_role_id=i.role_id
	AND m.state='queued'
)`

const agyNoPrompt = `NOT EXISTS (
	SELECT 1 FROM pending_prompts p WHERE p.instance_id=i.id AND p.state IN ('open','responding')
)`

func (h *Hub) agyPending(ctx context.Context) ([]agyPendingInstance, error) {
	rows, err := h.store.Reader().QueryContext(ctx, `SELECT i.workspace_id,i.role_id,i.generation,i.id,i.tmux_pane,w.root_path,w.config_json,i.status,i.adapter,
		COALESCE(e.seq,0),COALESCE(e.recorded_at,'')
		FROM instances i
		JOIN workspaces w ON w.id=i.workspace_id AND w.deleted_at IS NULL
		JOIN roles r ON r.id=i.role_id AND r.current_generation=i.generation AND r.deleted_at IS NULL
		LEFT JOIN events e ON e.seq=(SELECT MAX(ev.seq) FROM events ev
			WHERE ev.workspace_id=i.workspace_id AND ev.instance_id=i.id
			AND ev.type IN ('instance.callback','instance.status_changed','instance.activated','instance.observation_lost','instance.pane_bound'))
		WHERE ((i.adapter='agy' AND i.status IN ('busy','unknown')) OR (i.adapter='claude' AND i.status='unknown')) AND i.tmux_pane IS NOT NULL
		AND `+agyPendingInbox+` AND `+agyNoPrompt)
	if err != nil {
		return nil, err
	}
	return readRows(rows, func(row scanner) (agyPendingInstance, error) {
		var i agyPendingInstance
		var at string
		err := row.Scan(&i.WorkspaceID, &i.RoleID, &i.Generation, &i.ID, &i.Pane, &i.Root, &i.Config, &i.Status, &i.Adapter, &i.LatestEvent, &at)
		i.LatestEventAt, _ = time.Parse(time.RFC3339Nano, at)
		return i, err
	})
}

func (h *Hub) recoverAGYIdle(ctx context.Context, candidate agyPendingInstance) error {
	return h.store.Write(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `UPDATE instances AS i SET status='idle'
			WHERE i.id=? AND i.adapter=? AND i.status=? AND i.tmux_pane=?
			AND ((i.adapter='agy' AND i.status IN ('busy','unknown')) OR (i.adapter='claude' AND i.status='unknown'))
			AND EXISTS (SELECT 1 FROM roles r WHERE r.id=i.role_id AND r.current_generation=i.generation AND r.deleted_at IS NULL)
			AND NOT EXISTS (SELECT 1 FROM events e WHERE e.workspace_id=i.workspace_id AND e.instance_id=i.id AND e.seq>?
				AND e.type IN ('instance.callback','instance.status_changed','instance.activated','instance.observation_lost','instance.pane_bound'))
			AND `+agyPendingInbox+` AND `+agyNoPrompt,
			candidate.ID, candidate.Adapter, candidate.Status, candidate.Pane, candidate.LatestEvent)
		if err != nil {
			return err
		}
		changed, err := result.RowsAffected()
		if err != nil || changed == 0 {
			return err
		}
		// Existing residents consume this event even when only the Hub was reloaded.
		return event(ctx, tx, candidate.Actor, "hub", "instance.callback", candidate.ID, "", currentTime(),
			map[string]any{"adapter": candidate.Adapter, "event": "NativeIdleComposer", "status": "idle", "status_changed": true})
	})
}

func (h *Hub) runAGYIdleRecovery(ctx context.Context, probe AGYIdleProbe) error {
	type sample struct {
		instance agyPendingInstance
		screen   AGYIdleScreen
		since    time.Time
	}
	previous := make(map[Actor]sample)
	for {
		changed := h.Changed()
		instances, err := h.agyPending(ctx)
		if err != nil {
			return err
		}
		if len(instances) == 0 {
			clear(previous)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-changed:
				continue
			}
		}
		now := time.Now()
		next := make(map[Actor]sample)
		for _, candidate := range instances {
			if candidate.LatestEventAt.IsZero() {
				continue
			}
			screen := probe(ctx, Workspace{ID: candidate.WorkspaceID, Root: candidate.Root, Config: json.RawMessage(candidate.Config)}, candidate.Actor, candidate.Pane, candidate.Adapter)
			if screen.Frame == "" {
				continue
			}
			last := previous[candidate.Actor]
			if last.instance != candidate || last.screen != screen {
				next[candidate.Actor] = sample{candidate, screen, now}
				continue
			}
			if (candidate.Adapter != "agy" || !screen.Interrupted) &&
				(now.Sub(last.since) < agyQuietWindow || now.Sub(candidate.LatestEventAt) < agyQuietWindow) {
				next[candidate.Actor] = last
				continue
			}
			if err := h.recoverAGYIdle(ctx, candidate); err != nil {
				return err
			}
		}
		previous = next
		timer := time.NewTimer(agyProbeInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}
