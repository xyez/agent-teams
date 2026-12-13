package hub

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	"agent-teams/internal/policy"
)

// commanderFence is evaluated in the same transaction as each commander operation.
func commanderFence(ctx context.Context, tx storeReader, actor Actor) error {
	if actor.RoleID < 1 || actor.Generation < 1 {
		return fmt.Errorf("%w: commander instance identity required", ErrConflict)
	}
	if err := fence(ctx, tx, actor); err != nil {
		return err
	}
	var raw string
	if err := tx.QueryRowContext(ctx, "SELECT policy_json FROM roles WHERE workspace_id=? AND id=? AND deleted_at IS NULL", actor.WorkspaceID, actor.RoleID).Scan(&raw); err != nil {
		return notFound(err)
	}
	var role policy.Role
	if err := json.Unmarshal([]byte(raw), &role); err != nil {
		return err
	}
	if !role.Commander {
		return fmt.Errorf("%w: commander role required", ErrConflict)
	}
	return nil
}

type RoleMetadata struct {
	Model             string          `json:"model"`
	Pools             []string        `json:"pools,omitempty"`
	ToolProfile       string          `json:"tool_profile,omitempty"`
	ID                int64           `json:"id"`
	Name              string          `json:"name"`
	CLI               string          `json:"cli"`
	Duties            string          `json:"duties"`
	Subscriptions     json.RawMessage `json:"subscriptions"`
	CurrentGeneration int64           `json:"current_generation"`
	Commander         bool            `json:"commander"`
	Mode              string          `json:"mode,omitempty"`
	ReviewRole        string          `json:"review_role,omitempty"`
}

type RoleUpdate struct {
	Model         *string         `json:"model,omitempty"`
	Pools         *[]string       `json:"pools,omitempty"`
	CLI           *string         `json:"cli,omitempty"`
	PolicyFiles   *[]string       `json:"policy_files,omitempty"`
	Duties        *string         `json:"duties,omitempty"`
	ReviewRole    *string         `json:"review_role,omitempty"`
	Mode          *string         `json:"mode,omitempty"`
	Subscriptions json.RawMessage `json:"subscriptions,omitempty"`
}

func (h *Hub) CommanderRoles(ctx context.Context, actor Actor) ([]RoleMetadata, error) {
	out := make([]RoleMetadata, 0)
	err := h.store.Write(ctx, func(tx *sql.Tx) error {
		if err := commanderFence(ctx, tx, actor); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, "SELECT "+roleFields+" FROM roles WHERE workspace_id=? AND deleted_at IS NULL ORDER BY id", actor.WorkspaceID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			role, err := roleRow(rows)
			if err != nil {
				return err
			}
			var metadata policy.Role
			if err := json.Unmarshal(role.Policy, &metadata); err != nil {
				return err
			}
			out = append(out, RoleMetadata{Model: metadata.Model, Pools: metadata.Pools, ToolProfile: metadata.ToolProfile, ID: role.ID, Name: role.Name, CLI: role.CLI, Duties: role.Duties, Subscriptions: role.Subscriptions, CurrentGeneration: role.CurrentGeneration, Commander: metadata.Commander, Mode: metadata.Mode, ReviewRole: metadata.ReviewRole})
		}
		return rows.Err()
	})
	return out, err
}

type RoleUpdateResult struct {
	OK              bool   `json:"ok"`
	ConfigSynced    bool   `json:"config_synced"`
	ConfigSyncError string `json:"config_sync_error,omitempty"`
}

func (h *Hub) CommanderUpdateRole(ctx context.Context, actor Actor, id int64, update RoleUpdate) (RoleUpdateResult, error) {
	var name string
	var ephemeral bool
	err := h.store.Write(ctx, func(tx *sql.Tx) error {
		if err := commanderFence(ctx, tx, actor); err != nil {
			return err
		}
		role, err := roleRow(tx.QueryRowContext(ctx, "SELECT "+roleFields+" FROM roles WHERE workspace_id=? AND id=? AND deleted_at IS NULL", actor.WorkspaceID, id))
		if err != nil {
			return err
		}
		name = role.Name
		var rolePolicy policy.Role
		if err := json.Unmarshal(role.Policy, &rolePolicy); err != nil {
			return err
		}
		ephemeral = rolePolicy.Ephemeral
		var metadata map[string]json.RawMessage
		if err := json.Unmarshal(role.Policy, &metadata); err != nil {
			return err
		}
		if metadata == nil {
			metadata = make(map[string]json.RawMessage)
		}
		if update.Model != nil {
			if err := (policy.Role{Model: *update.Model}).ValidateModel(); err != nil {
				return fmt.Errorf("%w: %v", ErrInvalid, err)
			}
			metadata["model"], _ = json.Marshal(*update.Model)
		}
		if update.CLI != nil {
			if err := validateRoleCLI(*update.CLI); err != nil {
				return err
			}
			role.CLI = *update.CLI
			metadata["cli"], _ = json.Marshal(*update.CLI)
		}
		if update.Pools != nil {
			pools, err := policy.NormalizePools(*update.Pools)
			if err != nil {
				return fmt.Errorf("%w: %v", ErrInvalid, err)
			}
			update.Pools = &pools
			metadata["pools"], _ = json.Marshal(pools)
		}
		if update.PolicyFiles != nil {
			metadata["policy_files"], _ = json.Marshal(*update.PolicyFiles)
		}
		if update.Mode != nil {
			if _, err := (policy.Role{Mode: *update.Mode}).OnDemand(); err != nil {
				return fmt.Errorf("%w: %v", ErrInvalid, err)
			}
			metadata["mode"], _ = json.Marshal(*update.Mode)
		}
		if update.ReviewRole != nil {
			metadata["review_role"], _ = json.Marshal(*update.ReviewRole)
		}
		if update.Duties != nil {
			role.Duties = *update.Duties
		}
		if len(update.Subscriptions) > 0 {
			raw, err := canonicalJSON(update.Subscriptions)
			if err != nil {
				return err
			}
			role.Subscriptions = json.RawMessage(raw)
		}
		raw, err := json.Marshal(metadata)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE roles SET cli=?,duties=?,subscriptions_json=?,policy_json=? WHERE workspace_id=? AND id=?", role.CLI, role.Duties, string(role.Subscriptions), string(raw), actor.WorkspaceID, id); err != nil {
			return err
		}
		return event(ctx, tx, actor, "instance", "role.updated", id, "", currentTime(), update)
	})
	if err != nil {
		return RoleUpdateResult{}, err
	}
	result := RoleUpdateResult{OK: true}
	if ephemeral {
		return result, nil
	}
	result.ConfigSynced, err = h.syncRoleConfig(ctx, actor.WorkspaceID, name, update)
	if err != nil {
		result.ConfigSyncError = err.Error()
	}
	return result, nil
}

// queueTaskAssignment shares the task's write transaction and the existing
// message queue's audit and dispatcher notification path.
func queueTaskAssignment(ctx context.Context, tx *sql.Tx, commander Actor, id int64, task TaskSpec) error {
	var summary struct {
		Title string `json:"title"`
		Goal  string `json:"goal"`
	}
	_ = json.Unmarshal(task.Handoff, &summary)
	subject := fmt.Sprintf("任务 #%d 派单", id)
	if summary.Title != "" {
		subject += "：" + summary.Title
	}
	body := fmt.Sprintf("任务 #%d，合同 v1。", id)
	if summary.Title != "" {
		body += "\n标题：" + summary.Title
	}
	if summary.Goal != "" {
		body += "\n目标：" + summary.Goal
	}
	payload, err := json.Marshal(map[string]any{"type": "task.assigned", "subject": subject, "body": body, "contract_version": 1})
	if err != nil {
		return err
	}
	canonicalPayload, err := canonicalJSON(payload)
	if err != nil {
		return err
	}
	var messageID int64
	return sendMessage(ctx, tx, commander, MessageSpec{RecipientRoleID: task.OwnerRoleID, TaskID: id, Key: fmt.Sprintf("task-assigned:%d", id), Payload: payload}, canonicalPayload, "instance", &messageID)
}

// CommanderCancelTask shares the operator cancellation core but keeps commander
// authorization, task selection and the chosen mutation in one write transaction.
func (h *Hub) CommanderCancelTask(ctx context.Context, actor Actor, id, version int64, evidence string) error {
	return h.store.Write(ctx, func(tx *sql.Tx) error {
		if err := commanderFence(ctx, tx, actor); err != nil {
			return err
		}
		task, err := transitionTask(ctx, tx, Actor{WorkspaceID: actor.WorkspaceID}, id, version)
		if err != nil {
			return err
		}
		if task.ClaimGeneration.Valid && evidence == "" {
			return requestCancellation(ctx, tx, actor.WorkspaceID, task)
		}
		return cancelTask(ctx, tx, actor.WorkspaceID, task, evidence)
	})
}
