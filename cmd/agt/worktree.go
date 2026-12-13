package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"

	"agent-teams/internal/hub"
	"agent-teams/internal/tmux"
)

// Removing a clean worktree retains its branch and never stops a live role.
func (a *app) worktree(ctx context.Context, args []string) error {
	if len(args) == 0 || args[0] != "remove" {
		return errors.New("usage: agt worktree remove --role ID")
	}
	flags := flag.NewFlagSet("worktree remove", flag.ContinueOnError)
	roleID := flags.Int64("role", 0, "role ID")
	if err := parse(flags, args[1:]); err != nil {
		return err
	}
	if *roleID <= 0 {
		return errors.New("--role is required")
	}
	lock, err := lockLifecycle(ctx, a.lifecycleLock())
	if err != nil {
		return err
	}
	defer lock.Close()
	var ws hub.Workspace
	if err := a.client.call(ctx, http.MethodGet, a.base(), nil, &ws); err != nil {
		return err
	}
	var current currentInstance
	if err := a.client.call(ctx, http.MethodGet, instancePath(ws.ID, *roleID)+"/current", nil, &current); err != nil {
		return err
	}
	if current.Launch.Worktree == nil {
		return errors.New("role has no recorded worktree")
	}
	m, err := a.tmux(ws)
	if err != nil {
		return err
	}
	for _, target := range []string{tmux.RoleTarget(ws.ID, *roleID), stageWindow(ws.ID, *roleID, current.Generation), stageWindow(ws.ID, *roleID, current.Generation+1)} {
		pane, err := m.Lookup(ctx, target)
		if err == nil && !pane.Dead {
			return fmt.Errorf("role pane %s is still running", pane.Pane)
		}
		if err != nil && !errors.Is(err, tmux.ErrMissing) {
			return err
		}
	}
	if current.Adapter == "codex" {
		attached, err := a.codexAttachment(ctx, ws.ID, *roleID, current.Generation)
		if err != nil {
			return err
		}
		if attached != nil {
			return errors.New("role's Codex controller is still running")
		}
	}
	return current.Launch.Worktree.Remove(ctx)
}
