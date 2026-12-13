// Package feishu projects the local Hub onto workspace topic groups through one Bot.
package feishu

import (
	"context"

	"agent-teams/internal/hub"
)

type Config struct {
	WorkspaceID int64    `json:"workspace_id"`
	ChatID      string   `json:"chat_id"`
	Operators   []string `json:"operators"`
}

type Bridge struct {
	Hub       *hub.Hub
	Transport Transport
	Config    Config
}

type Transport interface {
	Listen(context.Context, Handlers) error
	CreateTopicGroup(ctx context.Context, name string, operators []string) (string, error)
	CreateTopic(ctx context.Context, chatID, key, title string) (Topic, error)
	WriteCard(ctx context.Context, target Target, key string, card Card) (string, error)
}

type Handlers struct {
	Connect func()
	Message func(context.Context, Message) error
	Action  func(context.Context, Action) (string, error)
}

type Message struct {
	EventID, ChatID, RootID, ThreadID, MessageID, SenderID, Text string
}

type Action struct {
	EventID, ChatID, MessageID, SenderID, Input string
	Value, Form                                 map[string]any
}

type Topic struct{ RootID, ThreadID string }
type Target struct{ ChatID, RootID, MessageID string }

type Card struct {
	Title, Markdown string
	Controls        []Control
}

type Control struct {
	Label  string
	Value  map[string]any
	Fields []FormField
}

type FormField struct {
	QuestionID string
	Label      string
}
