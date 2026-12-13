package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"agent-teams/internal/hub"
)

func (b *Bridge) handlers(connected func()) Handlers {
	return Handlers{Connect: connected, Message: b.ReceiveMessage, Action: b.ReceiveAction}
}

func (b *Bridge) ReceiveMessage(ctx context.Context, message Message) error {
	if message.ChatID == "" || message.SenderID == "" || strings.TrimSpace(message.Text) == "" {
		return nil
	}
	_, err := b.Hub.FeishuMessage(ctx, message.ChatID, message.RootID, message.ThreadID, message.EventID, message.MessageID, message.SenderID, message.Text)
	if errors.Is(err, hub.ErrNotFound) {
		return nil
	}
	return err
}

func (b *Bridge) ReceiveAction(ctx context.Context, action Action) (string, error) {
	if action.ChatID == "" || action.SenderID == "" || !slices.Contains(b.Config.Operators, action.SenderID) {
		return "此账号没有本工作区的待答操作权限", nil
	}
	id, err := cardID(action.Value["prompt_id"])
	if err != nil {
		return "此卡片的待答标识无效", nil
	}
	generation, err := cardID(action.Value["generation"])
	if err != nil {
		return "此卡片的实例代次无效", nil
	}
	answer, err := cardAnswer(action)
	if err != nil {
		return err.Error(), nil
	}
	prompt, err := b.Hub.FeishuAnswer(ctx, action.ChatID, action.MessageID, action.EventID, action.SenderID, id, generation, answer)
	switch {
	case errors.Is(err, hub.ErrNotFound):
		return "待答项或原卡片已失效", nil
	case errors.Is(err, hub.ErrConflict):
		return "待答项已处理、已换代或需在原生终端操作", nil
	case errors.Is(err, hub.ErrInvalid):
		return "请按卡片中的问题填写有效答复", nil
	case err != nil:
		return "", err
	case prompt.State == "resolved":
		return "原生端已确认答复", nil
	default:
		return "答复已登记，等待原生确认", nil
	}
}

func cardID(raw any) (int64, error) {
	switch v := raw.(type) {
	case string:
		id, err := strconv.ParseInt(v, 10, 64)
		if err == nil && id > 0 {
			return id, nil
		}
	case int64:
		if v > 0 {
			return v, nil
		}
	case float64:
		const maxExact = 1<<53 - 1
		if v > 0 && v <= maxExact && float64(int64(v)) == v {
			return int64(v), nil
		}
	}
	return 0, fmt.Errorf("invalid card ID")
}

func cardAnswer(action Action) (json.RawMessage, error) {
	switch action.Value["decision"] {
	case "accept", "decline", "cancel":
		return json.Marshal(map[string]any{"decision": action.Value["decision"]})
	case "input":
		answers := make(map[string][]string)
		if fields, ok := action.Value["question_fields"].(map[string]any); ok {
			for name, value := range fields {
				id, _ := value.(string)
				text, _ := action.Form[name].(string)
				if id == "" || strings.TrimSpace(text) == "" {
					return nil, errors.New("请填写每个问题的答复")
				}
				answers[id] = []string{strings.TrimSpace(text)}
			}
		} else if id, ok := action.Value["question_id"].(string); ok && id != "" && strings.TrimSpace(action.Input) != "" {
			answers[id] = []string{strings.TrimSpace(action.Input)}
		}
		if len(answers) == 0 {
			return nil, errors.New("请使用卡片中的答复字段")
		}
		return json.Marshal(map[string]any{"answers": answers})
	default:
		return nil, errors.New("此卡片操作无效")
	}
}
