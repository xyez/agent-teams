// Package claude generates the managed Claude Code session config and normalizes its hooks.
package claude

import (
	"encoding/json"
	"fmt"
	"path/filepath"

	"agent-teams/internal/adapter"
)

const NativeEventStatus = "StatusLine"

// Hooks implements the native adapter configuration and callback boundary.
type Hooks struct{}

var _ adapter.NativeHooks = Hooks{}

func (Hooks) Configure(spec adapter.LaunchSpec) (adapter.Managed, error) { return Configure(spec) }
func (Hooks) Parse(event string, raw []byte) (adapter.Callback, error)   { return Parse(event, raw) }
func (Hooks) Reply(result adapter.Result) any                            { return Reply(result) }

func Configure(spec adapter.LaunchSpec) (adapter.Managed, error) {
	if err := spec.Validate(); err != nil {
		return adapter.Managed{}, err
	}
	if spec.NativeProgram == "" {
		spec.NativeProgram = "claude"
	}
	hooks := map[string]any{}
	for _, event := range []string{"SessionStart", "UserPromptSubmit", "PreToolUse", "PostToolUse", "Stop", "PermissionRequest", "Notification", "SessionEnd"} {
		hooks[event] = []any{map[string]any{"hooks": []any{command(spec, event)}}}
	}
	allow := []string{"mcp__" + adapter.MCPServerName + "__*"}
	settings := map[string]any{"hooks": hooks, "statusLine": command(spec, NativeEventStatus),
		"permissions": map[string]any{"allow": allow}}
	mcp := map[string]any{"mcpServers": map[string]any{adapter.MCPServerName: adapter.MCPServer(spec)}}
	args := []string{"--settings", filepath.Join(spec.ConfigDir, "settings.json"),
		"--mcp-config", filepath.Join(spec.ConfigDir, "mcp.json")}
	if spec.ResumeSession != "" {
		args = append(args, "--resume", spec.ResumeSession)
	}
	if spec.PolicyPath != "" {
		args = append(args, "--append-system-prompt-file", spec.PolicyPath)
	}
	if spec.Model != "" {
		args = append(args, "--model", spec.Model)
	}
	var finalArgs []string
	if spec.ToolProfile == "orchestrator" {
		finalArgs = []string{"--disallowedTools", "Write,Edit,NotebookEdit"}
	}
	return adapter.Managed{
		FinalArgs: finalArgs,
		Files:     map[string][]byte{"settings.json": adapter.ManagedJSON(settings), "mcp.json": adapter.ManagedJSON(mcp)},
		Program:   spec.NativeProgram, Args: args, Env: spec.Binding.Env(),
	}, nil
}

func command(spec adapter.LaunchSpec, event string) map[string]string {
	return map[string]string{"type": "command", "command": adapter.HookCommand(spec, "claude", event)}
}

func Capabilities() []adapter.Capability {
	return adapter.Capabilities("2.1.337", "docs/spike/native-ui-pull.md",
		[]string{"lifecycle", "mcp_inbox_ack", "stop_continuation", "fixed_tty_reminder", "structured_context"},
		[]string{"native_permission_prompt", "native_user_question"},
		[]string{"cross_endpoint_prompt_answer", "prompt_reconnect", "interactive_draft_race"})
}

type payload struct {
	Event      string          `json:"hook_event_name"`
	EventID    string          `json:"event_id"`
	Session    string          `json:"session_id"`
	Source     string          `json:"source"`
	PromptID   string          `json:"prompt_id"`
	Tool       string          `json:"tool_name"`
	ToolUseID  string          `json:"tool_use_id"`
	Input      json.RawMessage `json:"tool_input"`
	Active     *bool           `json:"stop_hook_active"`
	Background json.RawMessage `json:"background_tasks"`
	Notice     string          `json:"notification_type"`
	Window     struct {
		Percent *float64 `json:"used_percentage"`
		Input   *int64   `json:"total_input_tokens"`
		Size    *int64   `json:"context_window_size"`
	} `json:"context_window"`
}

func Parse(event string, raw []byte) (adapter.Callback, error) {
	var in payload
	if err := json.Unmarshal(raw, &in); err != nil {
		return adapter.Callback{}, err
	}
	if in.Event != "" && in.Event != event {
		return adapter.Callback{}, fmt.Errorf("Claude hook mismatch: %q", in.Event)
	}
	cb := adapter.Callback{Adapter: "claude", Event: event, EventID: in.EventID, SessionID: in.Session}
	switch event {
	case "SessionStart":
		cb.Capabilities = Capabilities()
		cb.FullyIdle = in.Session != "" && (in.Source == "" || in.Source == "startup") &&
			(in.Active == nil || !*in.Active) && noBackgroundWork(in.Background)
	case "UserPromptSubmit", "PreToolUse", "PostToolUse":
		cb.Status = "busy"
	case "PermissionRequest":
		cb.Status = "waiting"
		if in.Session != "" && (in.PromptID != "" || in.ToolUseID != "") && in.Tool != "" {
			cb.Prompt = prompt(in)
		}
	case "Notification":
		if in.Notice == "permission_prompt" {
			cb.Status = "waiting"
		}
	case "Stop":
		if in.Active == nil {
			cb.Status = "unknown"
			break
		}
		cb.Stop = true
		cb.ContinuationActive = *in.Active
		// A missing marker has not established a final Stop. Background work
		// likewise keeps the TUI ineligible for a new fixed reminder.
		cb.FullyIdle = noBackgroundWork(in.Background)
	case "SessionEnd":
		cb.Status = "offline"
	case NativeEventStatus:
		cb.Context = &adapter.ContextSample{Percent: in.Window.Percent, InputTokens: in.Window.Input, ContextWindow: in.Window.Size}
	default:
		return adapter.Callback{}, fmt.Errorf("unsupported Claude event %q", event)
	}
	if event == "PostToolUse" && in.ToolUseID != "" && in.Session != "" {
		cb.PromptResolved = &adapter.PromptResolution{NativeScope: scope(in), NativeID: in.ToolUseID, Evidence: "Claude PostToolUse"}
	}
	if cb.EventID == "" && in.Session != "" {
		switch {
		case event == "SessionEnd":
			cb.EventID = adapter.DerivedID(event, in.Session)
		case event == "PermissionRequest" && cb.Prompt != nil:
			cb.EventID = adapter.DerivedID(event, cb.Prompt.NativeScope, cb.Prompt.NativeID)
		case in.ToolUseID != "" && (event == "PreToolUse" || event == "PostToolUse"):
			cb.EventID = adapter.DerivedID(event, in.Session, in.ToolUseID)
		case in.PromptID != "" && (event == "UserPromptSubmit" || event == "Stop"):
			cb.EventID = adapter.DerivedID(event, in.Session, in.PromptID, in.Active)
		}
	}
	return cb, nil
}

func noBackgroundWork(raw json.RawMessage) bool {
	switch string(raw) {
	case "", "null", "[]", "{}":
		return true
	default:
		return false
	}
}

func scope(in payload) string {
	if in.PromptID == "" {
		return in.Session
	}
	return in.Session + "/" + in.PromptID
}
func prompt(in payload) *adapter.Prompt {
	kind := "permission"
	display := map[string]any{"tool": in.Tool, "entry": "native terminal"}
	switch in.Tool {
	case "Bash":
		kind = "command_confirmation"
	case "Edit", "MultiEdit", "Write", "NotebookEdit":
		kind = "file_confirmation"
	case "AskUserQuestion":
		kind = "question"
		var input struct {
			Questions json.RawMessage `json:"questions"`
		}
		if json.Unmarshal(in.Input, &input) == nil && json.Valid(input.Questions) && len(input.Questions) <= 16384 {
			display["questions"] = input.Questions
		}
	}
	id := in.ToolUseID
	inferred := id == ""
	if inferred {
		display["correlation"] = "inferred"
		var normalized any
		_ = json.Unmarshal(in.Input, &normalized)
		id = adapter.DerivedID(in.Tool, normalized)
	}
	return &adapter.Prompt{NativeScope: scope(in), NativeID: id, Kind: kind, Display: adapter.ManagedJSON(display), Inferred: inferred}
}

func Reply(r adapter.Result) any {
	if r.Continue {
		return map[string]string{"decision": "block", "reason": adapter.FixedReminder}
	}
	return map[string]any{}
}

func StatusText(cb adapter.Callback) string {
	if cb.Context != nil && cb.Context.Percent != nil {
		return fmt.Sprintf("AGT context %.1f%%", *cb.Context.Percent)
	}
	return "AGT context unknown"
}
