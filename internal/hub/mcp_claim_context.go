package hub

import (
	"context"
	"database/sql"
	"encoding/json"

	"agent-teams/internal/store"
)

type claimTaskContext struct {
	ID              int64           `json:"id"`
	State           string          `json:"state"`
	ContractVersion int64           `json:"contract_version"`
	OwnerRoleID     int64           `json:"owner_role_id"`
	Pool            string          `json:"pool,omitempty"`
	ParentTaskID    int64           `json:"parent_task_id,omitempty"`
	AllowSubtasks   bool            `json:"allow_subtasks,omitempty"`
	Handoff         json.RawMessage `json:"handoff"`
}

type claimUpstreamDelivery struct {
	TaskID      int64  `json:"task_id"`
	State       string `json:"state"`
	DeliveryRef string `json:"delivery_ref"`
}

type claimDiscussion struct {
	ID          int64  `json:"id"`
	Topic       string `json:"topic"`
	State       string `json:"state"`
	Resolution  string `json:"resolution,omitempty"`
	ArtifactRef string `json:"artifact_ref,omitempty"`
}

type claimContext struct {
	OK                 bool                    `json:"ok"`
	Task               claimTaskContext        `json:"task"`
	UpstreamDeliveries []claimUpstreamDelivery `json:"upstream_deliveries,omitempty"`
	Discussion         *claimDiscussion        `json:"discussion,omitempty"`
}

func claimContextExcerpt(text string) string {
	runes := []rune(text)
	if len(runes) > 1000 {
		return string(runes[:999]) + "…"
	}
	return text
}

// The claim remains the existing write operation; its context is read together
// afterward so all enrichment fields describe a single database snapshot.
func (h *Hub) mcpClaimContext(ctx context.Context, workspace, id int64) (claimContext, error) {
	out := claimContext{OK: true}
	err := h.store.View(ctx, func(r store.Reader) error {
		task, err := readTask(r.QueryRowContext(ctx, "SELECT "+taskFields+" FROM tasks WHERE workspace_id=? AND id=?", workspace, id))
		if err != nil {
			return err
		}
		out.Task = claimTaskContext{ID: task.ID, State: task.State, ContractVersion: task.ContractVersion, OwnerRoleID: task.OwnerRoleID, Pool: task.Pool, ParentTaskID: task.ParentTaskID, AllowSubtasks: task.AllowSubtasks, Handoff: task.Handoff}
		rows, err := r.QueryContext(ctx, `SELECT t.id,t.state,t.delivery_ref FROM task_dependencies d
   JOIN tasks t ON t.id=d.prerequisite_id AND t.workspace_id=d.workspace_id
   WHERE d.workspace_id=? AND d.task_id=? AND coalesce(t.delivery_ref,'')<>'' ORDER BY d.prerequisite_id`, workspace, id)
		if err != nil {
			return err
		}
		out.UpstreamDeliveries, err = readRows(rows, func(row scanner) (claimUpstreamDelivery, error) {
			var d claimUpstreamDelivery
			err := row.Scan(&d.TaskID, &d.State, &d.DeliveryRef)
			d.DeliveryRef = claimContextExcerpt(d.DeliveryRef)
			return d, err
		})
		if err != nil {
			return err
		}
		var handoff struct {
			DiscussionID int64 `json:"discussion_id"`
		}
		if json.Unmarshal(task.Handoff, &handoff) != nil || handoff.DiscussionID <= 0 {
			return nil
		}
		var discussion claimDiscussion
		err = r.QueryRowContext(ctx, "SELECT id,topic,state,resolution,artifact_ref FROM discussions WHERE workspace_id=? AND id=?", workspace, handoff.DiscussionID).Scan(&discussion.ID, &discussion.Topic, &discussion.State, &discussion.Resolution, &discussion.ArtifactRef)
		if err == sql.ErrNoRows {
			return nil
		}
		if err != nil {
			return err
		}
		discussion.Resolution = claimContextExcerpt(discussion.Resolution)
		out.Discussion = &discussion
		return nil
	})
	return out, err
}
