package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"path/filepath"
	"strconv"

	"agent-teams/internal/hub"
)

// managedRoleLifecycle invokes only the sibling AGT binary with fixed arguments.
// The request context owns cancellation; lifecycle timeouts stay in the CLI.
func managedRoleLifecycle(hubExecutable, database, socket, tmuxSocket string) hub.RoleLifecycle {
	program := filepath.Join(filepath.Dir(hubExecutable), "agt")
	return func(ctx context.Context, workspace hub.Workspace, role int64, action string, options hub.RoleLifecycleOptions) (string, error) {
		switch action {
		case "spawn", "recycle", "retire":
		default:
			return "", fmt.Errorf("unsupported role lifecycle action %q", action)
		}
		if options.Resume && action != "recycle" {
			return "", fmt.Errorf("resume is only valid for recycle")
		}
		var config struct {
			Path string `json:"config_path"`
		}
		if len(workspace.Config) > 0 {
			if err := json.Unmarshal(workspace.Config, &config); err != nil {
				return "", err
			}
		}
		args := []string{"--db", database, "--socket", socket}
		if tmuxSocket != "" {
			args = append(args, "--tmux-socket", tmuxSocket)
		}
		if config.Path != "" {
			args = append(args, "--config", config.Path)
		}
		args = append(args, "--workspace", strconv.FormatInt(workspace.ID, 10), action, "--role", strconv.FormatInt(role, 10))
		if options.Resume {
			args = append(args, "--resume")
		}
		output, err := exec.CommandContext(ctx, program, args...).CombinedOutput()
		return string(output), err
	}
}
