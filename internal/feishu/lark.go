package feishu

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"strconv"
	"strings"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
	larkws "github.com/larksuite/oapi-sdk-go/v3/ws"
)

type larkTransport struct {
	api                      *lark.Client
	appID, appSecret, domain string
}

// NewLark connects an independent Feishu bot to the official Feishu endpoint.
func NewLark(appID, appSecret string) Transport {
	return newLarkTransport(appID, appSecret, lark.FeishuBaseUrl)
}

func newLarkTransport(appID, appSecret, domain string) *larkTransport {
	return &larkTransport{
		api:   lark.NewClient(appID, appSecret, lark.WithOpenBaseUrl(domain), lark.WithLogLevel(larkcore.LogLevelError)),
		appID: appID, appSecret: appSecret, domain: domain,
	}
}

func (l *larkTransport) Listen(ctx context.Context, handlers Handlers) error {
	ready := func() {
		if ctx.Err() == nil && handlers.Connect != nil {
			handlers.Connect()
		}
	}
	ws := larkws.NewClient(l.appID, l.appSecret,
		larkws.WithDomain(l.domain),
		larkws.WithLogLevel(larkcore.LogLevelError),
		larkws.WithEventHandler(larkDispatcher(handlers)),
		larkws.WithOnReady(ready),
		larkws.WithOnReconnected(ready),
	)
	defer ws.Close()
	return ws.Start(ctx)
}

func larkDispatcher(handlers Handlers) *dispatcher.EventDispatcher {
	return dispatcher.NewEventDispatcher("", "").
		OnP2MessageReceiveV1(func(ctx context.Context, event *larkim.P2MessageReceiveV1) error {
			message, ok := decodeLarkMessage(event)
			if !ok || handlers.Message == nil {
				return nil
			}
			return handlers.Message(ctx, message)
		}).
		OnP2CardActionTrigger(func(ctx context.Context, event *callback.CardActionTriggerEvent) (*callback.CardActionTriggerResponse, error) {
			action, ok := decodeLarkAction(event)
			if !ok || handlers.Action == nil {
				return nil, nil
			}
			text, err := handlers.Action(ctx, action)
			if err != nil || text == "" {
				return nil, err
			}
			return &callback.CardActionTriggerResponse{
				Toast: &callback.Toast{Type: "info", Content: text},
			}, nil
		})
}

func decodeLarkMessage(event *larkim.P2MessageReceiveV1) (Message, bool) {
	if event == nil || event.EventV2Base == nil || event.EventV2Base.Header == nil || event.Event == nil {
		return Message{}, false
	}
	sender, msg := event.Event.Sender, event.Event.Message
	if sender == nil || sender.SenderId == nil || msg == nil || str(sender.SenderType) != "user" ||
		str(msg.MessageType) != "text" {
		return Message{}, false
	}
	switch str(msg.ChatType) {
	case "group", "topic_group":
	default:
		return Message{}, false
	}
	var content struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal([]byte(str(msg.Content)), &content); err != nil || strings.TrimSpace(content.Text) == "" {
		return Message{}, false
	}
	message := Message{
		EventID:   event.EventV2Base.Header.EventID,
		ChatID:    str(msg.ChatId),
		RootID:    str(msg.RootId),
		ThreadID:  str(msg.ThreadId),
		MessageID: str(msg.MessageId),
		SenderID:  str(sender.SenderId.OpenId),
		Text:      content.Text,
	}
	return message, message.EventID != "" && message.ChatID != "" && message.MessageID != "" && message.SenderID != ""
}

func decodeLarkAction(event *callback.CardActionTriggerEvent) (Action, bool) {
	if event == nil || event.EventV2Base == nil || event.EventV2Base.Header == nil || event.Event == nil {
		return Action{}, false
	}
	body := event.Event
	if body.Context == nil || body.Operator == nil || body.Action == nil {
		return Action{}, false
	}
	input := body.Action.InputValue
	if name, ok := strings.CutPrefix(body.Action.Name, "agt_submit_"); ok {
		input, _ = body.Action.FormValue["agt_answer_"+name].(string)
	}
	action := Action{
		EventID: event.EventV2Base.Header.EventID, ChatID: body.Context.OpenChatID,
		MessageID: body.Context.OpenMessageID, SenderID: body.Operator.OpenID,
		Input: input, Value: body.Action.Value, Form: body.Action.FormValue,
	}
	return action, action.EventID != "" && action.ChatID != "" && action.MessageID != "" && action.SenderID != "" && len(action.Value) > 0
}

func str(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func (l *larkTransport) CreateTopicGroup(ctx context.Context, name string, operators []string) (string, error) {
	req := larkim.NewCreateChatReqBuilder().UserIdType("open_id").Body(
		larkim.NewCreateChatReqBodyBuilder().Name(name).ChatMode("topic").UserIdList(operators).Build()).Build()
	resp, err := l.api.Im.Chat.Create(ctx, req)
	if err != nil {
		return "", fmt.Errorf("Feishu create topic group: %w", err)
	}
	if !resp.Success() {
		return "", fmt.Errorf("Feishu create topic group: code %d: %s", resp.Code, resp.Msg)
	}
	if resp.Data == nil || str(resp.Data.ChatId) == "" {
		return "", fmt.Errorf("Feishu create topic group: no chat_id returned")
	}
	return str(resp.Data.ChatId), nil
}

func (l *larkTransport) CreateTopic(ctx context.Context, chatID, key, title string) (Topic, error) {
	content, err := json.Marshal(map[string]string{"text": title})
	if err != nil {
		return Topic{}, err
	}
	topic, err := l.create(ctx, chatID, messageUUID("topic", chatID, key), "text", string(content))
	if err != nil || topic.ThreadID != "" {
		return topic, err
	}
	// The topic identifier can also be retrieved from the root message.
	req := larkim.NewGetMessageReqBuilder().MessageId(topic.RootID).Build()
	resp, err := l.api.Im.Message.Get(ctx, req)
	if err != nil {
		return Topic{}, fmt.Errorf("Feishu read topic root: %w", err)
	}
	if !resp.Success() {
		return Topic{}, fmt.Errorf("Feishu read topic root: code %d: %s", resp.Code, resp.Msg)
	}
	if resp.Data != nil {
		for _, message := range resp.Data.Items {
			if message != nil && str(message.MessageId) == topic.RootID && str(message.ThreadId) != "" {
				topic.ThreadID = *message.ThreadId
				return topic, nil
			}
		}
	}
	return Topic{}, fmt.Errorf("Feishu group %s returned no thread ID for root %s: %w", chatID, topic.RootID, errTopicModeRequired)
}

func (l *larkTransport) create(ctx context.Context, chatID, uuid, kind, content string) (Topic, error) {
	body := larkim.NewCreateMessageReqBodyBuilder().
		ReceiveId(chatID).Uuid(uuid).MsgType(kind).Content(content).Build()
	req := larkim.NewCreateMessageReqBuilder().ReceiveIdType("chat_id").Body(body).Build()
	resp, err := l.api.Im.Message.Create(ctx, req)
	if err != nil {
		return Topic{}, fmt.Errorf("Feishu create message: %w", err)
	}
	if !resp.Success() {
		return Topic{}, fmt.Errorf("Feishu create message: code %d: %s", resp.Code, resp.Msg)
	}
	if resp.Data == nil || str(resp.Data.MessageId) == "" {
		return Topic{}, fmt.Errorf("Feishu create message returned no message ID")
	}
	return Topic{RootID: str(resp.Data.MessageId), ThreadID: str(resp.Data.ThreadId)}, nil
}

func (l *larkTransport) WriteCard(ctx context.Context, target Target, key string, card Card) (string, error) {
	content, err := marshalLarkCard(card)
	if err != nil {
		return "", err
	}
	if target.MessageID != "" {
		body := larkim.NewPatchMessageReqBodyBuilder().Content(content).Build()
		req := larkim.NewPatchMessageReqBuilder().MessageId(target.MessageID).Body(body).Build()
		resp, err := l.api.Im.Message.Patch(ctx, req)
		if err != nil {
			return "", fmt.Errorf("Feishu update card: %w", err)
		}
		if !resp.Success() {
			return "", fmt.Errorf("Feishu update card: code %d: %s", resp.Code, resp.Msg)
		}
		return target.MessageID, nil
	}
	if target.RootID == "" {
		topic, err := l.create(ctx, target.ChatID, messageUUID("card", target.ChatID, key), "interactive", content)
		return topic.RootID, err
	}
	body := larkim.NewReplyMessageReqBodyBuilder().MsgType("interactive").Content(content).ReplyInThread(true).
		Uuid(messageUUID("reply", target.ChatID, target.RootID, key)).Build()
	req := larkim.NewReplyMessageReqBuilder().MessageId(target.RootID).Body(body).Build()
	resp, err := l.api.Im.Message.Reply(ctx, req)
	if err != nil {
		return "", fmt.Errorf("Feishu reply with card: %w", err)
	}
	if !resp.Success() {
		return "", fmt.Errorf("Feishu reply with card: code %d: %s", resp.Code, resp.Msg)
	}
	if resp.Data == nil || str(resp.Data.MessageId) == "" {
		return "", fmt.Errorf("Feishu reply with card returned no message ID")
	}
	return str(resp.Data.MessageId), nil
}

// Feishu accepts up to 50 characters in the message idempotency value.
func messageUUID(parts ...string) string {
	digest := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(digest[:20])
}

func marshalLarkCard(card Card) (string, error) {
	plain := func(text string) map[string]string {
		return map[string]string{"tag": "plain_text", "content": text}
	}
	elements := []map[string]any{
		{"tag": "div", "text": map[string]string{"tag": "lark_md", "content": card.Markdown}},
	}
	for i, control := range card.Controls {
		button := map[string]any{"tag": "button", "text": plain(control.Label), "type": "default", "value": control.Value}
		if len(control.Fields) == 0 {
			elements = append(elements, map[string]any{"tag": "action", "actions": []any{button}})
			continue
		}
		suffix := strconv.Itoa(i)
		values := make(map[string]any, len(control.Value)+1)
		maps.Copy(values, control.Value)
		questions := make(map[string]string, len(control.Fields))
		fields := make([]map[string]any, 0, len(control.Fields)+1)
		for j, field := range control.Fields {
			name := fmt.Sprintf("agt_answer_%d_%d", i, j)
			questions[name] = field.QuestionID
			fields = append(fields, map[string]any{
				"tag": "input", "name": name, "label": plain(field.Label), "placeholder": plain("输入答复"), "required": true,
			})
		}
		values["question_fields"] = questions
		button["value"] = values
		button["name"] = "agt_submit_" + suffix
		button["action_type"] = "form_submit"
		button["text"] = map[string]string{"tag": "lark_md", "content": control.Label}
		fields = append(fields, button)
		elements = append(elements, map[string]any{"tag": "form", "name": "agt_form_" + suffix, "elements": fields})
	}
	data, err := json.Marshal(map[string]any{
		"config":   map[string]bool{"update_multi": true},
		"header":   map[string]any{"title": plain(card.Title)},
		"elements": elements,
	})
	return string(data), err
}
