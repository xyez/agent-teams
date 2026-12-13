package hub

import (
	"context"
	"database/sql"
	"encoding/json"

	"agent-teams/internal/store"
)

type PendingPrompt struct {
	ID         int64
	Generation int64
	State      string
	Kind       string
	Display    json.RawMessage
	ExpiresAt  sql.NullString
}

type Recovery struct {
	EventSeq int64           `json:"event_seq"`
	Inbox    []Message       `json:"inbox"`
	Tasks    []Task          `json:"tasks"`
	Prompts  []PendingPrompt `json:"prompts"`
	Handoff  *Handoff        `json:"handoff"`
}

// Recover reads a consistent snapshot from committed state. In particular, a
// pulled message is still pending, and no work or native request is replayed.
func (h *Hub) Recover(ctx context.Context, actor Actor) (Recovery, error) {
	var result Recovery
	err := h.store.View(ctx, func(tx store.Reader) error {
		if err := fence(ctx, tx, actor); err != nil {
			return err
		}
		err := tx.QueryRowContext(ctx, "SELECT coalesce(max(seq),0) FROM events WHERE workspace_id=?",
			actor.WorkspaceID).Scan(&result.EventSeq)
		if err != nil {
			return err
		}
		result.Inbox, err = inbox(ctx, tx, actor.WorkspaceID, actor.RoleID, 0, -1)
		if err != nil {
			return err
		}
		result.Handoff, err = loadHandoff(ctx, tx, actor)
		if err != nil {
			return err
		}
		result.Tasks, err = recoveryTasks(ctx, tx, actor)
		if err != nil {
			return err
		}
		result.Prompts, err = recoveryPrompts(ctx, tx, actor)
		return err
	})
	if err != nil {
		return Recovery{}, err
	}
	return result, nil
}

func recoveryTasks(ctx context.Context, tx store.Reader, actor Actor) ([]Task, error) {
	rows, err := tx.QueryContext(ctx, "SELECT "+taskFields+
		" FROM tasks WHERE workspace_id=? AND owner_role_id=? AND state NOT IN ('closed','cancelled') ORDER BY id",
		actor.WorkspaceID, actor.RoleID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var tasks []Task
	for rows.Next() {
		task, err := readTask(rows)
		if err != nil {
			return nil, err
		}
		tasks = append(tasks, task)
	}
	return tasks, rows.Err()
}

func recoveryPrompts(ctx context.Context, tx store.Reader, actor Actor) ([]PendingPrompt, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id,generation,state,kind,display_json,expires_at FROM pending_prompts
	WHERE workspace_id=? AND role_id=? AND state IN ('open','responding') ORDER BY id`, actor.WorkspaceID, actor.RoleID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var prompts []PendingPrompt
	for rows.Next() {
		var prompt PendingPrompt
		var display string
		if err := rows.Scan(&prompt.ID, &prompt.Generation, &prompt.State, &prompt.Kind, &display, &prompt.ExpiresAt); err != nil {
			return nil, err
		}
		prompt.Display = json.RawMessage(display)
		prompts = append(prompts, prompt)
	}
	return prompts, rows.Err()
}
