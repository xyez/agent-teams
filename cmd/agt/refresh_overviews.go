package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"

	"agent-teams/internal/hub"
)

// refreshOverviews is an internal upgrade step, separate from restart-hub.
func (a *app) refreshOverviews(ctx context.Context, args []string) error {
	if len(args) != 0 {
		return errors.New("usage: agt refresh-overviews")
	}
	lock, err := lockLifecycle(ctx, a.lifecycleLock())
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := a.checkHub(ctx); err != nil {
		return err
	}
	var workspaces []hub.Workspace
	if err := a.client.call(ctx, http.MethodGet, "/v1/workspaces", nil, &workspaces); err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	var failures []error
	for _, workspace := range workspaces {
		manager, err := a.tmux(workspace)
		if err == nil {
			argv := append([]string{exe}, a.runtimeArgs(workspace.ID)...)
			refreshed, refreshErr := manager.RefreshOverview(ctx, workspace.ID, append(argv, "top")...)
			err = refreshErr
			if refreshed {
				fmt.Fprintf(a.out, "workspace %d overview refreshed\n", workspace.ID)
			}
		}
		if err != nil {
			failures = append(failures, fmt.Errorf("workspace %d overview: %w", workspace.ID, err))
		}
	}
	return errors.Join(failures...)
}
