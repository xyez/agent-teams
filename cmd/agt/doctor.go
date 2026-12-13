package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"

	"agent-teams/internal/adapter"
	"agent-teams/internal/doctor"
	"agent-teams/internal/hub"
	"agent-teams/internal/policy"
)

func (a *app) doctor(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("doctor", flag.ContinueOnError)
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("usage: agt doctor")
	}

	checks := doctor.Database(ctx, a.db)
	var health doctor.Health
	healthErr := a.client.call(ctx, http.MethodGet, "/healthz", nil, &health)
	checks = append(checks, doctor.Hub(a.db, a.socket, health, healthErr)...)

	var dashboard hub.Dashboard
	dashboardErr := healthErr
	if dashboardErr == nil {
		dashboardErr = a.selectWorkspace(ctx)
	}
	if dashboardErr == nil {
		dashboardErr = a.client.call(ctx, http.MethodGet, a.base()+"/dashboard", nil, &dashboard)
	}
	standby := make(map[int64]bool)
	if dashboardErr == nil {
		for id, target := range a.overviewRoles(ctx, dashboard) {
			standby[id] = target.standby
		}
	}
	persistedRoles := make(map[int64]roleConfig, len(dashboard.Roles))
	for _, entry := range dashboard.Roles {
		role := entry.Role
		var persisted roleConfig
		if err := json.Unmarshal(role.Policy, &persisted); err != nil {
			checks = append(checks, doctor.Check{Name: "workspace.role." + role.Name, Status: doctor.Fail, Detail: err.Error(), Action: "Correct the persisted role policy."})
			continue
		}
		if _, err := persisted.OnDemand(); err != nil {
			checks = append(checks, doctor.Check{Name: "workspace.role." + role.Name, Status: doctor.Fail, Detail: err.Error()})
		}
		persistedRoles[role.ID] = persisted
	}
	if dashboardErr == nil {
		checks = append(checks, doctor.Tmux(ctx, a.tmuxSocket, a.db, dashboard, standby)...)
		for _, entry := range dashboard.Roles {
			if standby[entry.Role.ID] {
				continue
			}
			if entry.Instance == nil {
				checks = append(checks, doctor.Capabilities(entry.Role.Name, entry.Role.CLI, nil)...)
				continue
			}
			dir := a.instanceDir(entry.Role.WorkspaceID, entry.Role.ID, entry.Instance.Generation)
			launch := entry.Instance.Launch
			cwd := launch.CWD
			if cwd == "" {
				cwd = dashboard.Workspace.Root
			}
			if entry.Role.CLI == "agy" {
				cfg := persistedRoles[entry.Role.ID]
				checks = append(checks, doctor.AGYHooks(entry.Role.Name, dir, cwd, cfg.Env["HOME"], launchPolicyPath(launch)))
			} else {
				checks = append(checks, doctor.Hooks(entry.Role.Name, entry.Role.CLI, dir, cwd))
			}
			expected, _, policyErr := policy.LoadForRole(dashboard.Workspace.Root, dashboard.Workspace.Config, entry.Role.Policy)
			if launch.Policy != nil || expected != nil || policyErr != nil {
				check := doctor.Check{Name: "policy." + entry.Role.Name, Status: doctor.OK}
				switch {
				case policyErr != nil:
					check.Status, check.Detail = doctor.Fail, policyErr.Error()
				case launch.Policy == nil:
					check.Status, check.Detail = doctor.Fail, "active generation has no managed policy"
				default:
					err := launch.Policy.Verify()
					if err != nil {
						check.Status, check.Detail = doctor.Fail, err.Error()
					} else if expected == nil || launch.Policy.SHA256 != expected.SHA256 {
						check.Status, check.Detail = doctor.Fail, "workspace policy differs from "+launch.Policy.Entry
					} else {
						check.Detail = launch.Policy.Entry + " " + launch.Policy.SHA256
					}
				}
				if check.Status == doctor.Fail {
					check.Action = fmt.Sprintf("Run agt recycle --role %d to apply the current workspace policy.", entry.Role.ID)
				}
				checks = append(checks, check)
			}
			if launch.Worktree != nil {
				check := doctor.Check{Name: "worktree." + entry.Role.Name, Status: doctor.OK, Detail: cwd + " (" + launch.Worktree.Branch + ")"}
				if err := launch.Worktree.Verify(ctx); err != nil {
					check.Status, check.Detail = doctor.Fail, err.Error()
				}
				checks = append(checks, check)
			}
			checks = append(checks, doctor.Capabilities(entry.Role.Name, entry.Role.CLI, entry.Instance.Capabilities)...)
		}
	} else {
		checks = append(checks, doctor.Check{Name: "workspace", Status: doctor.Fail, Detail: dashboardErr.Error(), Action: "Run agt up with the intended workspace configuration, then rerun agt doctor."})
	}

	config, err := readWorkspaceConfig(a.config)
	if err != nil && !(dashboardErr == nil && errors.Is(err, os.ErrNotExist)) {
		checks = append(checks, doctor.Check{Name: "workspace.config", Status: doctor.Fail, Detail: err.Error(), Action: "Correct the workspace configuration path or JSON."})
	}
	programs := make(map[string]doctor.Program)
	for _, role := range config.Roles {
		programs[role.Name] = doctor.Program{Name: role.Program, Args: role.Args, Env: role.Env, Vendor: role.CLI, Role: role.Name}
	}
	for _, entry := range dashboard.Roles {
		role := entry.Role
		persisted, ok := persistedRoles[role.ID]
		if !ok {
			continue
		}
		program := doctor.Program{Name: persisted.Program, Args: persisted.Args, Env: persisted.Env, Vendor: role.CLI, Role: role.Name}
		if role.CLI == "codex" && entry.Instance != nil {
			var capabilities []adapter.Capability
			if json.Unmarshal(entry.Instance.Capabilities, &capabilities) == nil && len(capabilities) != 0 {
				program.ObservedVersion = capabilities[0].Version
			}
		}
		if standby[role.ID] {
			delete(programs, role.Name)
			continue
		}
		programs[role.Name] = program
	}
	checks = append(checks, doctor.Programs(ctx, programs)...)

	for _, check := range checks {
		fmt.Fprintf(a.out, "[%s] %s  %s\n", check.Status, terminalText(check.Name), terminalText(check.Detail))
		if check.Action != "" {
			fmt.Fprintf(a.out, "  %s\n", terminalText(check.Action))
		}
	}
	for _, check := range checks {
		if check.Status == doctor.Fail {
			return errors.New("doctor found problems")
		}
	}
	return nil
}
