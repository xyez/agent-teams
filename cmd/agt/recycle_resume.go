package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"

	"agent-teams/internal/adapter"
	"agent-teams/internal/hub"
	"agent-teams/internal/tmux"
)

func resumeSessionFor(role hub.Role, desired *roleConfig, current currentInstance) (string, error) {
	cli := role.CLI
	if desired != nil {
		cli = desired.CLI
	}
	if role.CurrentGeneration == 0 || current.Generation != role.CurrentGeneration || current.CLISession == "" {
		return "", errors.New("resume requires a current native instance with a session ID")
	}
	if nativeHooks(cli) == nil || cli != current.Adapter {
		return "", errors.New("resume requires the effective CLI to match the current adapter")
	}
	var process hub.AdoptedProcess
	if err := json.Unmarshal(current.Process, &process); err != nil {
		return "", err
	}
	if process.Adopted {
		return "", errors.New("adopted native sessions cannot be resumed by recycling")
	}
	return current.CLISession, nil
}

func validateResumedSession(expected, actual string) error {
	if expected != "" && expected != actual {
		return fmt.Errorf("resumed native session mismatch: expected %q, got %q", expected, actual)
	}
	return nil
}

func (a *app) recycleResume(ctx context.Context, m *tmux.Manager, ws hub.Workspace, role hub.Role, desired *roleConfig, confirmed bool) error {
	var current currentInstance
	if role.CurrentGeneration == 0 {
		return errors.New("resume requires an existing native instance")
	}
	if err := a.client.call(ctx, http.MethodGet, instancePath(ws.ID, role.ID)+"/current", nil, &current); err != nil {
		return err
	}
	session, err := resumeSessionFor(role, desired, current)
	if err != nil {
		return err
	}
	pending := false
	if current.Status == "offline" {
		candidate, err := m.Lookup(ctx, stageWindow(ws.ID, role.ID, role.CurrentGeneration+1))
		if err != nil && !errors.Is(err, tmux.ErrMissing) {
			return err
		}
		if err == nil && !candidate.Dead {
			binding := adapter.Binding{WorkspaceID: ws.ID, RoleID: role.ID, Generation: role.CurrentGeneration + 1, Socket: a.socket}
			files, err := filepath.Glob(filepath.Join(a.instanceDir(ws.ID, role.ID, binding.Generation), stagePattern))
			if err != nil {
				return err
			}
			if len(files) == 1 && candidate.Generation == tmux.GenerationBinding(ws.ID, role.ID, binding.Generation) {
				stage, err := readStage(files[0], binding)
				if err != nil {
					return err
				}
				pending = stage.Launch.ResumeSession == session
			}
			if pending {
				// A pending replacement may continue only after the previous native owner
				// is demonstrably gone. Do not run retire over its live candidate.
				old, err := m.Lookup(ctx, tmux.RoleTarget(ws.ID, role.ID))
				if err != nil && !errors.Is(err, tmux.ErrMissing) {
					return err
				}
				if err == nil && !old.Dead {
					return errors.New("previous native pane is still alive during resume recovery")
				}
				attached, err := a.codexAttachment(ctx, ws.ID, role.ID, current.Generation)
				if err != nil {
					return err
				}
				if attached != nil {
					return errors.New("previous native controller is still alive during resume recovery")
				}
			}
		}
	}
	if !pending {
		if err := a.retireRoleMode(ctx, m, ws, role, confirmed, true); err != nil {
			return err
		}
	}
	return a.ensureRoleModeResume(ctx, m, ws, role, desired, true, confirmed, false, session)
}
