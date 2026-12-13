package hub

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"agent-teams/internal/store"
)

type FeishuGroupCreator func(context.Context, string) (string, error)

type FeishuGroupResult struct {
	ChatID  string `json:"chat_id"`
	Created bool   `json:"created"`
}

func (h *Hub) FeishuGroups(ctx context.Context) (map[int64]FeishuGroup, error) {
	rows, err := h.store.Reader().QueryContext(ctx, "SELECT b.workspace_id,b.chat_id,b.last_seq FROM feishu_bindings b JOIN workspaces w ON w.id=b.workspace_id WHERE w.deleted_at IS NULL ORDER BY b.workspace_id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[int64]FeishuGroup)
	for rows.Next() {
		var workspace int64
		var group FeishuGroup
		if err := rows.Scan(&workspace, &group.ChatID, &group.Seq); err != nil {
			return nil, err
		}
		out[workspace] = group
	}
	return out, rows.Err()
}

func (h *Hub) CreateFeishuGroup(ctx context.Context, workspace int64, name string) (FeishuGroupResult, error) {
	return h.createFeishuGroup(ctx, workspace, name, nil)
}

func (h *Hub) CommanderCreateFeishuGroup(ctx context.Context, actor Actor, name string) (FeishuGroupResult, error) {
	return h.createFeishuGroup(ctx, actor.WorkspaceID, name, &actor)
}

func (h *Hub) createFeishuGroup(ctx context.Context, workspace int64, name string, commander *Actor) (FeishuGroupResult, error) {
	h.feishuCreateMu.Lock()
	defer h.feishuCreateMu.Unlock()
	var ws Workspace
	var result FeishuGroupResult
	err := h.store.View(ctx, func(tx store.Reader) error {
		if commander != nil {
			if err := commanderFence(ctx, tx, *commander); err != nil {
				return err
			}
		}
		var err error
		ws, err = workspaceRow(tx.QueryRowContext(ctx, "SELECT "+workspaceFields+" FROM workspaces WHERE id=? AND deleted_at IS NULL", workspace))
		if err != nil {
			return err
		}
		err = tx.QueryRowContext(ctx, "SELECT chat_id FROM feishu_bindings WHERE workspace_id=?", workspace).Scan(&result.ChatID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	})
	if err != nil || result.ChatID != "" {
		return result, err
	}
	if h.feishuCreate == nil {
		return result, fmt.Errorf("%w: Feishu Bot is not configured", ErrConflict)
	}
	if name == "" {
		name = "AGT · " + ws.Key
	}
	chat, err := h.feishuCreate(ctx, name)
	if err != nil {
		return result, err
	}
	if chat == "" {
		return result, fmt.Errorf("Feishu create group returned no chat_id")
	}
	result = FeishuGroupResult{ChatID: chat, Created: true}
	err = h.store.Write(ctx, func(tx *sql.Tx) error {
		if commander != nil {
			if err := commanderFence(ctx, tx, *commander); err != nil {
				return err
			}
		}
		return bindFeishuGroup(ctx, tx, workspace, chat)
	})
	if err != nil {
		return result, fmt.Errorf("Feishu 群已创建 chat_id=%s，但绑定失败；请人工核对，勿重复创建: %w", chat, err)
	}
	return result, nil
}
