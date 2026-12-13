package hub

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
)

type TaskAmendment struct {
	reviewRole  *string
	Handoff     json.RawMessage `json:"handoff,omitempty"`
	OwnerRoleID *int64          `json:"owner_role_id,omitempty"`
}

// Amend is an operator revision, not a worker mutation. Version fencing makes
// the previous contract unusable even when an already claimed task is reassigned.
func (h *Hub) Amend(ctx context.Context, workspace, id, version int64, spec TaskAmendment) error {
	return h.amend(ctx, workspace, id, version, spec, nil)
}

func (h *Hub) CommanderAmend(ctx context.Context, actor Actor, id, version int64, spec TaskAmendment) error {
	return h.amend(ctx, actor.WorkspaceID, id, version, spec, &actor)
}

func (h *Hub) amend(ctx context.Context, workspace, id, version int64, spec TaskAmendment, commander *Actor) error {
	if len(spec.Handoff) == 0 && spec.OwnerRoleID == nil && spec.reviewRole == nil {
		return fmt.Errorf("%w: an amendment is required", ErrInvalid)
	}
	if spec.OwnerRoleID != nil && *spec.OwnerRoleID < 1 {
		return fmt.Errorf("%w: owner_role_id must be positive", ErrInvalid)
	}
	var handoff string
	if len(spec.Handoff) > 0 {
		var err error
		handoff, err = canonicalJSON(spec.Handoff)
		if err != nil {
			return err
		}
	}
	var selection taskPolicySelection
	if spec.OwnerRoleID != nil {
		task, err := h.Task(ctx, workspace, id)
		if err != nil {
			return err
		}
		if *spec.OwnerRoleID != task.OwnerRoleID {
			selection, err = h.prepareTaskPolicy(ctx, workspace, *spec.OwnerRoleID)
			if err != nil {
				return err
			}
		}
	}
	return h.store.Write(ctx, func(tx *sql.Tx) error {
		if commander != nil {
			if err := commanderFence(ctx, tx, *commander); err != nil {
				return err
			}
		}
		task, err := transitionTaskFor(ctx, tx, Actor{WorkspaceID: workspace}, id, version, "task.amended")
		if err != nil {
			return err
		}
		if task.State == "closed" || task.State == "cancelled" {
			return fmt.Errorf("%w: cannot amend a %s task", ErrConflict, task.State)
		}
		if spec.reviewRole != nil && task.Pool != "" {
			return fmt.Errorf("%w: review_role requires a dedicated owner", ErrInvalid)
		}
		oldOwner, oldState := task.OwnerRoleID, task.State
		reassigned := spec.OwnerRoleID != nil && *spec.OwnerRoleID != oldOwner
		carryCancellation := false
		if !reassigned && task.ClaimGeneration.Valid && (oldState == "claimed" || oldState == "blocked") {
			carryCancellation, err = hasCancellationRequest(ctx, tx, workspace, id, version)
			if err != nil {
				return err
			}
		}
		if reassigned {
			task.Policy, err = selection.selectPolicy(ctx, tx, workspace, *spec.OwnerRoleID)
			if err != nil {
				return err
			}
			task.OwnerRoleID = *spec.OwnerRoleID
		}
		if len(spec.Handoff) > 0 {
			task.Handoff = json.RawMessage(handoff)
		}
		task.ContractVersion++
		resetClaim := reassigned || oldState == "delivered"
		if resetClaim {
			task.State = "open"
			task.ClaimGeneration, task.ClaimedAt, task.DeliveryRef = sql.NullInt64{}, sql.NullString{}, sql.NullString{}
			task.BlockedBy, task.BlockReason = sql.NullInt64{}, sql.NullString{}
			task.ReviewerRoleID, task.ReviewVersion = 0, 0
		}
		at := currentTime()
		// Clear the old claim before changing its composite owner/generation FK.
		if err := saveTask(ctx, tx, task, at); err != nil {
			return err
		}
		if reassigned {
			snapshot, err := json.Marshal(task.Policy)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "UPDATE tasks SET owner_role_id=?,policy_snapshot_json=? WHERE workspace_id=? AND id=?", task.OwnerRoleID, string(snapshot), workspace, id); err != nil {
				return err
			}
		}
		actor := Actor{WorkspaceID: workspace, RoleID: task.OwnerRoleID}
		if resetClaim || !task.ClaimGeneration.Valid {
			if err := updateDependencies(ctx, tx, actor, id, task.ContractVersion, at, true); err != nil {
				return err
			}
			if err := tx.QueryRowContext(ctx, "SELECT state,blocked_by FROM tasks WHERE workspace_id=? AND id=?", workspace, id).Scan(&task.State, &task.BlockedBy); err != nil {
				return err
			}
		}
		if oldState == "delivered" {
			if err := updateDependents(ctx, tx, workspace, id, at, true); err != nil {
				return err
			}
		}
		task.CancellationRequested = carryCancellation
		data := map[string]any{"previous_contract_version": version, "contract_version": task.ContractVersion, "previous_owner_role_id": oldOwner, "owner_role_id": task.OwnerRoleID, "state": task.State, "handoff": task.Handoff, "policy": task.Policy, "delivery_invalidated": oldState == "delivered", "cancellation_requested": task.CancellationRequested}
		if err := taskContractEvent(ctx, tx, actor, "task.amended", id, task.ContractVersion, spec.reviewRole, at, data); err != nil {
			return err
		}
		if carryCancellation {
			if err := event(ctx, tx, actor, "operator", "task.cancellation_requested", id, cancellationKey(id, task.ContractVersion), at, map[string]int64{"contract_version": task.ContractVersion}); err != nil {
				return err
			}
		}
		if task.Pool != "" && task.State == "open" && !task.ClaimGeneration.Valid {
			return queuePoolTaskOpen(ctx, tx, workspace, id)
		}
		recipients := []int64{task.OwnerRoleID}
		if reassigned {
			recipients = append(recipients, oldOwner)
		}
		for _, recipient := range recipients {
			if err := queueAmendment(ctx, tx, workspace, task, oldOwner, version, oldState, recipient, at); err != nil {
				return err
			}
		}
		return nil
	})
}

func queueAmendment(ctx context.Context, tx *sql.Tx, workspace int64, task Task, oldOwner, oldVersion int64, oldState string, recipient int64, at string) error {
	body := fmt.Sprintf("任务 #%d 已修订为 v%d；旧合同 v%d 已失效，请按新合同处理。", task.ID, task.ContractVersion, oldVersion)
	if recipient != task.OwnerRoleID {
		body += fmt.Sprintf("本任务已改派给角色 #%d，请停止按旧合同继续处理。", task.OwnerRoleID)
	}
	if oldState == "delivered" {
		body += "旧交付及其复核已失效。"
	}
	if task.CancellationRequested {
		body += "原停止请求仍有效，请先停止并核对。"
	}
	payload, err := json.Marshal(map[string]any{"type": "task.amended", "task_id": task.ID, "contract_version": task.ContractVersion, "previous_contract_version": oldVersion, "owner_role_id": task.OwnerRoleID, "previous_owner_role_id": oldOwner, "state": task.State, "handoff": task.Handoff, "policy": task.Policy, "delivery_invalidated": oldState == "delivered", "cancellation_requested": task.CancellationRequested, "subject": fmt.Sprintf("任务 #%d 已修订", task.ID), "body": body})
	if err != nil {
		return err
	}
	var message int64
	if err := tx.QueryRowContext(ctx, `INSERT INTO messages(workspace_id,recipient_role_id,task_id,payload_json,state,idempotency_key)
 VALUES(?,?,?,?,'queued',?) RETURNING id`, workspace, recipient, task.ID, string(payload), fmt.Sprintf("task:%d:amended:%d:%d", task.ID, task.ContractVersion, recipient)).Scan(&message); err != nil {
		return err
	}
	return event(ctx, tx, Actor{WorkspaceID: workspace, RoleID: recipient}, "operator", "message.queued", message, "", at, map[string]int64{"recipient_role_id": recipient})
}
