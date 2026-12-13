package agy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"agent-teams/internal/adapter"
	"golang.org/x/sys/unix"
)

// InstallRegistry installs the shared, environment-bound AGT integration.
// It serializes cooperating installers and retains other native registrations.
func InstallRegistry(home, hookProgram, mcpProgram string) error {
	if home == "" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil {
			return err
		}
	}
	dir := filepath.Join(home, ".gemini", "config")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	lock, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
		return err
	}

	hookPath, err := registryPath(filepath.Join(dir, "hooks.json"))
	if err != nil {
		return err
	}
	mcpPath, err := registryPath(filepath.Join(dir, "mcp_config.json"))
	if err != nil {
		return err
	}
	hookConfig, hookBytes, hookMode, err := readRegistry(hookPath)
	if err != nil {
		return err
	}
	mcpConfig, mcpBytes, mcpMode, err := readRegistry(mcpPath)
	if err != nil {
		return err
	}
	servers, err := registryObject(mcpConfig["mcpServers"])
	if err != nil {
		return fmt.Errorf("read AGY MCP servers from %s: %w", mcpPath, err)
	}

	hooks := make(map[string]any)
	spec := adapter.LaunchSpec{HookProgram: hookProgram, HookArgs: []string{"hook"}}
	for _, event := range []string{"SessionStart", "PreInvocation", "PostInvocation", "Stop", "PreToolUse", "PostToolUse"} {
		command := map[string]string{"type": "command", "command": adapter.HookCommand(spec, "agy", event)}
		if event == "PreToolUse" || event == "PostToolUse" {
			group := map[string]any{"hooks": []any{command}}
			if event == "PreToolUse" {
				group["matcher"] = "^call_mcp_tool$"
			}
			hooks[event] = []any{group}
		} else {
			hooks[event] = []any{command}
		}
	}
	hookConfig[adapter.MCPServerName] = adapter.ManagedJSON(hooks)
	servers[adapter.MCPServerName] = adapter.ManagedJSON(map[string]any{"command": mcpProgram, "args": []string{"--optional-binding"}})
	mcpConfig["mcpServers"] = adapter.ManagedJSON(servers)

	// Validate and stage both files before replacing either registry.
	hookTemp, err := stageRegistry(hookPath, hookConfig, hookBytes, hookMode)
	if err != nil {
		return err
	}
	defer os.Remove(hookTemp)
	mcpTemp, err := stageRegistry(mcpPath, mcpConfig, mcpBytes, mcpMode)
	if err != nil {
		return err
	}
	defer os.Remove(mcpTemp)
	if hookTemp != "" {
		if err := os.Rename(hookTemp, hookPath); err != nil {
			return err
		}
	}
	if mcpTemp != "" {
		return os.Rename(mcpTemp, mcpPath)
	}
	return nil
}

func registryObject(raw []byte) (map[string]json.RawMessage, error) {
	var values map[string]json.RawMessage
	if len(bytes.TrimSpace(raw)) != 0 {
		if err := json.Unmarshal(raw, &values); err != nil {
			return nil, err
		}
	}
	if values == nil {
		values = make(map[string]json.RawMessage)
	}
	return values, nil
}

func registryPath(path string) (string, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return path, nil
	}
	if err != nil {
		return "", err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return filepath.EvalSymlinks(path)
	}
	return path, nil
}

func readRegistry(path string) (map[string]json.RawMessage, []byte, fs.FileMode, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return make(map[string]json.RawMessage), nil, 0600, nil
	}
	if err != nil {
		return nil, nil, 0, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, nil, 0, err
	}
	values, err := registryObject(raw)
	if err != nil {
		return nil, nil, 0, fmt.Errorf("read AGY registry %s: %w", path, err)
	}
	return values, raw, info.Mode().Perm(), nil
}

func stageRegistry(path string, values map[string]json.RawMessage, original []byte, mode fs.FileMode) (string, error) {
	data, err := json.MarshalIndent(values, "", "  ")
	if err != nil {
		return "", err
	}
	data = append(data, '\n')
	if bytes.Equal(data, original) {
		return "", nil
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".agt-registry-*")
	if err != nil {
		return "", err
	}
	_, writeErr := f.Write(data)
	if err := errors.Join(writeErr, f.Chmod(mode), f.Close()); err != nil {
		_ = os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}
