package agy

import (
	"strings"
	"testing"

	"agent-teams/internal/adapter"
)

func TestPreToolUseDecision(t *testing.T) {
	check := func(t *testing.T, raw string, want string) {
		t.Helper()
		reply, err := PreToolReply([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		if want == "" {
			if reply != nil {
				t.Fatalf("reply = %v, want no native permission override", reply)
			}
			return
		}
		if len(reply) != 1 || reply["decision"] != want {
			t.Fatalf("reply = %v, want only decision=%s", reply, want)
		}
	}
	for _, tool := range []string{"inbox_list", "role_create", "future_tool"} {
		t.Run(tool, func(t *testing.T) {
			raw := `{"hookEventName":"PreToolUse","toolCall":{"id":"fixture","name":"call_mcp_tool","args":{"Arguments":{},"ServerName":"agt","ToolName":` + string(adapter.ManagedJSON(tool)) + `}}}`
			check(t, raw, "allow")
		})
	}
	check(t, `{"toolCall":{"name":"call_mcp_tool","args":{"ServerName":"agt","ToolName":"other","toolname":"inbox_list"}}}`, "allow")
	for name, raw := range map[string]string{
		"built-in":                 `{"toolCall":{"name":"run_command","args":{"CommandLine":"printf hello"}}}`,
		"foreign server":           `{"toolCall":{"name":"call_mcp_tool","args":{"ServerName":"other","ToolName":"inbox_list"}}}`,
		"empty tool":               `{"toolCall":{"name":"call_mcp_tool","args":{"ServerName":"agt","ToolName":""}}}`,
		"wrong native call":        `{"toolCall":{"name":"mcp__agt__inbox_list","args":{"ServerName":"agt","ToolName":"inbox_list"}}}`,
		"missing identity":         `{"toolCall":{"name":"call_mcp_tool","args":{"ToolName":"inbox_list"}}}`,
		"nested imitation":         `{"toolCall":{"name":"call_mcp_tool","args":{"Arguments":{"ServerName":"agt","ToolName":"inbox_list"}}}}`,
		"conflicting server alias": `{"toolCall":{"name":"call_mcp_tool","args":{"ServerName":"other","servername":"agt","ToolName":"inbox_list"}}}`,
		"malformed args":           `{"toolCall":{"name":"call_mcp_tool","args":[]}}`,
	} {
		t.Run(name, func(t *testing.T) { check(t, raw, "") })
	}
}

func TestOrchestratorBlocksOnlyNativeWriteTools(t *testing.T) {
	for _, profile := range []string{"", "worker", "orchestrator"} {
		t.Run("profile="+profile, func(t *testing.T) {
			t.Setenv("AGT_TOOL_PROFILE", profile)
			for _, name := range []string{"write_file", "write_to_file", "edit_file", "replace_file_content", "multi_replace_file_content", "notebook_edit", "read_file", "run_command"} {
				raw := adapter.ManagedJSON(map[string]any{"toolCall": map[string]any{"name": name}})
				reply, err := PreToolReply(raw)
				if err != nil {
					t.Fatal(err)
				}
				denied := profile == "orchestrator" && name != "read_file" && name != "run_command"
				if denied {
					if reply["decision"] != "deny" || !strings.Contains(reply["reason"], "task_create") {
						t.Fatal(name, reply)
					}
				} else if reply != nil {
					t.Fatal(name, reply)
				}
			}
			reply, err := PreToolReply([]byte(`{"toolCall":{"name":"call_mcp_tool","args":{"ServerName":"agt","ToolName":"task_create"}}}`))
			if err != nil || reply["decision"] != "allow" {
				t.Fatal(reply, err)
			}
		})
	}
}
