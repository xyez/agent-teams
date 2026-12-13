package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"agent-teams/internal/hub"
	"agent-teams/internal/tmux"
	"golang.org/x/sys/unix"
)

// Down only affects the selected workspace. Other owned panes or responding
// controllers are evidence that the shared Hub must remain available.
func (a *app) stopWorkspace(ctx context.Context, workspace int64) error {
	stop, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	all, live, err := a.downWorkspaces(stop)
	if err != nil {
		return err
	}
	if len(all) == 0 {
		if live {
			return a.shutdownHub(stop)
		}
		return nil
	}
	ws, err := a.downWorkspace(all, workspace)
	if err != nil {
		return err
	}
	m, err := a.tmux(ws, a.stateDir())
	if err != nil {
		return err
	}
	if err := m.Down(stop, ws.ID); err != nil {
		return fmt.Errorf("tmux shutdown: %w", err)
	}
	fmt.Fprintln(a.out, "tmux: stopped")
	if err := a.stopCodexControllers(stop, ws.ID); err != nil {
		return fmt.Errorf("Codex controller shutdown: %w", err)
	}
	fmt.Fprintln(a.out, "Codex controllers: stopped")
	if !live {
		fmt.Fprintln(a.out, "hub: already stopped")
		return nil
	}
	active, err := a.otherWorkspaceActive(stop, all, ws.ID)
	if err != nil {
		return err
	}
	if active {
		fmt.Fprintln(a.out, "hub: retained for another running workspace")
		return nil
	}
	return a.shutdownHub(stop)
}

func (a *app) downWorkspaces(ctx context.Context) ([]hub.Workspace, bool, error) {
	err := a.checkHub(ctx)
	if err == nil {
		var all []hub.Workspace
		err = a.client.call(ctx, http.MethodGet, "/v1/workspaces", nil, &all)
		return all, true, err
	}
	if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, unix.ECONNREFUSED) {
		return nil, false, err
	}
	if _, err := os.Stat(a.db); errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	} else if err != nil {
		return nil, false, err
	}
	// Never create or migrate a database merely to stop an offline workspace.
	uri := url.URL{Scheme: "file", Path: a.db, RawQuery: "mode=ro"}
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return nil, false, err
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, "SELECT id,key,root_path,config_json,created_at FROM workspaces WHERE deleted_at IS NULL ORDER BY id")
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	var all []hub.Workspace
	for rows.Next() {
		var ws hub.Workspace
		var config string
		if err := rows.Scan(&ws.ID, &ws.Key, &ws.Root, &config, &ws.Created); err != nil {
			return nil, false, err
		}
		ws.Config = json.RawMessage(config)
		all = append(all, ws)
	}
	return all, false, rows.Err()
}

func (a *app) downWorkspace(all []hub.Workspace, id int64) (hub.Workspace, error) {
	if id > 0 {
		for _, ws := range all {
			if ws.ID == id {
				return ws, nil
			}
		}
		return hub.Workspace{}, fmt.Errorf("workspace %d does not exist", id)
	}
	if len(all) == 1 {
		return all[0], nil
	}
	config, err := readWorkspaceConfig(a.config)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return hub.Workspace{}, err
	}
	for _, ws := range all {
		if config.Key != "" && ws.Key == config.Key && ws.Root == config.Root {
			return ws, nil
		}
	}
	return hub.Workspace{}, errors.New("select a workspace with --workspace ID")
}

func (a *app) otherWorkspaceActive(ctx context.Context, all []hub.Workspace, excluded int64) (bool, error) {
	for _, ws := range all {
		if ws.ID == excluded {
			continue
		}
		manager, err := a.tmux(ws, a.stateDir())
		if err != nil {
			return false, err
		}
		windows, err := manager.OverviewWindows(ctx)
		if err != nil {
			return false, err
		}
		for _, binding := range windows {
			if !binding.Dead && binding.Pane != "" && (binding.Generation == tmux.OverviewBinding(ws.ID) || strings.HasPrefix(binding.Generation, fmt.Sprintf("%d/", ws.ID))) {
				return true, nil
			}
		}
	}
	controllers, err := a.codexControllers()
	if err != nil {
		return false, err
	}
	for _, actor := range controllers {
		if actor.WorkspaceID == excluded {
			continue
		}
		attached, err := a.codexAttachment(ctx, actor.WorkspaceID, actor.RoleID, actor.Generation)
		if errors.Is(err, errForeignController) {
			continue
		}
		if err != nil {
			return false, err
		}
		if attached != nil {
			return true, nil
		}
	}
	return false, nil
}
