package hub

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
)

// queueTaskReturned preserves the actual initiator before task auditing maps an
// operator to the owner. The notice and any linked receipt share the transition.
func queueTaskReturned(ctx context.Context, tx *sql.Tx, initiator Actor, task Task) error {
	var handoff struct {
		ReviewFeedback string `json:"review_feedback"`
	}
	_ = json.Unmarshal(task.Handoff, &handoff)
	reason := handoff.ReviewFeedback
	if reason == "" {
		reason = "任务已重新打开"
	}
	payload, err := json.Marshal(map[string]any{
		"type":             "task.returned",
		"subject":          fmt.Sprintf("任务 #%d 已退回（v%d）", task.ID, task.ContractVersion),
		"body":             fmt.Sprintf("任务 #%d 已重新打开为 v%d。原因：%s", task.ID, task.ContractVersion, reason),
		"contract_version": task.ContractVersion,
		"reason":           reason,
	})
	if err != nil {
		return err
	}
	canonicalPayload, err := canonicalJSON(payload)
	if err != nil {
		return err
	}
	source := "instance"
	if initiator.RoleID == 0 {
		source = "operator"
	}
	var messageID int64
	return sendMessage(ctx, tx, initiator, MessageSpec{
		RecipientRoleID: task.OwnerRoleID, TaskID: task.ID, Key: fmt.Sprintf("task-returned:%d:%d", task.ID, task.ContractVersion), Payload: payload,
	}, canonicalPayload, source, &messageID)
}
