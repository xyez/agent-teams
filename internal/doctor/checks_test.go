package doctor

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"agent-teams/internal/adapter"
	"agent-teams/internal/adapter/agy"
	"agent-teams/internal/store"
)

func TestDatabaseDiagnosesWithoutCreatingOrMigrating(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "doctor.sqlite")
	if checks := Database(ctx, path); len(checks) == 0 || checks[0].Status != Fail {
		t.Fatalf("missing database checks: %+v", checks)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("doctor created a database: %v", err)
	}
	db, err := store.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	checks := Database(ctx, path)
	if len(checks) != 2 || checks[0].Status != OK || checks[1].Status != OK {
		t.Fatalf("initialized database checks: %+v", checks)
	}
}

func TestDoctorDetectsAGYDuplicatesInBothScopes(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.Mkdir(filepath.Join(home, ".gemini"), 0700); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	workspace := filepath.Join(root, "working")
	config := filepath.Join(root, "managed")
	policyPath := filepath.Join(config, "GEMINI.md")
	managed, err := agy.Configure(adapter.LaunchSpec{
		Binding:   adapter.Binding{WorkspaceID: 1, RoleID: 2, Generation: 3, Socket: filepath.Join(root, "hub.sock")},
		ConfigDir: config, WorkspaceDir: workspace, HookProgram: "/agt", MCPProgram: "/agt-mcp", PolicyPath: policyPath,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := agy.InstallRegistry(home, "/agt", "/agt-mcp"); err != nil {
		t.Fatal(err)
	}
	write := func(path string, value []byte) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, value, 0600); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(home, ".gemini", "config", "hooks.json")
	write(filepath.Join(config, "native-launch.json"), adapter.ManagedJSON(managed))
	if result := AGYHooks("sample", config, workspace, home, policyPath); result.Status != OK {
		t.Fatalf("generated configuration rejected: %+v", result)
	}
	if result := AGYHooks("sample", config, workspace, home, policyPath+"-wrong"); result.Status != Fail {
		t.Fatalf("mismatched session policy accepted: %+v", result)
	}
	workspaceHooks := filepath.Join(workspace, ".agents/hooks.json")
	write(workspaceHooks, []byte(`{"agt":{"Stop":[]}}`))
	if result := AGYHooks("sample", config, workspace, home, policyPath); result.Status != Fail {
		t.Fatalf("duplicate scope accepted: %+v", result)
	}
	if err := os.Remove(workspaceHooks); err != nil {
		t.Fatal(err)
	}
	hookFile, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var hooks map[string]map[string][]json.RawMessage
	if err := json.Unmarshal(hookFile, &hooks); err != nil {
		t.Fatal(err)
	}
	hooks["agt"]["Stop"] = append(hooks["agt"]["Stop"], hooks["agt"]["Stop"][0])
	write(path, adapter.ManagedJSON(hooks))
	if result := AGYHooks("sample", config, workspace, home, policyPath); result.Status != Fail {
		t.Fatalf("duplicate Stop accepted: %+v", result)
	}
}

func TestProgramsOnlyProbesConfiguredRoles(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "probe")
	t.Setenv("PATH", dir)
	t.Setenv("PROBE_MARKER", marker)
	for _, vendor := range []string{"claude", "codex", "agy"} {
		script := "#!/bin/sh\nprintf '" + vendor + "\\n' >> \"$PROBE_MARKER\"\nprintf 'fixture-cli\\n'\n"
		if err := os.WriteFile(filepath.Join(dir, vendor), []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
	}
	checks := Programs(context.Background(), map[string]Program{
		"observer": {Vendor: "claude", Role: "observer"},
		"worker":   {Vendor: "claude", Role: "worker"},
		"wrapper":  {Name: "agy", Vendor: "agy", Role: "wrapper", Args: []string{"launch"}},
		"coder":    {Vendor: "codex", Role: "coder", ObservedVersion: "observed"},
	})
	actual, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}
	if string(actual) != "claude\n" {
		t.Fatalf("programs run: %q", actual)
	}
	if len(checks) != 4 || checks[0].Detail != "observed" || checks[1].Status != OK ||
		checks[2].Name != "cli.claude.worker" || checks[2].Status != OK || checks[3].Status != Warn {
		t.Fatalf("configured program diagnostics: %+v", checks)
	}
}

func TestCodexHooksUsesAppServerWithoutHookFile(t *testing.T) {
	dir := t.TempDir()
	if result := Hooks("sample", "codex", dir, dir); result.Status != OK {
		t.Fatalf("Codex app-server lifecycle must not require hooks.json: %+v", result)
	}
}
