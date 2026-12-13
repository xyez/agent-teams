package codex

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"agent-teams/internal/adapter"
)

func TestManagedAccountRunUsesEffectiveHomeWithoutEditingTOML(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "real")
	account := filepath.Join(home, ".codex-accounts")
	managed := filepath.Join(base, "managed")
	run := filepath.Join(account, "instances", "sample", "dev", "runs", "run.fake", "home")
	for _, dir := range []string{home, run, managed} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	files := map[string]string{
		filepath.Join(run, "config.toml"): "[mcp_servers.agt]\ncommand = \"existing\"\n",
		filepath.Join(run, "hooks.json"):  `{"hooks":{"SessionStart":[]}}`,
		filepath.Join(base, "wrapper"): `#!/bin/sh
set -eu
layout="$CODEX_ACCOUNTS_ROOT/.layout-version"
default_account="$CODEX_ACCOUNTS_ROOT/.default-account"
case "$1 $2" in
    "account run") test "$3" = sample; shift 3 ;;
    "account --") shift 2 ;;
    *) exit 5 ;;
esac
export CODEX_HOME="$CODEX_ACCOUNTS_ROOT/instances/sample/dev/runs/run.fake/home"
exec "$CX_CODEX_BIN" "$@"
`,
		filepath.Join(base, "native"): `#!/bin/sh
set -eu
test -f "$CODEX_HOME/config.toml"
printf '%s\n' "$@"
`,
	}
	for path, data := range files {
		if err := os.WriteFile(path, []byte(data), 0700); err != nil {
			t.Fatal(err)
		}
	}
	args := []string{"account", "run", "sample"}
	wrapper := filepath.Join(base, "wrapper")
	binding := adapter.Binding{WorkspaceID: 1, RoleID: 2, Generation: 3, Socket: filepath.Join(base, "hub.sock")}
	baseEnv := []string{"CODEX_ACCOUNTS_ROOT=", "CX_CODEX_BIN=" + filepath.Join(base, "native"), "CODEX_HOME=" + managed}
	launch, err := (Hooks{}).Configure(adapter.LaunchSpec{ToolProfile: "orchestrator", Binding: binding,
		ConfigDir: managed, WorkspaceDir: home, HookProgram: "/managed/agt", HookArgs: []string{"hook"}, MCPProgram: "/managed/agt-mcp"})
	if err != nil {
		t.Fatal(err)
	}
	args, env, err := ManagedAccountLaunch(wrapper, args, baseEnv, managed, launch.Args, launch.FinalArgs)
	if err != nil {
		t.Fatal(err)
	}
	native := filepath.Join(base, "native")
	pathEnv := []string{"CODEX_HOME=" + run, "CODEX_SQLITE_HOME=" + filepath.Join(account, "shared")}
	defaultArgs, defaultEnv, err := ManagedAccountLaunch(wrapper, nil, baseEnv, managed, launch.Args, launch.FinalArgs)
	if err != nil || !slices.Equal(defaultArgs, []string{"account", "--"}) {
		t.Fatalf("default wrapper launch: %v %v", defaultArgs, err)
	}
	for _, fixture := range []struct {
		args, env, want []string
	}{
		{[]string{"--profile", "sample"}, []string{"CODEX_ACCOUNTS_ROOT=", "CX_CODEX_BIN=" + native}, []string{"--profile", "sample"}},
		{append(defaultArgs, "--profile", "sample"), defaultEnv, []string{"--profile", "sample"}},
		{[]string{"account", "run", "sample", "--env", "dev", "--", "--profile", "sample"}, env, []string{"--profile", "sample"}},
	} {
		server := Command{Executable: wrapper, Args: fixture.args, Env: fixture.env}
		tui, err := accountAttachment(server, Command{Executable: wrapper, Args: fixture.args}, run)
		if err != nil || tui.Executable != native || !slices.Equal(tui.Args, fixture.want) || !slices.Equal(tui.Env, pathEnv) {
			t.Fatalf("incorrect attachment to selected run home: %+v, %v", tui, err)
		}
	}

	directArgs, directEnv, err := ManagedAccountLaunch(native, []string{"direct"}, baseEnv, managed, launch.Args, launch.FinalArgs)
	if err != nil || !slices.Equal(directArgs, []string{"direct"}) || !slices.Equal(directEnv, baseEnv) {
		t.Fatalf("native executable was treated as the wrapper: %v %v", directArgs, err)
	}
	for _, mode := range []struct {
		args, env []string
	}{{args, env}, {defaultArgs, defaultEnv}} {
		suffix := []string{"-c", `sandbox_mode="danger-full-access"`, "app-server", "--listen", "ws://127.0.0.1:41"}
		cmd := exec.Command(wrapper, append(append([]string(nil), mode.args...), suffix...)...)
		cmd.Env = append(os.Environ(), mode.env...)
		result, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("wrapper failed: %v %s", err, result)
		}
		if !strings.HasSuffix(string(result), "-c\nsandbox_mode=\"read-only\"\n") {
			t.Fatalf("restriction is not final: %s", result)
		}
		if strings.Contains(string(result), "features.hooks") || strings.Contains(string(result), "hooks.") {
			t.Fatalf("unexpected managed command hooks in native args: %s", result)
		}
		for _, want := range []string{"mcp_servers.agt={command=\"/managed/agt-mcp\"", "AGT_GENERATION=\"3\"", strings.Join(suffix, "\n")} {
			if !strings.Contains(string(result), want) {
				t.Errorf("missing %q in native args %s", want, result)
			}
		}
	}
	for _, pair := range [][2]string{{filepath.Join(run, "config.toml"), filepath.Join(run, "config.toml")}, {filepath.Join(run, "hooks.json"), filepath.Join(run, "hooks.json")}} {
		data, err := os.ReadFile(pair[0])
		if err != nil || string(data) != files[pair[1]] {
			t.Fatalf("effective config %s: %s %v", pair[0], data, err)
		}
	}
}
