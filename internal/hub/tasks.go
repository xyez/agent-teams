package hub

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"agent-teams/internal/policy"
)

type Task struct {
	Pool                  string `json:"pool,omitempty"`
	ParentTaskID          int64  `json:"parent_task_id,omitempty"`
	AllowSubtasks         bool   `json:"allow_subtasks,omitempty"`
	localParentReview     bool
	ID                    int64
	OwnerRoleID           int64
	State                 string
	BlockedBy             sql.NullInt64
	ContractVersion       int64
	Handoff               json.RawMessage
	ClaimGeneration       sql.NullInt64
	ClaimedAt             sql.NullString
	DeadlineAt            sql.NullString
	DeliveryRef           sql.NullString
	BlockReason           sql.NullString
	UpdatedAt             string
	CancellationRequested bool             `json:"cancellation_requested,omitempty"`
	Policy                *policy.Snapshot `json:"policy,omitempty"`
	ReviewerRoleID        int64            `json:"reviewer_role_id,omitempty"`
	ReviewVersion         int64            `json:"review_version,omitempty"`
}

type TaskSpec struct {
	reviewRole    *string
	OwnerRoleID   int64           `json:"owner_role_id"`
	Handoff       json.RawMessage `json:"handoff"`
	Prerequisites []int64         `json:"prerequisites"`
	Deadline      *time.Time      `json:"deadline"`
}

const taskFields = `id,owner_role_id,state,blocked_by,contract_version,handoff_json,claim_generation,claimed_at,
	deadline_at,delivery_ref,block_reason,updated_at,policy_snapshot_json,coalesce(reviewer_role_id,0),coalesce(review_version,0),coalesce(parent_task_id,0),allow_subtasks,pool`

func readTask(row interface{ Scan(...any) error }) (Task, error) {
	var task Task
	var payload, snapshot string
	err := row.Scan(&task.ID, &task.OwnerRoleID, &task.State, &task.BlockedBy, &task.ContractVersion,
		&payload, &task.ClaimGeneration, &task.ClaimedAt, &task.DeadlineAt, &task.DeliveryRef,
		&task.BlockReason, &task.UpdatedAt, &snapshot, &task.ReviewerRoleID, &task.ReviewVersion, &task.ParentTaskID, &task.AllowSubtasks, &task.Pool)
	task.Handoff = json.RawMessage(payload)
	if err == nil {
		err = json.Unmarshal([]byte(snapshot), &task.Policy)
	}
	return task, notFound(err)
}

func (h *Hub) Task(ctx context.Context, workspaceID, id int64) (Task, error) {
	return readTask(h.store.Reader().QueryRowContext(ctx,
		"SELECT "+taskFields+" FROM tasks WHERE workspace_id=? AND id=?", workspaceID, id))
}

func (h *Hub) CreateTask(ctx context.Context, workspaceID int64, spec TaskSpec) (int64, error) {
	return h.createTask(ctx, workspaceID, spec, nil)
}

func (h *Hub) CommanderCreateTask(ctx context.Context, actor Actor, spec TaskSpec) (int64, error) {
	return h.createTask(ctx, actor.WorkspaceID, spec, &actor)
}

func (h *Hub) createTask(ctx context.Context, workspaceID int64, spec TaskSpec, commander *Actor) (int64, error) {
	return h.createTaskTree(ctx, workspaceID, spec, commander, taskTreeOptions{}, nil)
}

func (h *Hub) createTaskTree(ctx context.Context, workspaceID int64, spec TaskSpec, commander *Actor, tree taskTreeOptions, subtask *subtaskRequest, ephemeral ...*ephemeralTaskSpec) (int64, error) {
	body, err := canonicalJSON(spec.Handoff)
	if err != nil {
		return 0, err
	}

	var deadline string
	if spec.Deadline != nil {
		deadline = timestamp(*spec.Deadline)
	}
	var selection taskPolicySelection
	var temporary *ephemeralTaskSpec
	if len(ephemeral) > 0 {
		temporary = ephemeral[0]
	}
	if temporary != nil {
		selection, err = h.prepareEphemeralPolicy(ctx, workspaceID, temporary)
	} else if tree.Pool == "" {
		selection, err = h.prepareTaskPolicy(ctx, workspaceID, spec.OwnerRoleID)
	}
	if err != nil {
		return 0, err
	}

	var id int64
	err = h.store.Write(ctx, func(tx *sql.Tx) error {
		if commander != nil {
			if err := commanderFence(ctx, tx, *commander); err != nil {
				return err
			}
		}
		if subtask != nil {
			if err := fence(ctx, tx, subtask.Actor); err != nil {
				return err
			}
		}
		if err := validateTaskTree(ctx, tx, workspaceID, tree, subtask); err != nil {
			return err
		}
		if temporary != nil {
			var err error
			spec.OwnerRoleID, err = createEphemeralRole(ctx, tx, workspaceID, temporary, selection.rolePolicy)
			if err != nil {
				return err
			}
		}
		var snapshot *policy.Snapshot
		if tree.Pool != "" {
			members, err := matchingPoolRoles(ctx, tx, workspaceID, tree.Pool)
			if err != nil {
				return err
			}
			if len(members) == 0 {
				return fmt.Errorf("%w: pool has no matching roles", ErrConflict)
			}
			spec.OwnerRoleID = members[0].ID
		} else {
			snapshot, err = selection.selectPolicy(ctx, tx, workspaceID, spec.OwnerRoleID)
			if err != nil {
				return err
			}
		}
		policyRef, err := json.Marshal(snapshot)
		if err != nil {
			return err
		}

		at := currentTime()
		if err := tx.QueryRowContext(ctx, `INSERT INTO tasks(workspace_id,owner_role_id,state,handoff_json,deadline_at,updated_at,policy_snapshot_json,parent_task_id,allow_subtasks,pool)
			VALUES(?,?,'open',?,NULLIF(?,''),?,?,NULLIF(?,0),?,?) RETURNING id`, workspaceID, spec.OwnerRoleID, body, deadline, at, string(policyRef), tree.ParentTaskID, tree.AllowSubtasks, tree.Pool).Scan(&id); err != nil {
			return err
		}
		for _, dep := range spec.Prerequisites {
			if _, err := tx.ExecContext(ctx, `INSERT INTO task_dependencies(workspace_id,task_id,prerequisite_id)
				VALUES(?,?,?) ON CONFLICT DO NOTHING`, workspaceID, id, dep); err != nil {
				return err
			}
		}
		actor := Actor{WorkspaceID: workspaceID, RoleID: spec.OwnerRoleID}
		if err := taskContractEvent(ctx, tx, actor, "task.created", id, 1, spec.reviewRole, at,
			map[string]any{"contract_version": 1, "handoff": json.RawMessage(body), "policy": snapshot}); err != nil {
			return err
		}
		if len(spec.Prerequisites) > 0 {
			if err := updateDependencies(ctx, tx, actor, id, 1, at, false); err != nil {
				return err
			}
		}
		if tree.Pool != "" {
			return queuePoolTaskOpen(ctx, tx, workspaceID, id)
		}
		if commander != nil {
			return queueTaskAssignment(ctx, tx, *commander, id, spec)
		}
		if subtask != nil {
			return queueTaskAssignment(ctx, tx, subtask.Actor, id, spec)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return id, nil
}

// Claim uses an in-transaction generation fence and a conditional update. A
// second worker (even for the same role generation) cannot claim the same version.
func (h *Hub) Claim(ctx context.Context, actor Actor, id, version int64) error {
	var pool string
	observed := h.store.Reader().QueryRowContext(ctx, "SELECT pool FROM tasks WHERE workspace_id=? AND id=?", actor.WorkspaceID, id).Scan(&pool)
	if observed != nil && observed != sql.ErrNoRows {
		return observed
	}
	var selection taskPolicySelection
	if pool != "" {
		var err error
		selection, err = h.prepareTaskPolicy(ctx, actor.WorkspaceID, actor.RoleID)
		if err != nil {
			return err
		}
	}
	return h.store.Write(ctx, func(tx *sql.Tx) error {
		if err := fence(ctx, tx, actor); err != nil {
			return err
		}
		at := currentTime()
		query := `UPDATE tasks SET state='claimed',claim_generation=?,claimed_at=?,updated_at=? WHERE workspace_id=? AND id=? AND owner_role_id=? AND contract_version=? AND state='open'`
		params := []any{actor.Generation, at, at, actor.WorkspaceID, id, actor.RoleID, version}
		if pool != "" {
			var raw string
			if err := tx.QueryRowContext(ctx, "SELECT policy_json FROM roles WHERE workspace_id=? AND id=?", actor.WorkspaceID, actor.RoleID).Scan(&raw); err != nil {
				return err
			}
			var role policy.Role
			if err := json.Unmarshal([]byte(raw), &role); err != nil {
				return err
			}
			if !slices.Contains(role.Pools, pool) {
				return fmt.Errorf("%w: pool membership required", ErrConflict)
			}
			snapshot, err := selection.selectPolicy(ctx, tx, actor.WorkspaceID, actor.RoleID)
			if err != nil {
				return err
			}
			encoded, err := json.Marshal(snapshot)
			if err != nil {
				return err
			}
			query = `UPDATE tasks SET state='claimed',owner_role_id=?,claim_generation=?,claimed_at=?,updated_at=?,policy_snapshot_json=? WHERE workspace_id=? AND id=? AND contract_version=? AND state='open' AND claim_generation IS NULL AND pool=?`
			params = []any{actor.RoleID, actor.Generation, at, at, string(encoded), actor.WorkspaceID, id, version, pool}
		}
		result, err := tx.ExecContext(ctx, query, params...)
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if count != 1 {
			return fmt.Errorf("%w: task is not open for this role and version", ErrConflict)
		}
		return event(ctx, tx, actor, "instance", "task.claimed", id, "", at,
			map[string]int64{"contract_version": version})
	})
}

type taskMutation func(*Task) error

func (h *Hub) taskTransition(ctx context.Context, actor Actor, id, version, messageID int64, kind string, change taskMutation) error {
	return h.store.Write(ctx, func(tx *sql.Tx) error {
		task, err := transitionTaskFor(ctx, tx, actor, id, version, kind)
		if err != nil {
			return err
		}
		if err := change(&task); err != nil {
			return err
		}
		at := currentTime()
		if kind == "task.delivered" {
			var unfinished bool
			if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM tasks WHERE workspace_id=? AND parent_task_id=? AND state NOT IN ('closed','cancelled'))", actor.WorkspaceID, id).Scan(&unfinished); err != nil {
				return err
			}
			if unfinished {
				return fmt.Errorf("%w: parent task has unfinished subtasks", ErrConflict)
			}
			if err := assignReview(ctx, tx, actor, &task, at); err != nil {
				return err
			}
			if err := queueSubtaskDelivery(ctx, tx, actor, task); err != nil {
				return err
			}
		}
		if err := saveTask(ctx, tx, task, at); err != nil {
			return err
		}
		if messageID != 0 {
			if err := actMessage(ctx, tx, actor, messageID, id); err != nil {
				return err
			}
		}
		if kind == "task.reopened" && task.Pool == "" {
			if err := queueTaskReturned(ctx, tx, actor, task); err != nil {
				return err
			}
		}
		source := "instance"
		if actor.RoleID == 0 {
			actor.RoleID = task.OwnerRoleID
			source = "operator"
		}
		data := map[string]any{"contract_version": task.ContractVersion, "state": task.State}
		switch kind {
		case "task.closed":
			data["owner_role_id"] = task.OwnerRoleID
			var handoff struct {
				Title string `json:"title"`
			}
			if json.Unmarshal(task.Handoff, &handoff) == nil {
				if title := strings.Join(strings.Fields(handoff.Title), " "); title != "" {
					data["title"] = taskClosedExcerpt(title, 100)
				}
			}
			if task.DeliveryRef.String != "" {
				data["delivery_ref"] = taskClosedExcerpt(task.DeliveryRef.String, 600)
			}
		case "task.delivered":
			data["delivery_ref"] = task.DeliveryRef.String
			if task.ReviewerRoleID != 0 {
				data["reviewer_role_id"] = task.ReviewerRoleID
			}
		case "task.blocked":
			data["reason"] = task.BlockReason.String
		case "task.reopened":
			data["handoff"] = task.Handoff
		}
		if err := event(ctx, tx, actor, source, kind, id, "", at, data); err != nil {
			return err
		}
		switch kind {
		case "task.delivered", "task.closed":
			return updateDependents(ctx, tx, actor.WorkspaceID, id, at, false)
		case "task.reopened":
			if err := updateDependencies(ctx, tx, actor, id, task.ContractVersion, at, true); err != nil {
				return err
			}
			if err := updateDependents(ctx, tx, actor.WorkspaceID, id, at, true); err != nil {
				return err
			}
			if task.Pool != "" {
				return queuePoolTaskOpen(ctx, tx, actor.WorkspaceID, id)
			}
			return nil
		default:
			return nil
		}
	})
}

func taskClosedExcerpt(text string, limit int) string {
	runes := []rune(text)
	if len(runes) > limit {
		return string(runes[:limit-1]) + "…"
	}
	return text
}

func transitionTask(ctx context.Context, tx *sql.Tx, actor Actor, id, version int64) (Task, error) {
	return transitionTaskFor(ctx, tx, actor, id, version, "")
}

func transitionTaskFor(ctx context.Context, tx *sql.Tx, actor Actor, id, version int64, kind string) (Task, error) {
	if actor.RoleID != 0 {
		if err := fence(ctx, tx, actor); err != nil {
			return Task{}, err
		}
	}
	t, err := readTask(tx.QueryRowContext(ctx, "SELECT "+taskFields+" FROM tasks WHERE workspace_id=? AND id=?",
		actor.WorkspaceID, id))
	if err != nil {
		return Task{}, err
	}
	if version != t.ContractVersion {
		return Task{}, fmt.Errorf("%w: task contract version changed", ErrConflict)
	}
	if t.State == "delivered" && t.ReviewVersion == version && t.ReviewerRoleID != 0 &&
		(kind == "task.closed" || kind == "task.reopened") {
		if actor.RoleID != t.ReviewerRoleID {
			return Task{}, fmt.Errorf("%w: task requires its assigned reviewer", ErrConflict)
		}
		return t, nil
	}
	if actor.RoleID != 0 && t.ParentTaskID != 0 && t.State == "delivered" && (kind == "task.closed" || kind == "task.reopened") && (t.ReviewerRoleID == 0 || t.ReviewerRoleID == actor.RoleID) {
		allowed, err := parentReviewAllowed(ctx, tx, actor, t.ParentTaskID)
		if err != nil {
			return Task{}, err
		}
		if allowed {
			t.localParentReview = true
			return t, nil
		}
	}
	if actor.RoleID != 0 && actor.RoleID != t.OwnerRoleID {
		commanderControl := kind == "task.closed" && t.State == "delivered" && t.ReviewerRoleID == 0 ||
			kind == "task.unblocked" && t.State == "blocked" && t.ClaimGeneration.Valid
		if commanderControl {
			var raw string
			if err := tx.QueryRowContext(ctx, "SELECT policy_json FROM roles WHERE workspace_id=? AND id=?", actor.WorkspaceID, actor.RoleID).Scan(&raw); err != nil {
				return Task{}, err
			}
			var rule policy.Role
			if err := json.Unmarshal([]byte(raw), &rule); err != nil {
				return Task{}, err
			}
			if rule.Commander {
				return t, nil
			}
		}
		return Task{}, fmt.Errorf("%w: task owner or contract version changed", ErrConflict)
	}
	return t, nil
}

func saveTask(ctx context.Context, tx *sql.Tx, t Task, at string) error {
	_, err := tx.ExecContext(ctx, `UPDATE tasks SET state=?,blocked_by=?,contract_version=?,handoff_json=?,
	claim_generation=?,claimed_at=?,delivery_ref=?,block_reason=?,updated_at=?, reviewer_role_id=NULLIF(?,0),review_version=NULLIF(?,0) WHERE id=?`,
		t.State, t.BlockedBy, t.ContractVersion, string(t.Handoff), t.ClaimGeneration,
		t.ClaimedAt, t.DeliveryRef, t.BlockReason, at, t.ReviewerRoleID, t.ReviewVersion, t.ID)
	return err
}

func transitionFrom(t *Task, expected, next string) error {
	if t.State != expected {
		return fmt.Errorf("%w: cannot transition task from %s to %s", ErrConflict, t.State, next)
	}
	t.State = next
	return nil
}

func (h *Hub) Block(ctx context.Context, actor Actor, id, version int64, evidence string) error {
	return h.BlockWithMessage(ctx, actor, id, version, 0, evidence)
}

func (h *Hub) BlockWithMessage(ctx context.Context, actor Actor, id, version, messageID int64, evidence string) error {
	if actor.RoleID == 0 || evidence == "" {
		return fmt.Errorf("%w: blocking role and evidence required", ErrInvalid)
	}
	return h.taskTransition(ctx, actor, id, version, messageID, "task.blocked", func(t *Task) error {
		t.BlockReason = sql.NullString{String: evidence, Valid: true}
		return transitionFrom(t, "claimed", "blocked")
	})
}

func (h *Hub) Unblock(ctx context.Context, actor Actor, id, version int64) error {
	return h.taskTransition(ctx, actor, id, version, 0, "task.unblocked", func(t *Task) error {
		if !t.ClaimGeneration.Valid {
			return fmt.Errorf("%w: dependencies release this task", ErrConflict)
		}
		t.BlockReason = sql.NullString{}
		return transitionFrom(t, "blocked", "claimed")
	})
}

// Deliver can continue a previous generation's claim after Activate. The
// claim generation remains historical; the writer must be the current generation.
func (h *Hub) Deliver(ctx context.Context, actor Actor, id, version int64, evidence string) error {
	return h.DeliverWithMessage(ctx, actor, id, version, 0, evidence)
}

func (h *Hub) DeliverWithMessage(ctx context.Context, actor Actor, id, version, messageID int64, evidence string) error {
	if actor.RoleID == 0 || evidence == "" {
		return fmt.Errorf("%w: delivery role and evidence required", ErrInvalid)
	}
	return h.taskTransition(ctx, actor, id, version, messageID, "task.delivered", func(t *Task) error {
		t.DeliveryRef = sql.NullString{String: evidence, Valid: true}
		return transitionFrom(t, "claimed", "delivered")
	})
}

func (h *Hub) CloseTask(ctx context.Context, workspaceID, id, version int64) error {
	return h.CloseWithMessage(ctx, Actor{WorkspaceID: workspaceID}, id, version, 0)
}

func (h *Hub) CloseWithMessage(ctx context.Context, actor Actor, id, version, messageID int64) error {
	if messageID != 0 && actor.RoleID == 0 {
		return fmt.Errorf("%w: message requires a role", ErrInvalid)
	}
	return h.taskTransition(ctx, actor, id, version, messageID, "task.closed", func(t *Task) error {
		return transitionFrom(t, "delivered", "closed")
	})
}

func (h *Hub) Reopen(ctx context.Context, workspaceID, id, version int64, handoff json.RawMessage) error {
	return h.reopenTask(ctx, Actor{WorkspaceID: workspaceID}, id, version, 0, handoff, "")
}

func (h *Hub) ReturnTask(ctx context.Context, actor Actor, id, version, messageID int64, evidence string) error {
	if actor.RoleID == 0 || evidence == "" {
		return fmt.Errorf("%w: reviewer and return evidence required", ErrInvalid)
	}
	return h.reopenTask(ctx, actor, id, version, messageID, nil, evidence)
}

func (h *Hub) reopenTask(ctx context.Context, actor Actor, id, version, messageID int64, handoff json.RawMessage, evidence string) error {
	payload, err := canonicalJSON(handoff)
	if err != nil {
		return err
	}
	return h.taskTransition(ctx, actor, id, version, messageID, "task.reopened", func(t *Task) error {
		if evidence != "" {
			if !t.localParentReview && (t.ReviewerRoleID != actor.RoleID || t.ReviewVersion != version) {
				return fmt.Errorf("%w: task is not assigned to this reviewer", ErrConflict)
			}
			var data map[string]json.RawMessage
			if json.Unmarshal(t.Handoff, &data) != nil || data == nil {
				data = map[string]json.RawMessage{"prior_handoff": t.Handoff}
			}
			data["review_feedback"], _ = json.Marshal(evidence)
			t.Handoff, _ = json.Marshal(data)
		} else {
			t.Handoff = json.RawMessage(payload)
		}
		t.ContractVersion++
		t.ClaimGeneration, t.ClaimedAt, t.DeliveryRef = sql.NullInt64{}, sql.NullString{}, sql.NullString{}
		t.ReviewerRoleID, t.ReviewVersion = 0, 0
		return transitionFrom(t, "delivered", "open")
	})
}

// Only commander-supplied overrides enter the indexed contract event. Free-form
// handoff data is never authority, and a new version cannot reuse an old waiver.
func taskReviewKey(id, version int64) string {
	return fmt.Sprintf("task:%d:review-rule:%d", id, version)
}

func taskContractEvent(ctx context.Context, tx *sql.Tx, owner Actor, kind string, id, version int64, review *string, at string, data map[string]any) error {
	key := ""
	if review != nil {
		var valid bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
			SELECT 1 FROM roles o WHERE o.workspace_id=? AND o.id=? AND o.deleted_at IS NULL
			AND coalesce(json_extract(o.policy_json,'$.ephemeral'),0)=0
			AND (?='none' OR EXISTS(SELECT 1 FROM roles r WHERE r.workspace_id=o.workspace_id
				AND r.name=? AND r.id<>o.id AND r.deleted_at IS NULL)))`,
			owner.WorkspaceID, owner.RoleID, *review, *review).Scan(&valid); err != nil {
			return err
		}
		if !valid {
			return fmt.Errorf("%w: review_role requires a non-ephemeral owner and must be none or a different workspace role", ErrInvalid)
		}
		data["review_role"] = *review
		key = taskReviewKey(id, version)
	}
	return event(ctx, tx, owner, "operator", kind, id, key, at, data)
}

func assignReview(ctx context.Context, tx *sql.Tx, actor Actor, t *Task, at string) error {
	var raw, override string
	if err := tx.QueryRowContext(ctx, `SELECT r.policy_json,coalesce(json_extract(e.data_json,'$.review_role'),'')
 FROM roles r LEFT JOIN events e ON e.workspace_id=r.workspace_id AND e.dedupe_key=?
 WHERE r.workspace_id=? AND r.id=?`, taskReviewKey(t.ID, t.ContractVersion), actor.WorkspaceID, actor.RoleID).Scan(&raw, &override); err != nil {
		return err
	}
	if override == "none" {
		return nil
	}
	var rule policy.Role
	if override != "" {
		rule.ReviewRole = override
	} else if err := json.Unmarshal([]byte(raw), &rule); err != nil {
		return err
	}
	if rule.ReviewRole == "" {
		return nil
	}
	var reviewer int64
	if err := tx.QueryRowContext(ctx, "SELECT id FROM roles WHERE workspace_id=? AND name=? AND deleted_at IS NULL", actor.WorkspaceID, rule.ReviewRole).Scan(&reviewer); err != nil {
		if err == sql.ErrNoRows {
			return fmt.Errorf("%w: configured reviewer %q is not registered", ErrConflict, rule.ReviewRole)
		}
		return err
	}
	if reviewer == actor.RoleID {
		return fmt.Errorf("%w: review must be assigned to a different role", ErrConflict)
	}
	t.ReviewerRoleID, t.ReviewVersion = reviewer, t.ContractVersion
	body, err := json.Marshal(map[string]any{"type": "task.review_requested", "task_id": t.ID, "contract_version": t.ContractVersion,
		"delivery_ref": t.DeliveryRef.String, "policy": t.Policy})
	if err != nil {
		return err
	}
	var messageID int64
	if err := tx.QueryRowContext(ctx, `INSERT INTO messages(workspace_id,sender_role_id,recipient_role_id,task_id,payload_json,state,idempotency_key)
		VALUES(?,?,?,?,?,'queued',?) RETURNING id`, actor.WorkspaceID, actor.RoleID, reviewer, t.ID, string(body),
		fmt.Sprintf("task:%d:review:%d", t.ID, t.ContractVersion)).Scan(&messageID); err != nil {
		return err
	}
	return event(ctx, tx, actor, "instance", "message.queued", messageID, "", at, map[string]int64{"recipient_role_id": reviewer})
}

func cancellationKey(id, version int64) string {
	return fmt.Sprintf("task:%d:cancel:%d", id, version)
}

// RequestCancellation records an intent for the adapter or operator to act on.
// The task remains active until a separate command supplies stop evidence.
func (h *Hub) RequestCancellation(ctx context.Context, workspaceID, id, version int64) error {
	return h.store.Write(ctx, func(tx *sql.Tx) error {
		task, err := transitionTask(ctx, tx, Actor{WorkspaceID: workspaceID}, id, version)
		if err != nil {
			return err
		}
		return requestCancellation(ctx, tx, workspaceID, task)
	})
}

func requestCancellation(ctx context.Context, tx *sql.Tx, workspace int64, task Task) error {
	if !task.ClaimGeneration.Valid || (task.State != "claimed" && task.State != "blocked") {
		return fmt.Errorf("%w: expected a claimed task", ErrConflict)
	}
	found, err := hasCancellationRequest(ctx, tx, workspace, task.ID, task.ContractVersion)
	if err != nil || found {
		return err
	}
	return event(ctx, tx, Actor{WorkspaceID: workspace, RoleID: task.OwnerRoleID}, "operator", "task.cancellation_requested", task.ID, cancellationKey(task.ID, task.ContractVersion),
		currentTime(), map[string]int64{"contract_version": task.ContractVersion})
}

func (h *Hub) Cancel(ctx context.Context, workspaceID, id, version int64, stopEvidence string) error {
	return h.store.Write(ctx, func(tx *sql.Tx) error {
		task, err := transitionTask(ctx, tx, Actor{WorkspaceID: workspaceID}, id, version)
		if err != nil {
			return err
		}
		return cancelTask(ctx, tx, workspaceID, task, stopEvidence)
	})
}

func cancelTask(ctx context.Context, tx *sql.Tx, workspace int64, task Task, stopEvidence string) error {
	if task.State != "open" && task.State != "claimed" && task.State != "blocked" {
		return fmt.Errorf("%w: cannot cancel a %s task", ErrConflict, task.State)
	}
	if task.ClaimGeneration.Valid {
		found, err := hasCancellationRequest(ctx, tx, workspace, task.ID, task.ContractVersion)
		if err != nil {
			return err
		}
		if !found || stopEvidence == "" {
			return fmt.Errorf("%w: cancellation request and stop evidence required", ErrConflict)
		}
	}
	at := currentTime()
	task.State, task.BlockedBy, task.BlockReason = "cancelled", sql.NullInt64{}, sql.NullString{}
	if err := saveTask(ctx, tx, task, at); err != nil {
		return err
	}
	return event(ctx, tx, Actor{WorkspaceID: workspace, RoleID: task.OwnerRoleID}, "operator", "task.cancelled", task.ID, "", at,
		map[string]any{"contract_version": task.ContractVersion, "stop_evidence": stopEvidence})
}

func hasCancellationRequest(ctx context.Context, tx storeReader, workspaceID, id, version int64) (bool, error) {
	var exists bool
	err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM events WHERE workspace_id=? AND dedupe_key=?)",
		workspaceID, cancellationKey(id, version)).Scan(&exists)
	return exists, err
}

func updateDependencies(ctx context.Context, tx *sql.Tx, actor Actor, id, version int64, at string, reopened bool) error {
	var blockedBy sql.NullInt64
	var dependencies int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*),MIN(CASE WHEN (p.state NOT IN ('delivered','closed') OR (p.state='delivered' AND p.reviewer_role_id IS NOT NULL)) THEN p.id END)
	FROM task_dependencies d JOIN tasks p ON p.id=d.prerequisite_id WHERE d.task_id=?`, id).
		Scan(&dependencies, &blockedBy); err != nil || dependencies == 0 {
		return err
	}
	state := "open"
	if blockedBy.Valid {
		state = "blocked"
	}
	if _, err := tx.ExecContext(ctx, "UPDATE tasks SET state=?,blocked_by=?,updated_at=? WHERE id=?", state, blockedBy, at, id); err != nil {
		return err
	}
	if blockedBy.Valid {
		if reopened {
			return event(ctx, tx, actor, "hub", "task.dependencies_waiting", id, "", at,
				map[string]int64{"contract_version": version, "blocked_by": blockedBy.Int64})
		}
		return nil
	}
	key := fmt.Sprintf("task:%d:dependencies:%d", id, version)
	var notified bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM events WHERE workspace_id=? AND dedupe_key=?)",
		actor.WorkspaceID, key).Scan(&notified); err != nil || notified {
		return err
	}
	if err := event(ctx, tx, actor, "hub", "task.dependencies_satisfied", id, key, at,
		map[string]any{"contract_version": version, "notify_commander": true}); err != nil {
		return err
	}
	var owner int64
	var pool string
	if err := tx.QueryRowContext(ctx, "SELECT owner_role_id,pool FROM tasks WHERE workspace_id=? AND id=?", actor.WorkspaceID, id).Scan(&owner, &pool); err != nil {
		return err
	}
	if pool != "" {
		return queuePoolTaskOpen(ctx, tx, actor.WorkspaceID, id)
	}
	payload, err := json.Marshal(map[string]any{
		"type": "task.dependencies_satisfied", "contract_version": version,
		"subject": fmt.Sprintf("任务 #%d 依赖已满足", id),
		"body":    fmt.Sprintf("任务 #%d（v%d）依赖已满足，可以领取执行。", id, version),
	})
	if err != nil {
		return err
	}
	canonical, err := canonicalJSON(payload)
	if err != nil {
		return err
	}
	var messageID int64
	return sendMessage(ctx, tx, Actor{WorkspaceID: actor.WorkspaceID}, MessageSpec{
		RecipientRoleID: owner, TaskID: id, Key: fmt.Sprintf("task-dependencies-satisfied:%d:%d", id, version), Payload: payload,
	}, canonical, "hub", &messageID)
}

func updateDependents(ctx context.Context, tx *sql.Tx, workspaceID, prerequisite int64, at string, reopened bool) error {
	rows, err := tx.QueryContext(ctx, `SELECT t.id,t.owner_role_id,t.contract_version FROM tasks t
	JOIN task_dependencies d ON d.task_id=t.id WHERE d.prerequisite_id=?
	AND ((? AND t.state='open') OR (NOT ? AND t.state='blocked' AND t.blocked_by IS NOT NULL))
	ORDER BY t.id`, prerequisite, reopened, reopened)
	if err != nil {
		return err
	}
	defer rows.Close()
	type dependent struct{ id, role, version int64 }
	var dependents []dependent
	for rows.Next() {
		var item dependent
		if err := rows.Scan(&item.id, &item.role, &item.version); err != nil {
			return err
		}
		dependents = append(dependents, item)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, item := range dependents {
		if err := updateDependencies(ctx, tx, Actor{WorkspaceID: workspaceID, RoleID: item.role}, item.id, item.version, at, reopened); err != nil {
			return err
		}
	}
	return nil
}
