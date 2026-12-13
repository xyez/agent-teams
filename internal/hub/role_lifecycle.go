package hub

import (
	"context"
	"database/sql"
	"fmt"

	"agent-teams/internal/store"
)

type RoleLifecycleOptions struct {
	Resume bool `json:"resume,omitempty"`
}

type RoleLifecycle func(context.Context, Workspace, int64, string, RoleLifecycleOptions) (string, error)

type RoleLifecycleResult struct {
	OK     bool   `json:"ok"`
	Output string `json:"output"`
}

// CommanderRoleLifecycle authorizes one native CLI operation in a read snapshot,
// then releases the transaction before invoking the lifecycle controller.
func (h *Hub) CommanderRoleLifecycle(ctx context.Context, actor Actor, target int64, action string, options ...RoleLifecycleOptions) (*RoleLifecycleResult, error) {
	switch action {
	case "spawn", "recycle", "retire":
	default:
		return nil, fmt.Errorf("%w: unsupported role lifecycle action", ErrInvalid)
	}
	var opts RoleLifecycleOptions
	if len(options) > 0 {
		opts = options[0]
	}
	if opts.Resume && action != "recycle" {
		return nil, fmt.Errorf("%w: resume is only valid for recycle", ErrInvalid)
	}
	var workspace Workspace
	err := h.store.View(ctx, func(r store.Reader) error {
		if err := commanderFence(ctx, r, actor); err != nil {
			return err
		}
		if target == actor.RoleID && action != "spawn" {
			return fmt.Errorf("%w: commander cannot %s itself", ErrConflict, action)
		}
		var found int64
		err := r.QueryRowContext(ctx, "SELECT id FROM roles WHERE workspace_id=? AND id=? AND deleted_at IS NULL", actor.WorkspaceID, target).Scan(&found)
		if err == sql.ErrNoRows {
			return fmt.Errorf("%w: target role is unavailable in this workspace", ErrConflict)
		}
		if err != nil {
			return err
		}
		workspace, err = workspaceRow(r.QueryRowContext(ctx, "SELECT "+workspaceFields+" FROM workspaces WHERE id=? AND deleted_at IS NULL", actor.WorkspaceID))
		return err
	})
	if err != nil {
		return nil, err
	}
	if h.roleLifecycle == nil {
		return nil, fmt.Errorf("%w: role lifecycle controller is not configured", ErrConflict)
	}
	output, err := h.roleLifecycle(ctx, workspace, target, action, opts)
	result := &RoleLifecycleResult{OK: err == nil, Output: output}
	if err != nil {
		return result, fmt.Errorf("%w: agt %s failed: %v", ErrConflict, action, err)
	}
	return result, nil
}
