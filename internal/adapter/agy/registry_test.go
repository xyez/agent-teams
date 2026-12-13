package agy

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInstallRegistryPreservesUserRegistrations(t *testing.T) {
	home := t.TempDir()
	if err := InstallRegistry(home, "/test/agt", "/test/agt-mcp"); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, ".gemini", "config")
	target := filepath.Join(home, "owned-hooks.json")
	hookPath, mcpPath := filepath.Join(dir, "hooks.json"), filepath.Join(dir, "mcp_config.json")
	if err := os.Remove(hookPath); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte(`{"custom":{"Start":[{"command":"my script"}]}}`), 0640); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, hookPath); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mcpPath, []byte(`{"other":42,"mcpServers":{"custom":{"command":"user-mcp"}}}`), 0640); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{target, mcpPath} {
		if err := os.Chmod(path, 0640); err != nil {
			t.Fatal(err)
		}
	}
	if err := InstallRegistry(home, "/test/agt", "/test/agt-mcp"); err != nil {
		t.Fatal(err)
	}
	if got, err := os.Readlink(hookPath); err != nil || got != target {
		t.Fatalf("registry link changed: %q, %v", got, err)
	}
	contents := make(map[string][]byte)
	for path, required := range map[string][]string{
		target:  {`"custom"`, "my script", "SessionStart", "PreToolUse", "^call_mcp_tool$"},
		mcpPath: {`"other": 42`, `"custom"`, "user-mcp", "/test/agt-mcp", "--optional-binding"},
	} {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != 0640 {
			t.Fatalf("unexpected mode: %v, %v", info, err)
		}
		for _, token := range required {
			if !strings.Contains(string(raw), token) {
				t.Errorf("%s missing %q: %s", path, token, raw)
			}
		}
		if strings.Contains(string(raw), "AGT_GENERATION") {
			t.Errorf("%s bound to a generation: %s", path, raw)
		}
		contents[path] = raw
	}
	if err := InstallRegistry(home, "/test/agt", "/test/agt-mcp"); err != nil {
		t.Fatal(err)
	}
	for path, want := range contents {
		if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, want) {
			t.Errorf("repeat registration changed %s: %s, %v", path, got, err)
		}
	}
}

func TestInstallRegistryLeavesBothFilesWhenNativeJSONIsInvalid(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, ".gemini", "config")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	hookPath := filepath.Join(dir, "hooks.json")
	original := []byte(`{"custom":{}}`)
	if err := os.WriteFile(hookPath, original, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "mcp_config.json"), []byte(`{"mcpServers":[`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := InstallRegistry(home, "/test/agt", "/test/agt-mcp"); err == nil {
		t.Fatal("expected invalid registry error")
	}
	if got, err := os.ReadFile(hookPath); err != nil || !bytes.Equal(got, original) {
		t.Fatalf("existing hooks changed: %s, %v", got, err)
	}
}
