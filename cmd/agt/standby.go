package main

import (
	"context"
	"encoding/json"
	"strings"

	"agent-teams/internal/hub"
	"agent-teams/internal/policy"
	"agent-teams/internal/tmux"
)

// standbyRole uses the caller's single tmux snapshot. A malformed/ambiguous or
// live binding is not standby, even when SQLite says offline.
func (a *app) standbyRole(ctx context.Context, entry hub.DashboardRole, manager *tmux.Manager, windows map[string]tmux.Binding) bool {
	var scheduling policy.Role
	if json.Unmarshal(entry.Role.Policy, &scheduling) != nil {
		return false
	}
	demand, err := scheduling.OnDemand()
	if err != nil || !demand || entry.Instance != nil && entry.Instance.Status != "offline" && entry.Instance.Status != "" {
		return false
	}
	target := tmux.RoleTarget(entry.Role.WorkspaceID, entry.Role.ID)
	for name, pane := range windows {
		if name == target || strings.HasPrefix(name, target+"-g") {
			if pane.Window == "" || !pane.Dead {
				return false
			}
			if name == target && (entry.Instance == nil || pane.Pane != entry.Instance.Pane || pane.Generation != tmux.GenerationBinding(entry.Role.WorkspaceID, entry.Role.ID, entry.Role.CurrentGeneration)) {
				return false
			}
		}
	}

	generations := []int64{entry.Role.CurrentGeneration + 1}
	if entry.Instance != nil && entry.Instance.Adapter == "codex" && entry.Role.CurrentGeneration > 0 {
		generations = append(generations, entry.Role.CurrentGeneration)
	}
	for _, generation := range generations {
		attached, err := a.codexAttachment(ctx, entry.Role.WorkspaceID, entry.Role.ID, generation)
		if err != nil || attached != nil {
			return false
		}
	}
	return true
}
