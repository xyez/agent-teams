package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"agent-teams/internal/hub"
	"agent-teams/internal/tmux"
)

func (a *app) adopt(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("adopt", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	pane := flags.String("pane", "", "existing tmux pane ID")
	roleArg := flags.String("role", "", "workspace role ID or name")
	if err := parse(flags, args); err != nil {
		return err
	}
	if *pane == "" || *roleArg == "" {
		return errors.New("usage: agt adopt --pane %ID --role ID-or-name")
	}

	if err := a.checkHub(ctx); err != nil {
		return err
	}
	if err := a.selectWorkspace(ctx); err != nil {
		return err
	}
	lock, err := lockLifecycle(ctx, a.lifecycleLock())
	if err != nil {
		return err
	}
	defer lock.Close()

	var dashboard hub.Dashboard
	if err := a.client.call(ctx, http.MethodGet, a.base()+"/dashboard", nil, &dashboard); err != nil {
		return err
	}
	entry, err := adoptionRole(dashboard.Roles, *roleArg)
	if err != nil {
		return err
	}
	role := entry.Role
	manager, err := a.tmux(dashboard.Workspace)
	if err != nil {
		return err
	}
	candidate, err := manager.InspectPane(ctx, *pane)
	if err != nil {
		return err
	}
	if candidate.Dead {
		return tmux.ErrDead
	}
	roleKey := tmux.RoleTarget(role.WorkspaceID, role.ID)
	if candidate.Managed {
		var process hub.AdoptedProcess
		if entry.Instance == nil || entry.Instance.Pane != candidate.Pane ||
			json.Unmarshal(entry.Instance.Process, &process) != nil || !process.Adopted ||
			strconv.FormatInt(process.PanePID, 10) != candidate.PID ||
			strconv.FormatInt(process.TmuxServerPID, 10) != candidate.ServerPID {
			return fmt.Errorf("pane %s is already managed", candidate.Pane)
		}
		if binding, err := manager.Lookup(ctx, roleKey); err != nil || binding.Pane != candidate.Pane ||
			binding.Generation != tmux.GenerationBinding(role.WorkspaceID, role.ID, role.CurrentGeneration) {
			return fmt.Errorf("pane %s no longer has the recorded AGT binding", candidate.Pane)
		}
		return a.startAdoptedResident(role, role.CurrentGeneration, candidate.Pane)
	}

	for _, generation := range []int64{role.CurrentGeneration, role.CurrentGeneration + 1} {
		if generation == 0 {
			continue
		}
		name := stageWindow(role.WorkspaceID, role.ID, generation)
		if staged, err := manager.Lookup(ctx, name); err == nil && !staged.Dead {
			return fmt.Errorf("role %s already has a live candidate %s", role.Name, staged.Pane)
		} else if err != nil && !errors.Is(err, tmux.ErrMissing) {
			return err
		}
	}
	adopt := hub.InstanceActivation{}
	if old := entry.Instance; old != nil {
		if old.Pane != "" {
			previous, inspectErr := manager.InspectPane(ctx, old.Pane)
			switch {
			case inspectErr == nil && !previous.Dead:
				return fmt.Errorf("role %s still owns live pane %s", role.Name, old.Pane)
			case inspectErr != nil && !errors.Is(inspectErr, tmux.ErrMissing):
				return inspectErr
			}
		}
		if role.CLI == "codex" {
			attached, err := a.codexAttachment(ctx, role.WorkspaceID, role.ID, role.CurrentGeneration)
			if err != nil {
				return err
			}
			if attached != nil {
				return fmt.Errorf("role %s still has a live Codex controller", role.Name)
			}
		}
		adopt.PreviousPane, adopt.PreviousGone = old.Pane, true
	}
	serverPID, _ := strconv.ParseInt(candidate.ServerPID, 10, 64)
	panePID, _ := strconv.ParseInt(candidate.PID, 10, 64)
	if serverPID < 1 || panePID < 1 || !filepath.IsAbs(candidate.CWD) {
		return errors.New("tmux did not provide a live pane identity and working directory")
	}
	if err := a.ensureAdoptionOverview(ctx, manager, role.WorkspaceID); err != nil {
		return err
	}
	if previous, err := manager.Lookup(ctx, roleKey); err == nil {
		expected := tmux.GenerationBinding(role.WorkspaceID, role.ID, role.CurrentGeneration)
		if !previous.Dead || previous.Pane != adopt.PreviousPane || previous.Generation != expected {
			return fmt.Errorf("role %s already has a conflicting pane %s", role.Name, previous.Pane)
		}
		if err := manager.Remove(ctx, roleKey, previous); err != nil {
			return err
		}
	} else if !errors.Is(err, tmux.ErrMissing) {
		return err
	}
	generation := role.CurrentGeneration + 1
	generationKey := tmux.GenerationBinding(role.WorkspaceID, role.ID, generation)
	owned, err := manager.Adopt(ctx, candidate.Pane, roleKey, generationKey, role.Name, a.socket)
	if err != nil {
		return err
	}
	if owned.PID != candidate.PID || owned.Pane != candidate.Pane {
		return errors.Join(errors.New("native pane changed while adopting"), manager.Unadopt(ctx, roleKey, owned))
	}
	process, _ := json.Marshal(hub.AdoptedProcess{Adopted: true, TmuxServerPID: serverPID, PanePID: panePID})
	input := struct {
		hub.InstanceSpec
		Generation int64                  `json:"generation"`
		Activation hub.InstanceActivation `json:"activation"`
	}{hub.InstanceSpec{Pane: owned.Pane, Adapter: role.CLI, Process: process, Launch: hub.LaunchContext{CWD: candidate.CWD}}, role.CurrentGeneration, adopt}

	path := instancePath(role.WorkspaceID, role.ID)
	if err := a.client.call(ctx, http.MethodPost, path+"/adopt", input, nil); err != nil {
		// The response can be lost after the transaction commits. Undo only
		// after Hub proves that this role is still at its previous generation.
		check, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		var recorded hub.Role
		rolePath := fmt.Sprintf("/v1/workspaces/%d/roles/%d", role.WorkspaceID, role.ID)
		if readErr := a.client.call(check, http.MethodGet, rolePath, nil, &recorded); readErr != nil {
			return fmt.Errorf("adoption outcome unknown for %s: %w", owned.Pane, errors.Join(err, readErr))
		}
		if recorded.CurrentGeneration == role.CurrentGeneration {
			return errors.Join(err, manager.Unadopt(check, roleKey, owned))
		}
		var current hub.CurrentInstance
		if readErr := a.client.call(check, http.MethodGet, path+"/current", nil, &current); readErr != nil ||
			current.Generation != generation || current.Pane != owned.Pane {
			return fmt.Errorf("adoption outcome unknown for %s: %w", owned.Pane, errors.Join(err, readErr))
		}
	}
	return a.startAdoptedResident(role, generation, owned.Pane)
}

func adoptionRole(entries []hub.DashboardRole, requested string) (hub.DashboardRole, error) {
	roleID, err := strconv.ParseInt(requested, 10, 64)
	for _, entry := range entries {
		if (err == nil && entry.Role.ID == roleID) || (err != nil && entry.Role.Name == requested) {
			return entry, nil
		}
	}
	return hub.DashboardRole{}, fmt.Errorf("role %q is not registered in the selected workspace", requested)
}

func (a *app) ensureAdoptionOverview(ctx context.Context, manager *tmux.Manager, workspace int64) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	top := append([]string{exe}, a.runtimeArgs(workspace)...)
	top = append(top, "top")
	_, err = manager.EnsureGeneration(ctx, "top", tmux.OverviewBinding(workspace), top...)
	return err
}

func (a *app) startAdoptedResident(role hub.Role, generation int64, pane string) error {
	if err := a.launchAdoptedResident(role, generation); err != nil {
		return fmt.Errorf("pane %s adopted, but observer launch failed: %w", pane, err)
	}
	_, err := fmt.Fprintf(a.out, "adopted %s as %s generation %d\n", pane, role.Name, generation)
	return err
}

func (a *app) launchAdoptedResident(role hub.Role, generation int64) error {
	dir := a.instanceDir(role.WorkspaceID, role.ID, generation)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	command, err := a.roleCommand(role.WorkspaceID, role.ID, generation, "run-adopted")
	if err != nil {
		return err
	}
	_, err = startDetached(filepath.Join(dir, "runtime.log"), command)
	return err
}
