package hub

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	"agent-teams/internal/policy"
)

type RoleCreate struct {
	Model         string          `json:"model,omitempty"`
	Pools         []string        `json:"pools,omitempty"`
	Name          string          `json:"name"`
	CLI           string          `json:"cli"`
	Duties        string          `json:"duties,omitempty"`
	Mode          string          `json:"mode,omitempty"`
	ReviewRole    string          `json:"review_role,omitempty"`
	Subscriptions json.RawMessage `json:"subscriptions,omitempty"`
	PolicyFiles   []string        `json:"policy_files,omitempty"`
	WorktreeRepo  string          `json:"worktree_repo,omitempty"`
}

type RoleCreateResult struct {
	ID int64 `json:"id"`
	RoleUpdateResult
}

func validateRoleCLI(cli string) error {
	switch cli {
	case "claude", "codex", "agy":
		return nil
	}
	return fmt.Errorf("%w: cli must be claude, codex or agy", ErrInvalid)
}

func (h *Hub) CommanderCreateRole(ctx context.Context, actor Actor, spec RoleCreate) (RoleCreateResult, error) {
	var id int64
	var metadata []byte
	err := h.store.Write(ctx, func(tx *sql.Tx) error {
		if err := commanderFence(ctx, tx, actor); err != nil {
			return err
		}
		if spec.Name == "" {
			return fmt.Errorf("%w: role name required", ErrInvalid)
		}
		if err := (policy.Role{Model: spec.Model}).ValidateModel(); err != nil {
			return fmt.Errorf("%w: %v", ErrInvalid, err)
		}
		if err := validateRoleCLI(spec.CLI); err != nil {
			return err
		}
		if _, err := (policy.Role{Mode: spec.Mode}).OnDemand(); err != nil {
			return fmt.Errorf("%w: %v", ErrInvalid, err)
		}
		pools, err := policy.NormalizePools(spec.Pools)
		if err != nil {
			return fmt.Errorf("%w: %v", ErrInvalid, err)
		}
		spec.Pools = pools
		subscriptions, err := canonicalJSON(spec.Subscriptions)
		if err != nil {
			return err
		}
		metadata, err = json.Marshal(spec)
		if err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, `INSERT INTO roles(workspace_id,name,cli,duties,subscriptions_json,policy_json)
   VALUES(?,?,?,?,?,?) RETURNING id`, actor.WorkspaceID, spec.Name, spec.CLI, spec.Duties, subscriptions, string(metadata)).Scan(&id); err != nil {
			return err
		}
		return event(ctx, tx, actor, "instance", "role.created", id, "", currentTime(), nil)
	})
	if err != nil {
		return RoleCreateResult{}, err
	}
	result := RoleCreateResult{ID: id, RoleUpdateResult: RoleUpdateResult{OK: true}}
	result.ConfigSynced, err = h.syncRoleCreated(ctx, actor.WorkspaceID, spec.Name, metadata)
	if err != nil {
		result.ConfigSyncError = err.Error()
	}
	return result, nil
}

func (h *Hub) CommanderDeleteRole(ctx context.Context, actor Actor, id int64) (RoleUpdateResult, error) {
	var name string
	var ephemeral bool
	err := h.store.Write(ctx, func(tx *sql.Tx) error {
		if err := commanderFence(ctx, tx, actor); err != nil {
			return err
		}
		if id == actor.RoleID {
			return fmt.Errorf("%w: commander cannot delete itself", ErrConflict)
		}
		role, err := roleRow(tx.QueryRowContext(ctx, "SELECT "+roleFields+" FROM roles WHERE workspace_id=? AND id=? AND deleted_at IS NULL", actor.WorkspaceID, id))
		if err != nil {
			return err
		}
		var metadata policy.Role
		if err := json.Unmarshal(role.Policy, &metadata); err != nil {
			return err
		}
		ephemeral = metadata.Ephemeral
		if role.CurrentGeneration != 0 {
			var status string
			err := tx.QueryRowContext(ctx, "SELECT status FROM instances WHERE workspace_id=? AND role_id=? AND generation=?", actor.WorkspaceID, id, role.CurrentGeneration).Scan(&status)
			if err == sql.ErrNoRows {
				return fmt.Errorf("%w: current role instance is unknown", ErrConflict)
			}
			if err != nil {
				return err
			}
			if status != "offline" {
				return fmt.Errorf("%w: current role instance is not offline", ErrConflict)
			}
		}
		var active bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tasks WHERE workspace_id=? AND (owner_role_id=? OR reviewer_role_id=?) AND state NOT IN ('closed','cancelled'))`, actor.WorkspaceID, id, id).Scan(&active); err != nil {
			return err
		}
		if active {
			return fmt.Errorf("%w: role has unfinished tasks", ErrConflict)
		}
		if ephemeral {
			var pending bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pending_prompts WHERE workspace_id=? AND role_id=? AND state IN ('open','responding'))`, actor.WorkspaceID, id).Scan(&pending); err != nil {
				return err
			}
			if pending {
				return fmt.Errorf("%w: role has unanswered prompts", ErrConflict)
			}
		}
		name = role.Name
		at := currentTime()
		if _, err := tx.ExecContext(ctx, "UPDATE roles SET deleted_at=? WHERE workspace_id=? AND id=?", at, actor.WorkspaceID, id); err != nil {
			return err
		}
		return event(ctx, tx, actor, "instance", "role.deleted", id, "", at, nil)
	})
	if err != nil {
		return RoleUpdateResult{}, err
	}
	result := RoleUpdateResult{OK: true}
	if ephemeral {
		return result, nil
	}
	result.ConfigSynced, err = h.syncRoleDeleted(ctx, actor.WorkspaceID, name)
	if err != nil {
		result.ConfigSyncError = err.Error()
	}
	return result, nil
}
