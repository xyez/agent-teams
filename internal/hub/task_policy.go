package hub

import (
	"context"
	"database/sql"
	"fmt"

	"agent-teams/internal/policy"
)

// Policy files are read before taking the writer transaction. An instance's
// recorded snapshot takes precedence; fallback selection checks its source config.
type taskPolicySelection struct {
	loaded     Workspace
	fallback   *policy.Snapshot
	rolePolicy string
}

func (h *Hub) prepareTaskPolicy(ctx context.Context, workspace, owner int64) (taskPolicySelection, error) {
	var selection taskPolicySelection
	observed, _, err := currentInstance(ctx, h.store.Reader(), workspace, owner)
	if err != nil && err != ErrNotFound {
		return selection, err
	}
	if observed.Launch.Policy == nil {
		selection.loaded, err = workspaceRow(h.store.Reader().QueryRowContext(ctx, "SELECT "+workspaceFields+" FROM workspaces WHERE id=? AND deleted_at IS NULL", workspace))
		if err != nil {
			return selection, err
		}
		err = h.store.Reader().QueryRowContext(ctx, "SELECT policy_json FROM roles WHERE workspace_id=? AND id=? AND deleted_at IS NULL", workspace, owner).Scan(&selection.rolePolicy)
		if err != nil {
			return selection, notFound(err)
		}
		selection.fallback, _, err = policy.LoadForRole(selection.loaded.Root, selection.loaded.Config, []byte(selection.rolePolicy))
	}
	return selection, err
}

func (selection taskPolicySelection) selectPolicy(ctx context.Context, tx *sql.Tx, workspace, owner int64) (*policy.Snapshot, error) {
	if _, err := roleGeneration(ctx, tx, workspace, owner); err != nil {
		return nil, err
	}
	instance, _, err := currentInstance(ctx, tx, workspace, owner)
	if err != nil && err != ErrNotFound {
		return nil, err
	}
	if instance.Launch.Policy != nil {
		recorded := *instance.Launch.Policy
		recorded.Entry = ""
		return &recorded, nil
	}
	current, err := workspaceRow(tx.QueryRowContext(ctx, "SELECT "+workspaceFields+" FROM workspaces WHERE id=? AND deleted_at IS NULL", workspace))
	if err != nil {
		return nil, err
	}
	if current.ID != selection.loaded.ID || current.Root != selection.loaded.Root || string(current.Config) != string(selection.loaded.Config) {
		return nil, fmt.Errorf("%w: workspace policy changed; retry task mutation", ErrConflict)
	}
	var rolePolicy string
	if err := tx.QueryRowContext(ctx, "SELECT policy_json FROM roles WHERE workspace_id=? AND id=? AND deleted_at IS NULL", workspace, owner).Scan(&rolePolicy); err != nil {
		return nil, notFound(err)
	}
	if rolePolicy != selection.rolePolicy {
		return nil, fmt.Errorf("%w: role policy changed; retry task mutation", ErrConflict)
	}
	return selection.fallback, nil
}
