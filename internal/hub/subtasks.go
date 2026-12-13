package hub

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
)

type taskTreeOptions struct {
	Pool          string
	ParentTaskID  int64
	AllowSubtasks bool
}
type subtaskRequest struct {
	Actor   Actor
	Version int64
}

// The Hub is the sole writer; the same transaction enforces workspace scope
// around the incremental parent FK and the two-level task boundary.
func validateTaskTree(ctx context.Context, tx *sql.Tx, workspace int64, tree taskTreeOptions, request *subtaskRequest) error {
	if tree.ParentTaskID == 0 {
		return nil
	}
	parent, err := readTask(tx.QueryRowContext(ctx, "SELECT "+taskFields+" FROM tasks WHERE workspace_id=? AND id=?", workspace, tree.ParentTaskID))
	if err != nil {
		return err
	}
	if parent.ParentTaskID != 0 || tree.AllowSubtasks {
		return fmt.Errorf("%w: subtasks cannot create another task level", ErrConflict)
	}
	if parent.State == "closed" || parent.State == "cancelled" {
		return fmt.Errorf("%w: parent task has ended", ErrConflict)
	}
	if request != nil && (parent.State != "claimed" || !parent.AllowSubtasks || parent.OwnerRoleID != request.Actor.RoleID || parent.ContractVersion != request.Version) {
		return fmt.Errorf("%w: current parent owner delegation required", ErrConflict)
	}
	return nil
}
func parentReviewAllowed(ctx context.Context, tx *sql.Tx, actor Actor, parent int64) (bool, error) {
	var allowed bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tasks WHERE workspace_id=? AND id=? AND state='claimed' AND owner_role_id=? AND allow_subtasks=1)`, actor.WorkspaceID, parent, actor.RoleID).Scan(&allowed)
	return allowed, err
}

// Local acceptance is a separate channel, not an assigned-reviewer override.
func queueSubtaskDelivery(ctx context.Context, tx *sql.Tx, actor Actor, task Task) error {
	if task.ParentTaskID == 0 || task.ReviewerRoleID != 0 {
		return nil
	}
	var parentOwner int64
	err := tx.QueryRowContext(ctx, `SELECT owner_role_id FROM tasks WHERE workspace_id=? AND id=? AND state='claimed' AND allow_subtasks=1 AND owner_role_id<>?`, actor.WorkspaceID, task.ParentTaskID, task.OwnerRoleID).Scan(&parentOwner)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	raw, err := json.Marshal(map[string]any{"type": "task.review_requested", "task_id": task.ID, "parent_task_id": task.ParentTaskID, "contract_version": task.ContractVersion, "delivery_ref": task.DeliveryRef.String, "policy": task.Policy})
	if err != nil {
		return err
	}
	canonical, err := canonicalJSON(raw)
	if err != nil {
		return err
	}
	var message int64
	return sendMessage(ctx, tx, actor, MessageSpec{RecipientRoleID: parentOwner, TaskID: task.ID, Payload: raw, Key: fmt.Sprintf("subtask-delivered:%d:%d", task.ID, task.ContractVersion)}, canonical, "instance", &message)
}
