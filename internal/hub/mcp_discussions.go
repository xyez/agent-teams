package hub

import (
	"context"
	"encoding/json"
)

func (h *Hub) mcpDiscussionCall(ctx context.Context, actor Actor, name string, raw json.RawMessage) toolResult {
	switch name {
	case "discussion_create":
		var input discussionCreateSpec
		if err := businessArgs(raw, &input); err != nil {
			return toolValue(nil, err)
		}
		id, err := h.createDiscussion(ctx, actor, input)
		return toolValue(map[string]int64{"id": id}, err)
	case "discussion_read":
		var input struct {
			ID    int64 `json:"discussion_id"`
			After int64 `json:"after,omitempty"`
			Limit int   `json:"limit,omitempty"`
		}
		if err := businessArgs(raw, &input); err != nil {
			return toolValue(nil, err)
		}
		value, err := h.readDiscussion(ctx, actor, input.ID, input.After, input.Limit)
		return toolValue(value, err)
	case "discussion_post":
		var input struct {
			ID   int64  `json:"discussion_id"`
			Body string `json:"body"`
		}
		if err := businessArgs(raw, &input); err != nil {
			return toolValue(nil, err)
		}
		id, round, err := h.postDiscussion(ctx, actor, input.ID, input.Body)
		return toolValue(map[string]any{"id": id, "round": round}, err)
	case "discussion_close":
		var input struct {
			ID         int64  `json:"discussion_id"`
			Resolution string `json:"resolution"`
			Artifact   string `json:"artifact_ref,omitempty"`
		}
		if err := businessArgs(raw, &input); err != nil {
			return toolValue(nil, err)
		}
		return toolSuccess(h.closeDiscussion(ctx, actor, input.ID, input.Resolution, input.Artifact))
	}
	return callError(404, "unknown tool")
}
