package adapter

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const MCPServerName = "agt"

// FixedReminder fits on one input row in the standard 80-column pane.
const FixedReminder = "中文回复；先inbox_list/inbox_ack；任务交单，纯通知用inbox_act消单。"

type Binding struct {
	WorkspaceID int64
	RoleID      int64
	Generation  int64
	Socket      string
}

func (b Binding) Validate() error {
	if b.WorkspaceID < 1 || b.RoleID < 1 || b.Generation < 1 || !filepath.IsAbs(b.Socket) {
		return fmt.Errorf("positive workspace, role, generation and absolute hub socket are required")
	}
	return nil
}

func (b Binding) Env() map[string]string {
	return map[string]string{
		"AGT_WORKSPACE_ID": strconv.FormatInt(b.WorkspaceID, 10),
		"AGT_ROLE_ID":      strconv.FormatInt(b.RoleID, 10),
		"AGT_GENERATION":   strconv.FormatInt(b.Generation, 10),
		"AGT_HUB_SOCKET":   b.Socket,
	}
}

// HasBindingEnv detects either a full binding or a partial binding that must be validated.
func HasBindingEnv() bool {
	return os.Getenv("AGT_HUB_SOCKET") != "" || os.Getenv("AGT_WORKSPACE_ID") != "" ||
		os.Getenv("AGT_ROLE_ID") != "" || os.Getenv("AGT_GENERATION") != ""
}

func BindingFromEnv() (Binding, error) {
	b := Binding{Socket: os.Getenv("AGT_HUB_SOCKET")}
	for key, value := range map[string]*int64{"AGT_WORKSPACE_ID": &b.WorkspaceID, "AGT_ROLE_ID": &b.RoleID, "AGT_GENERATION": &b.Generation} {
		id, err := strconv.ParseInt(os.Getenv(key), 10, 64)
		if err != nil {
			return Binding{}, fmt.Errorf("invalid %s", key)
		}
		*value = id
	}
	return b, b.Validate()
}

type Capability struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	Version    string `json:"cli_version"`
	Evidence   string `json:"evidence"`
	VerifiedAt string `json:"verified_at,omitempty"`
	Fallback   string `json:"fallback,omitempty"`
}

type ContextSample struct {
	Percent       *float64 `json:"percent,omitempty"`
	InputTokens   *int64   `json:"input_tokens,omitempty"`
	TotalTokens   *int64   `json:"total_tokens,omitempty"`
	ContextWindow *int64   `json:"context_window,omitempty"`
}

type Prompt struct {
	NativeScope string          `json:"native_scope"`
	NativeID    string          `json:"native_id"`
	Kind        string          `json:"kind"`
	Display     json.RawMessage `json:"display"`
	// Inferred marks a fallback correlation key, rather than a native request ID.
	Inferred bool `json:"inferred,omitempty"`
}

type PromptResolution struct {
	NativeScope string `json:"native_scope"`
	NativeID    string `json:"native_id"`
	Evidence    string `json:"evidence"`
}

type DiscussionTurn struct {
	StepIndex int64  `json:"step_index"`
	UserText  string `json:"user_text"`
	LeadText  string `json:"lead_text"`
}

type Callback struct {
	DiscussionTurn     *DiscussionTurn   `json:"discussion_turn,omitempty"`
	Adapter            string            `json:"adapter"`
	Event              string            `json:"event"`
	EventID            string            `json:"event_id,omitempty"`
	SessionID          string            `json:"session_id,omitempty"`
	Status             string            `json:"status,omitempty"`
	Stop               bool              `json:"stop,omitempty"`
	FullyIdle          bool              `json:"fully_idle,omitempty"`
	ContinuationActive bool              `json:"continuation_active,omitempty"`
	Context            *ContextSample    `json:"context,omitempty"`
	Prompt             *Prompt           `json:"prompt,omitempty"`
	Capabilities       []Capability      `json:"capabilities,omitempty"`
	PromptReplyEnabled bool              `json:"prompt_reply_enabled,omitempty"`
	PromptResolved     *PromptResolution `json:"prompt_resolved,omitempty"`
}

type Result struct {
	Status    string `json:"status"`
	Duplicate bool   `json:"duplicate,omitempty"`
	Continue  bool   `json:"continue,omitempty"`
	PromptID  int64  `json:"prompt_id,omitempty"`
}

type LaunchSpec struct {
	Model         string
	ToolProfile   string
	ResumeSession string
	Commander     bool
	Binding
	ConfigDir     string
	WorkspaceDir  string
	PolicyPath    string
	NativeProgram string
	NativeHome    string
	HookProgram   string
	HookArgs      []string
	MCPProgram    string
}

type Managed struct {
	// FinalArgs are applied after user arguments and may not be overridden by them.
	FinalArgs []string `json:",omitempty"`
	// Paths are relative to LaunchSpec.ConfigDir. Generation performs no writes.
	Files   map[string][]byte
	Program string
	Args    []string
	Env     map[string]string
}

func (spec LaunchSpec) Validate() error {
	if err := spec.Binding.Validate(); err != nil {
		return err
	}
	if !filepath.IsAbs(spec.ConfigDir) || !filepath.IsAbs(spec.WorkspaceDir) || spec.HookProgram == "" || spec.MCPProgram == "" {
		return fmt.Errorf("absolute workspace/config directories and explicit hook/MCP programs are required")
	}
	return nil
}

// MCPServer is the common native MCP config payload. Stdio is implicit when no URL appears.
func MCPServer(spec LaunchSpec) map[string]any {
	return map[string]any{"command": spec.MCPProgram, "env": spec.Binding.Env()}
}

// HookCommand produces the structured future agt hook invocation, without
// interpolating input from any native event into a shell command.
func HookCommand(spec LaunchSpec, vendor, event string) string {
	args := append([]string{spec.HookProgram}, spec.HookArgs...)
	args = append(args, "--adapter", vendor, "--event", event)
	for i, arg := range args {
		args[i] = "'" + strings.ReplaceAll(arg, "'", "'\"'\"'") + "'"
	}
	return strings.Join(args, " ")
}

// DraftGuardedSender submits a fixed reminder only when the native prompt is
// idle and empty; an independent pane implementation owns the observation and send.
type DraftGuardedSender func(context.Context, string) (string, error)

func RemindTTY(ctx context.Context, sender DraftGuardedSender) (string, error) {
	return sender(ctx, FixedReminder)
}

// NativeHooks captures the common boundary for hook-driven adapters. Codex can
// normalize its hook/App Server observations to the same callback protocol.
type NativeHooks interface {
	Configure(LaunchSpec) (Managed, error)
	Parse(string, []byte) (Callback, error)
	Reply(Result) any
}
