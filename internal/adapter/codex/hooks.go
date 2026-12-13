package codex

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"agent-teams/internal/adapter"
)

// Hooks configures MCP and policy for the managed app-server session.
// Lifecycle observations come from the app-server, not command hooks.
type Hooks struct{}

var _ adapter.NativeHooks = Hooks{}

// StopEvent identifies legacy callbacks still accepted by Parse.
const StopEvent = "Stop"

func quote(value string) string {
	raw, _ := json.Marshal(value)
	return string(raw)
}

func (Hooks) Configure(spec adapter.LaunchSpec) (adapter.Managed, error) {
	if err := spec.Validate(); err != nil {
		return adapter.Managed{}, err
	}
	args := []string{"-c", mcpOverride(spec.MCPProgram, spec.Binding)}
	if spec.PolicyPath != "" {
		args = append(args, "-c", "model_instructions_file="+quote(spec.PolicyPath))
	}
	if spec.Model != "" {
		args = append(args, "-c", "model="+quote(spec.Model))
	}
	program := spec.NativeProgram
	if program == "" {
		program = "codex"
	}
	var finalArgs []string
	if spec.ToolProfile == "orchestrator" {
		finalArgs = []string{"-c", `sandbox_mode="read-only"`}
	}
	return adapter.Managed{
		FinalArgs: finalArgs,
		Program:   program,
		Args:      args,
		Files:     map[string][]byte{},
		Env:       spec.Binding.Env(),
	}, nil
}

func mcpOverride(program string, binding adapter.Binding) string {
	env := binding.Env()
	keys := make([]string, 0, len(env))
	for key := range env {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var assignments []string
	for _, key := range keys {
		assignments = append(assignments, key+"="+quote(env[key]))
	}
	return fmt.Sprintf("mcp_servers.%s={command=%s, default_tools_approval_mode=\"approve\", env={%s}}",
		adapter.MCPServerName, quote(program), strings.Join(assignments, ","))
}

func (Hooks) Parse(event string, data []byte) (adapter.Callback, error) {
	var wire struct {
		Session       string `json:"session_id"`
		Turn          string `json:"turn_id"`
		Event         string `json:"hook_event_name"`
		NotifySession string `json:"thread-id"`
		NotifyTurn    string `json:"turn-id"`
		Continuation  bool   `json:"stop_hook_active"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return adapter.Callback{}, err
	}
	if strings.EqualFold(event, "notify") {
		return adapter.Callback{Adapter: "codex", Event: "notify", SessionID: wire.NotifySession,
			EventID: adapter.DerivedID("codex", "notify", wire.NotifySession, wire.NotifyTurn, data)}, nil
	}
	if wire.Event != event || wire.Session == "" {
		return adapter.Callback{}, fmt.Errorf("codex: invalid %s callback", event)
	}
	result := adapter.Callback{Adapter: "codex", Event: event, SessionID: wire.Session,
		EventID: adapter.DerivedID("codex", event, wire.Session, wire.Turn, data)}
	switch event {
	case "Stop":
		result.Stop = true
		result.ContinuationActive = wire.Continuation
	case "UserPromptSubmit", "PreToolUse":
		result.Status = "busy"
	case "SessionStart", "SessionEnd", "PermissionRequest", "PostToolUse":
		// A TUI may detach, or an approval may resolve automatically. Native status is authoritative.
	default:
		return adapter.Callback{}, fmt.Errorf("codex: unsupported callback %q", event)
	}
	return result, nil
}

func (Hooks) Reply(result adapter.Result) any {
	if result.Continue {
		return map[string]string{"decision": "block", "reason": Reminder}
	}
	return map[string]any{}
}

// Capabilities reports the witnessed native integration for the verified protocol version.
func Capabilities(version string) []adapter.Capability {
	const evidence = "docs/spike/native-ui-pull.md#codex-重登后补测22573"
	if version != "0.172.0" {
		return adapter.Capabilities(version, evidence, nil, nil, []string{"lifecycle", "mcp_inbox", "stop_continuation", "idle_reminder", "native_ui_delivery", "context_usage", "prompt_response"})
	}
	return adapter.Capabilities(version, evidence,
		[]string{"lifecycle", "mcp_inbox", "stop_continuation", "idle_reminder", "native_ui_delivery", "context_usage"},
		[]string{"pending_prompts"}, []string{"prompt_response"})
}
