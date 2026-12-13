package hub

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	"agent-teams/internal/adapter"
	"agent-teams/internal/policy"
	"agent-teams/internal/store"
)

type inboxRosterRole struct {
	ID             int64    `json:"id"`
	Name           string   `json:"name"`
	Mode           string   `json:"mode,omitempty"`
	Status         string   `json:"status"`
	TaskID         int64    `json:"task_id,omitempty"`
	Unread         int      `json:"unread"`
	ContextPercent *float64 `json:"context_percent,omitempty"`
	ContextTokens  *int64   `json:"context_tokens,omitempty"`
}

// instanceInbox keeps the generation fence, messages and optional commander
// roster in one read snapshot. The default InstanceInbox contract stays an array.
func (h *Hub) instanceInbox(ctx context.Context, actor Actor, after int64, limit int, withRoster bool) (messages []Message, roster []inboxRosterRole, err error) {
	if limit < 1 {
		return nil, nil, fmt.Errorf("%w: limit must be positive", ErrInvalid)
	}
	err = h.store.View(ctx, func(r store.Reader) error {
		if err := fence(ctx, r, actor); err != nil {
			return err
		}
		var err error
		messages, err = inbox(ctx, r, actor.WorkspaceID, actor.RoleID, after, limit)
		if err != nil || !withRoster {
			return err
		}
		var raw string
		if err := r.QueryRowContext(ctx, "SELECT policy_json FROM roles WHERE workspace_id=? AND id=?", actor.WorkspaceID, actor.RoleID).Scan(&raw); err != nil {
			return err
		}
		var metadata policy.Role
		if err := json.Unmarshal([]byte(raw), &metadata); err != nil {
			return err
		}
		if !metadata.Commander {
			return nil
		}
		roster, err = inboxRoster(ctx, r, actor.WorkspaceID)
		return err
	})
	return messages, roster, err
}

func inboxRoster(ctx context.Context, r store.Reader, workspace int64) ([]inboxRosterRole, error) {
	rows, err := r.QueryContext(ctx, `SELECT r.id,r.name,r.policy_json,coalesce(i.status,'offline'),
  coalesce((SELECT t.id FROM tasks t WHERE t.workspace_id=r.workspace_id AND t.owner_role_id=r.id
   AND t.state NOT IN ('closed','cancelled') ORDER BY t.updated_at DESC,t.id DESC LIMIT 1),0),
  (SELECT count(*) FROM messages m WHERE m.workspace_id=r.workspace_id AND m.recipient_role_id=r.id AND m.state IN ('queued','notified')),i.context_sample_json
  FROM roles r LEFT JOIN instances i ON i.workspace_id=r.workspace_id AND i.role_id=r.id AND i.generation=r.current_generation
  WHERE r.workspace_id=? AND r.deleted_at IS NULL ORDER BY r.id`, workspace)
	if err != nil {
		return nil, err
	}
	return readRows(rows, func(row scanner) (inboxRosterRole, error) {
		var value inboxRosterRole
		var raw string
		var sample sql.NullString
		if err := row.Scan(&value.ID, &value.Name, &raw, &value.Status, &value.TaskID, &value.Unread, &sample); err != nil {
			return value, err
		}
		var metadata policy.Role
		if err := json.Unmarshal([]byte(raw), &metadata); err != nil {
			return value, err
		}
		if sample.Valid {
			var contextSample *adapter.ContextSample
			if err := json.Unmarshal([]byte(sample.String), &contextSample); err != nil {
				return value, err
			}
			if contextSample != nil {
				value.ContextPercent, value.ContextTokens = contextSample.Percent, contextSample.TotalTokens
			}
		}
		value.Mode = metadata.Mode
		return value, nil
	})
}
