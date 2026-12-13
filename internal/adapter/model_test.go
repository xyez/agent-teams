package adapter_test

import (
	"path/filepath"
	"slices"
	"testing"

	"agent-teams/internal/adapter"
	"agent-teams/internal/adapter/agy"
	"agent-teams/internal/adapter/claude"
	"agent-teams/internal/adapter/codex"
)

func TestManagedModel(t *testing.T) {
	dir := t.TempDir()
	spec := adapter.LaunchSpec{Binding: adapter.Binding{WorkspaceID: 1, RoleID: 2, Generation: 3, Socket: filepath.Join(dir, "hub")}, ConfigDir: dir, WorkspaceDir: dir, HookProgram: "/fixture/agt", MCPProgram: "/fixture/agt-mcp", ToolProfile: "orchestrator"}
	for name, vendor := range map[string]adapter.NativeHooks{"codex": codex.Hooks{}, "claude": claude.Hooks{}, "agy": agy.Hooks{}} {
		t.Run(name, func(t *testing.T) {
			for _, model := range []string{"", "vendor/model-v1"} {
				spec.Model = model
				managed, err := vendor.Configure(spec)
				if err != nil {
					t.Fatal(err)
				}
				flag, value := "--model", model
				if name == "codex" {
					flag, value = "-c", "model=\""+model+"\""
				}
				found := false
				for i := 0; i+1 < len(managed.Args); i++ {
					if managed.Args[i] == flag && managed.Args[i+1] == value {
						found = true
					}
				}
				if found != (model != "") {
					t.Fatalf("model=%q args=%q", model, managed.Args)
				}
				if slices.Contains(managed.FinalArgs, value) {
					t.Fatal("model must precede FinalArgs")
				}
			}
		})
	}
}
