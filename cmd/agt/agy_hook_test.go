package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agent-teams/internal/adapter"
)

func TestOrdinaryAGYHookIsSilentWithoutBinding(t *testing.T) {
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_PANE", "")
	for key := range (adapter.Binding{}).Env() {
		t.Setenv(key, "")
	}
	t.Setenv("AGT_SESSION_POLICY", "/nonexistent")
	var out bytes.Buffer
	if err := runHook(context.Background(), []string{"agy", "--event", "SessionStart"}, strings.NewReader("not parsed"), &out); err != nil || out.Len() != 0 {
		t.Fatalf("ordinary hook: output %q, error %v", &out, err)
	}
	if err := runHook(context.Background(), []string{"claude", "--event", "SessionStart"}, strings.NewReader(""), &out); err == nil {
		t.Fatal("missing managed Claude binding was accepted")
	}
	t.Setenv("AGT_ROLE_ID", "1")
	if err := runHook(context.Background(), []string{"agy", "--event", "SessionStart"}, strings.NewReader(""), &out); err == nil {
		t.Fatal("partial AGY binding was accepted")
	}
}

func TestOrdinaryCodexHookIsSilentWithoutRole(t *testing.T) {
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_PANE", "")
	t.Setenv("AGT_ROLE_ID", "")
	t.Setenv("AGT_HUB_SOCKET", "/tmp/unused-agt.sock")
	var out bytes.Buffer
	if err := runHook(context.Background(), []string{"codex", "--event", "Stop"}, strings.NewReader("not parsed"), &out); err != nil || out.Len() != 0 {
		t.Fatalf("ordinary Codex hook: output %q, error %v", &out, err)
	}
}

func TestAGYSessionPolicyUsesNativeInjectionEnvelope(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "instances", "3", "5", "2")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "GEMINI.md")
	if err := os.WriteFile(path, []byte("Workspace rules"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(stageEnv, filepath.Join(dir, "launch-1.json"))
	binding := adapter.Binding{WorkspaceID: 3, RoleID: 5, Generation: 2}
	var out bytes.Buffer
	if err := writeAGYSessionPolicy(&out, binding, path); err != nil {
		t.Fatal(err)
	}
	var body struct {
		InjectSteps []struct {
			SystemMessage struct {
				SystemMessage string
			}
		}
	}
	if err := json.Unmarshal(out.Bytes(), &body); err != nil || len(body.InjectSteps) != 1 || body.InjectSteps[0].SystemMessage.SystemMessage != "Workspace rules" {
		t.Fatalf("unexpected injection: %s, %v", &out, err)
	}
	binding.Generation++
	if err := writeAGYSessionPolicy(&out, binding, path); err == nil {
		t.Fatal("policy from an earlier generation was accepted")
	}
}
