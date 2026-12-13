package hub

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"agent-teams/internal/policy"
	"agent-teams/internal/store"
)

type poolRole struct {
	ID, Generation int64
	Status         sql.NullString
	Policy         policy.Role
}

func matchingPoolRoles(ctx context.Context, r store.Reader, workspace int64, pool string) ([]poolRole, error) {
	rows, err := r.QueryContext(ctx, `SELECT r.id,r.current_generation,r.policy_json,i.status FROM roles r LEFT JOIN instances i ON i.role_id=r.id AND i.generation=r.current_generation WHERE r.workspace_id=? AND r.deleted_at IS NULL ORDER BY r.id`, workspace)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []poolRole
	for rows.Next() {
		var role poolRole
		var raw string
		if err := rows.Scan(&role.ID, &role.Generation, &raw, &role.Status); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(raw), &role.Policy); err != nil {
			return nil, err
		}
		if slices.Contains(role.Policy.Pools, pool) {
			out = append(out, role)
		}
	}
	return out, rows.Err()
}
func queuePoolTaskOpen(ctx context.Context, tx *sql.Tx, workspace, id int64) error {
	task, err := readTask(tx.QueryRowContext(ctx, "SELECT "+taskFields+" FROM tasks WHERE workspace_id=? AND id=?", workspace, id))
	if err != nil {
		return err
	}
	if task.Pool == "" || task.State != "open" || task.ClaimGeneration.Valid {
		return nil
	}
	members, err := matchingPoolRoles(ctx, tx, workspace, task.Pool)
	if err != nil {
		return err
	}
	payload, err := json.Marshal(map[string]any{"type": "task.pool_open", "task_id": id, "contract_version": task.ContractVersion, "pool": task.Pool, "subject": fmt.Sprintf("任务池 %s · 任务 #%d", task.Pool, id), "body": fmt.Sprintf("任务 #%d（v%d）可领取；请使用 task_list 查看，并以 task_claim 竞争领取。", id, task.ContractVersion)})
	if err != nil {
		return err
	}
	canonical, err := canonicalJSON(payload)
	if err != nil {
		return err
	}
	for _, member := range members {
		var message int64
		if err := sendMessage(ctx, tx, Actor{WorkspaceID: workspace}, MessageSpec{RecipientRoleID: member.ID, Payload: payload, Key: fmt.Sprintf("pool-task-open:%d:%d:to:%d", id, task.ContractVersion, member.ID)}, canonical, "operator", &message); err != nil {
			return err
		}
	}
	return nil
}
func taskDestination(raw json.RawMessage, owner int64, pool string) error {
	var input map[string]json.RawMessage
	if err := args(raw, &input); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	_, hasOwner := input["owner_role_id"]
	_, hasPool := input["pool"]
	if hasOwner == hasPool || hasOwner && owner < 1 {
		return fmt.Errorf("%w: exactly one of owner_role_id or pool is required", ErrInvalid)
	}
	if hasPool {
		if err := policy.ValidatePool(pool); err != nil {
			return fmt.Errorf("%w: %v", ErrInvalid, err)
		}
	}
	return nil
}

type taskListInput struct {
	Pool  *string `json:"pool,omitempty"`
	State *string `json:"state,omitempty"`
	After int64   `json:"after,omitempty"`
	Limit *int    `json:"limit,omitempty"`
}
type taskListItem struct {
	ID      int64  `json:"id"`
	State   string `json:"state"`
	Version int64  `json:"contract_version"`
	Owner   int64  `json:"owner_role_id"`
	Pool    string `json:"pool,omitempty"`
	Parent  int64  `json:"parent_task_id,omitempty"`
	Title   string `json:"title,omitempty"`
	Goal    string `json:"goal,omitempty"`
}

func (h *Hub) listTasksFor(ctx context.Context, actor Actor, input taskListInput) (any, error) {
	limit := 50
	if input.Limit != nil {
		limit = *input.Limit
	}
	if input.After < 0 || limit < 1 || limit > 100 {
		return nil, fmt.Errorf("%w: after>=0 and limit 1..100 required", ErrInvalid)
	}
	if input.Pool != nil {
		if err := policy.ValidatePool(*input.Pool); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
		}
	}
	if input.State != nil && !slices.Contains([]string{"open", "claimed", "blocked", "delivered", "closed", "cancelled"}, *input.State) {
		return nil, fmt.Errorf("%w: invalid task state", ErrInvalid)
	}
	out := struct {
		Items  []taskListItem `json:"items"`
		Cursor int64          `json:"cursor"`
	}{Items: []taskListItem{}, Cursor: input.After}
	err := h.store.View(ctx, func(r store.Reader) error {
		if err := fence(ctx, r, actor); err != nil {
			return err
		}
		var raw string
		if err := r.QueryRowContext(ctx, "SELECT policy_json FROM roles WHERE workspace_id=? AND id=?", actor.WorkspaceID, actor.RoleID).Scan(&raw); err != nil {
			return err
		}
		var role policy.Role
		if err := json.Unmarshal([]byte(raw), &role); err != nil {
			return err
		}
		query := "SELECT " + taskFields + " FROM tasks WHERE workspace_id=? AND id>?"
		params := []any{actor.WorkspaceID, input.After}
		if input.State == nil {
			query += " AND state NOT IN ('closed','cancelled')"
		} else {
			query += " AND state=?"
			params = append(params, *input.State)
		}
		if input.Pool != nil {
			query += " AND pool=?"
			params = append(params, *input.Pool)
		}
		if !role.Commander {
			query += " AND (owner_role_id=?"
			params = append(params, actor.RoleID)
			if len(role.Pools) > 0 {
				query += " OR pool IN (" + strings.TrimSuffix(strings.Repeat("?,", len(role.Pools)), ",") + ")"
				for _, pool := range role.Pools {
					params = append(params, pool)
				}
			}
			query += ")"
		}
		query += " ORDER BY id LIMIT ?"
		params = append(params, limit)
		rows, err := r.QueryContext(ctx, query, params...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			task, err := readTask(rows)
			if err != nil {
				return err
			}
			item := taskListItem{ID: task.ID, State: task.State, Version: task.ContractVersion, Owner: task.OwnerRoleID, Pool: task.Pool, Parent: task.ParentTaskID}
			var summary map[string]json.RawMessage
			_ = json.Unmarshal(task.Handoff, &summary)
			_ = json.Unmarshal(summary["title"], &item.Title)
			_ = json.Unmarshal(summary["goal"], &item.Goal)
			out.Items = append(out.Items, item)
			out.Cursor = task.ID
		}
		return rows.Err()
	})
	return out, err
}
