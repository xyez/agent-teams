package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"agent-teams/internal/hub"
	"agent-teams/internal/tmux"
)

func (a *app) retireRole(ctx context.Context, m *tmux.Manager, ws hub.Workspace, role hub.Role, confirmed bool) error {
	return a.retireRoleMode(ctx, m, ws, role, confirmed, false)
}

func (a *app) retireRoleMode(ctx context.Context, m *tmux.Manager, ws hub.Workspace, role hub.Role, confirmed, resume bool) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	path := instancePath(ws.ID, role.ID)
	candidate, err := m.Lookup(ctx, stageWindow(ws.ID, role.ID, role.CurrentGeneration+1))
	if err != nil && !errors.Is(err, tmux.ErrMissing) {
		return err
	}
	if err == nil && !candidate.Dead {
		return errors.New("live candidate must be completed or cleared before retire (409)")
	}
	candidateController, err := a.codexAttachment(ctx, ws.ID, role.ID, role.CurrentGeneration+1)
	if err != nil {
		return err
	}
	if candidateController != nil {
		return errors.New("live candidate controller must be completed or cleared before retire (409)")
	}
	if role.CurrentGeneration == 0 {
		if _, err := m.Lookup(ctx, tmux.RoleTarget(ws.ID, role.ID)); !errors.Is(err, tmux.ErrMissing) {
			return errors.New("role has an unregistered pane; inspect doctor before retire")
		}
		return nil
	}
	var current currentInstance
	if err := a.client.call(ctx, http.MethodGet, path+"/current", nil, &current); err != nil {
		return err
	}
	if current.Generation != role.CurrentGeneration {
		return errors.New("role generation changed before retire")
	}
	var adopted hub.AdoptedProcess
	if err := json.Unmarshal(current.Process, &adopted); err != nil {
		return err
	}
	if adopted.Adopted {
		return errors.New("adopted native sessions cannot be retired; close them in their native terminal")
	}
	target := tmux.RoleTarget(ws.ID, role.ID)
	pane, err := m.Lookup(ctx, target)
	if err == nil && pane.Generation != tmux.GenerationBinding(ws.ID, role.ID, current.Generation) {
		return errors.New("promotion is unfinished with a previous owner pane; complete recovery before retire")
	}
	if errors.Is(err, tmux.ErrMissing) {
		target = stageWindow(ws.ID, role.ID, current.Generation)
		pane, err = m.Lookup(ctx, target)
		if err == nil && current.Generation > 1 {
			previous, probeErr := a.codexAttachment(ctx, ws.ID, role.ID, current.Generation-1)
			if probeErr != nil {
				return probeErr
			}
			if previous != nil {
				return errors.New("promotion has a previous controller; complete recovery before retire")
			}
		}
	}
	if err != nil && !errors.Is(err, tmux.ErrMissing) {
		return err
	}
	present := err == nil
	if present && (pane.ServerPID == "" || pane.PID == "" || pane.Pane != current.Pane || pane.Generation != tmux.GenerationBinding(ws.ID, role.ID, current.Generation) || pane.Adopted) {
		return errors.New("retire pane does not match registered owner/generation")
	}
	var attached *codexAttachment
	if current.Adapter == "codex" {
		attached, err = a.codexAttachment(ctx, ws.ID, role.ID, current.Generation)
		if err != nil {
			return err
		}
		if resume && attached == nil && present && !pane.Dead && current.Status != "offline" {
			return errors.New("Codex controller is unreachable while the previous TUI is alive; close that TUI before retrying")
		}
		if resume && attached != nil && !codexCanRecycle(attached.Status, confirmed && current.Status == "unknown") {
			return fmt.Errorf("resume requires idle or confirmed unknown Codex controller (current: %s)", attached.Status)
		}
		if !resume && !confirmed && attached != nil && attached.Status != "idle" && current.Status != "draining" {
			return fmt.Errorf("retire requires idle Codex controller (current: %s)", attached.Status)
		}
	}
	body := map[string]any{"generation": current.Generation, "pane": current.Pane, "confirm_stopped": confirmed}
	if current.Status == "offline" && (!present || pane.Dead) && attached == nil {
		if present && !resume {
			if err := m.StopPane(ctx, target, pane); err != nil {
				return err
			}
		}
		return a.client.call(ctx, http.MethodPost, path+"/retired", body, nil)
	}
	if resume {
		body["resume"] = true
	}
	if err := a.client.call(ctx, http.MethodPost, path+"/retire", body, nil); err != nil {
		return err
	}
	// A failure after reservation deliberately leaves draining for an explicit retry.
	if present {
		if resume {
			if !pane.Dead {
				if _, err := m.RespawnPane(ctx, target, pane, target, pane.Generation); err != nil {
					return fmt.Errorf("resume stop pending: %w", err)
				}
			}
		} else if err := m.StopPane(ctx, target, pane); err != nil {
			return fmt.Errorf("retirement pending; retry retire: %w", err)
		}
	}
	if current.Adapter == "codex" {
		if err := a.stopCodex(ctx, ws.ID, role.ID, current.Generation); err != nil {
			return fmt.Errorf("retirement pending; retry retire: %w", err)
		}
	}
	if err := a.client.call(ctx, http.MethodPost, path+"/retired", body, nil); err != nil {
		return err
	}
	_, err = fmt.Fprintf(a.out, "role %s retired (generation %d)\n", role.Name, current.Generation)
	return err
}
