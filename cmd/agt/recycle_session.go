package main

import (
	"context"
	"fmt"
	"net/http"
	"strconv"

	"agent-teams/internal/hub"
)

func selectLifecycleRole(roles []hub.Role, selector string) (hub.Role, bool) {
	id, err := strconv.ParseInt(selector, 10, 64)
	numeric := err == nil && id > 0
	for _, role := range roles {
		if numeric && role.ID == id || !numeric && role.Name == selector {
			return role, true
		}
	}
	return hub.Role{}, false
}

// notifyRecycleSession runs only after the new generation and pane promotion
// have committed. It is an operator reference note, not an executable task.
func (a *app) notifyRecycleSession(ctx context.Context, workspace, role int64, previous currentInstance, generation int64) error {
	if previous.CLISession == "" {
		return nil
	}
	payload := map[string]string{
		"subject": fmt.Sprintf("换代交接：上一代 generation %d 会话", previous.Generation),
		"body":    fmt.Sprintf("旧代 generation %d，session_id=%s；新代 generation %d。需要时可从原生 CLI 的历史会话入口查阅；这是纯参考通知，阅后可用 inbox_act 消单。", previous.Generation, previous.CLISession, generation),
	}
	body := map[string]any{"recipient_role_id": role, "payload": payload}
	key := fmt.Sprintf("recycle-session:%d:%d:%d", role, previous.Generation, generation)
	if err := a.client.call(ctx, http.MethodPost, fmt.Sprintf("/v1/workspaces/%d/messages", workspace), body, nil, http.Header{"Idempotency-Key": []string{key}}); err != nil {
		return fmt.Errorf("新代已提交（generation %d），交接通知未送达: %w", generation, err)
	}
	return nil
}
