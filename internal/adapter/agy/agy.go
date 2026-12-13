// Package agy configures AGY lifecycle callbacks for managed sessions.
package agy

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"agent-teams/internal/adapter"
)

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
		spec.NativeProgram = "agy"
	}
	if err := rejectWorkspaceHooks(spec.WorkspaceDir); err != nil {
		return adapter.Managed{}, err
	}
	allow := []string{"mcp(" + adapter.MCPServerName + "/*)"}
	const settings = "agt-session-settings.json"
	env := spec.Binding.Env()
	env["AGT_SESSION_POLICY"] = spec.PolicyPath
	env["AGT_TOOL_PROFILE"] = spec.ToolProfile
	args := []string{"--settings", filepath.Join(spec.ConfigDir, settings)}
	if spec.ResumeSession != "" {
		args = append(args, "--resume", spec.ResumeSession)
	}
	if spec.Model != "" {
		args = append(args, "--model", spec.Model)
	}
	return adapter.Managed{
		Files: map[string][]byte{
			settings: adapter.ManagedJSON(map[string]any{"permissions": map[string]any{"allow": allow}}),
		},
		Program: spec.NativeProgram,
		Args:    args,
		Env:     env,
	}, nil
}

func rejectWorkspaceHooks(workspace string) error {
	path := filepath.Join(workspace, ".agents", "hooks.json")
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(raw, &root); err != nil {
		return fmt.Errorf("inspect AGY workspace hooks: %w", err)
	}
	if _, found := root[adapter.MCPServerName]; found {
		return fmt.Errorf("AGT hooks already registered in AGY workspace: %s", path)
	}
	return nil
}

func Capabilities() []adapter.Capability {
	return adapter.Capabilities("1.5.23", "docs/spike/native-ui-pull.md",
		[]string{"mcp_inbox_ack", "stop_continuation", "fixed_tty_reminder", "stop_fully_idle"},
		[]string{"lifecycle", "native_permission_prompt", "context_in_terminal"},
		[]string{"native_prompt_hook", "cross_endpoint_prompt_answer", "session_end_hook", "same_conversation_http_send", "structured_context", "interactive_draft_race"})
}

type payload struct {
	Event        string `json:"hookEventName"`
	EventID      string `json:"event_id"`
	CamelEventID string `json:"eventId"`
	Session      string `json:"conversationId"`
	RootSession  string `json:"rootConversationId"`
	FullyIdle    *bool  `json:"fullyIdle"`
	Active       *bool  `json:"continuationActive"`
}

func Parse(event string, raw []byte) (adapter.Callback, error) {
	var in payload
	if err := json.Unmarshal(raw, &in); err != nil {
		return adapter.Callback{}, err
	}
	if in.Event != "" && in.Event != event {
		return adapter.Callback{}, fmt.Errorf("AGY hook mismatch: %q", in.Event)
	}
	if in.EventID == "" {
		in.EventID = in.CamelEventID
	}
	session := in.RootSession
	if session == "" {
		session = in.Session
	}
	cb := adapter.Callback{Adapter: "agy", Event: event, EventID: in.EventID, SessionID: session}
	switch event {
	case "SessionStart":
		cb.Capabilities = Capabilities()
	case "PreInvocation", "PostInvocation", "PostToolUse":
		cb.Status = "busy"
	case "PreToolUse":
		cb.Status = "unknown" // This hook precedes native approval; it cannot attest what happens next.
	case "Stop":
		cb.DiscussionTurn, cb.Context = readStopTranscript(session)
		if in.FullyIdle == nil || in.Active == nil {
			cb.Status = "unknown"
			break
		}
		cb.Stop = true
		cb.FullyIdle = *in.FullyIdle
		cb.ContinuationActive = *in.Active
	default:
		return adapter.Callback{}, fmt.Errorf("unsupported AGY event %q", event)
	}
	// Execution, invocation and step counters can repeat across turns.
	// Without native event identity the Hub only guards per-batch continuation.
	return cb, nil
}

func Reply(r adapter.Result) any {
	if r.Continue {
		return map[string]string{"decision": "continue", "reason": adapter.FixedReminder}
	}
	return map[string]any{}
}

// PreToolReply applies the managed tool profile and permits the AGT MCP server.
func PreToolReply(raw []byte) (map[string]string, error) {
	var input struct {
		ToolCall struct {
			Name string          `json:"name"`
			Args json.RawMessage `json:"args"`
		} `json:"toolCall"`
	}
	if err := json.Unmarshal(raw, &input); err != nil {
		return nil, err
	}
	if os.Getenv("AGT_TOOL_PROFILE") == "orchestrator" {
		switch input.ToolCall.Name {
		case "write_file", "write_to_file", "edit_file", "replace_file_content", "multi_replace_file_content", "notebook_edit":
			return map[string]string{"decision": "deny", "reason": "orchestrator 不直接修改文件，请使用 task_create 委派实现任务。"}, nil
		}
	}
	if input.ToolCall.Name == "call_mcp_tool" {
		var args map[string]any
		if json.Unmarshal(input.ToolCall.Args, &args) == nil {
			server, _ := args["ServerName"].(string)
			tool, _ := args["ToolName"].(string)
			if server == adapter.MCPServerName && tool != "" {
				return map[string]string{"decision": "allow"}, nil
			}
		}
	}
	return nil, nil
}
