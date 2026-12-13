package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"agent-teams/internal/adapter"
	"agent-teams/internal/adapter/agy"
	"agent-teams/internal/adapter/claude"
	"agent-teams/internal/adapter/codex"
	"agent-teams/internal/hub"
	"agent-teams/internal/policy"
	"agent-teams/internal/tmux"
	"agent-teams/internal/worktree"
	"golang.org/x/sys/unix"
)

const startupBudget = 20 * time.Second

type workspaceConfig struct {
	Profile             string       `json:"profile,omitempty"`
	Key                 string       `json:"key"`
	Root                string       `json:"root_path"`
	Roles               []roleConfig `json:"roles"`
	PolicyFiles         []string     `json:"policy_files,omitempty"`
	OptionalPolicyFiles []string     `json:"optional_policy_files,omitempty"`
	TmuxSession         string       `json:"tmux_session,omitempty"`
}

type roleConfig struct {
	policy.Role
	Name                string            `json:"name"`
	CLI                 string            `json:"cli"`
	Duties              string            `json:"duties,omitempty"`
	Program             string            `json:"program,omitempty"`
	Args                []string          `json:"args,omitempty"`
	Env                 map[string]string `json:"env,omitempty"`
	Subscriptions       json.RawMessage   `json:"subscriptions,omitempty"`
	CodexNativeResponse bool              `json:"codex_allow_native_responses,omitempty"`
}

type currentInstance struct {
	hub.InstanceSpec
	Generation int64 `json:"generation"`
}

func readWorkspaceConfig(path string) (workspaceConfig, error) {
	var config workspaceConfig
	if path == "" {
		return config, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return config, err
	}
	defer f.Close()
	decoder := json.NewDecoder(f)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&config); err != nil {
		return config, err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return config, errors.New("expected a single workspace configuration object")
	}
	if config.Key == "" || !filepath.IsAbs(config.Root) {
		return config, errors.New("workspace config requires a key and an absolute root_path")
	}
	if _, err := tmux.SessionName(config.TmuxSession); err != nil {
		return config, err
	}
	seen := make(map[string]bool, len(config.Roles))
	for i, role := range config.Roles {
		if role.Name == "" || seen[role.Name] || nativeHooks(role.CLI) == nil {
			return config, fmt.Errorf("role %q must be unique and use claude, agy, or codex", role.Name)
		}
		pools, err := policy.NormalizePools(role.Pools)
		if err != nil {
			return config, fmt.Errorf("role %s: %w", role.Name, err)
		}
		config.Roles[i].Pools = pools
		if err := role.ValidateModel(); err != nil {
			return config, fmt.Errorf("role %s: %w", role.Name, err)
		}
		if err := role.ValidateToolProfile(); err != nil {
			return config, fmt.Errorf("role %s: %w", role.Name, err)
		}
		if _, err := role.OnDemand(); err != nil {
			return config, fmt.Errorf("role %s: %w", role.Name, err)
		}
		seen[role.Name] = true
	}
	return config, nil
}

func nativeHooks(vendor string) adapter.NativeHooks {
	switch vendor {
	case "claude":
		return claude.Hooks{}
	case "agy":
		return agy.Hooks{}
	case "codex":
		return codex.Hooks{}
	default:
		return nil
	}
}

func (a *app) instanceDir(workspace, role, generation int64) string {
	return filepath.Join(a.stateDir(), "instances",
		strconv.FormatInt(workspace, 10), strconv.FormatInt(role, 10), strconv.FormatInt(generation, 10))
}

func (a *app) lifecycle(ctx context.Context, command string, args []string) error {
	switch command {
	case "run-role", "run-codex", "run-tui":
		return a.runInstance(ctx, args, command)
	}
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	workspace := a.workspace
	var confirmStopped, resumeSession bool
	var roleSelector string
	if command == "spawn" || command == "retire" || command == "recycle" {
		flags.StringVar(&roleSelector, "role", "", "role ID or name")
		if command == "retire" {
			flags.BoolVar(&confirmStopped, "confirm-stopped", false, "confirm the native client can be stopped")
		}
	}
	if command == "recycle" {
		flags.BoolVar(&resumeSession, "resume", false, "resume the current native session in a new generation")
		flags.Int64Var(&workspace, "workspace", workspace, "workspace ID")
		flags.BoolVar(&confirmStopped, "confirm-stopped", false, "confirm that an unknown Claude, AGY or Codex client is stopped")
	}
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || (command == "spawn" || command == "retire" || command == "recycle") && roleSelector == "" {
		return fmt.Errorf("usage: agt %s", map[string]string{"recycle": "recycle --role ID|NAME [--confirm-stopped] [--resume]", "up": "up", "down": "down", "spawn": "spawn --role ID|NAME", "retire": "retire --role ID|NAME [--confirm-stopped]"}[command])
	}

	if command == "down" {
		if _, err := os.Stat(a.stateDir()); errors.Is(err, os.ErrNotExist) {
			return nil
		}
	}
	paths := []string{a.socket, a.db}
	if a.tmuxSocket != "" {
		paths = append(paths, a.tmuxSocket)
	}
	for _, path := range paths {
		if !filepath.IsAbs(path) {
			return errors.New("database and socket paths must be absolute")
		}
		if command == "up" {
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				return err
			}
		}
	}
	// The lock serializes lifecycle changes for the AGT state database.
	lock, err := lockLifecycle(ctx, a.lifecycleLock())
	if err != nil {
		return err
	}
	defer lock.Close()

	if command == "down" {
		return a.stopWorkspace(ctx, workspace)
	}
	config, err := readWorkspaceConfig(a.config)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if command == "up" {
		if err := a.preflightWorkspace(workspace, config); err != nil {
			return err
		}
		if err := a.ensureHub(ctx); err != nil {
			return err
		}
	}
	ws, err := a.lifecycleWorkspace(ctx, workspace, config, command == "up")
	if err != nil {
		return err
	}
	m, err := a.tmux(ws)
	if err != nil {
		return err
	}
	roles, err := a.lifecycleRoles(ctx, ws.ID, config, command == "up")
	if err != nil {
		return err
	}
	desired := make(map[string]*roleConfig, len(config.Roles))
	for i := range config.Roles {
		desired[config.Roles[i].Name] = &config.Roles[i]
	}
	if command == "spawn" || command == "retire" || command == "recycle" {
		role, found := selectLifecycleRole(roles, roleSelector)
		if !found {
			return fmt.Errorf("role %q is not in workspace %d", roleSelector, ws.ID)
		}
		if confirmStopped && role.CurrentGeneration > 0 {
			target := tmux.RoleTarget(ws.ID, role.ID)
			if _, err := m.Lookup(ctx, target); errors.Is(err, tmux.ErrAmbiguous) {
				var current currentInstance
				if err := a.client.call(ctx, http.MethodGet, instancePath(ws.ID, role.ID)+"/current", nil, &current); err != nil {
					return err
				}
				if current.Generation != role.CurrentGeneration {
					return tmux.ErrAmbiguous
				}
				if err := m.ClearDanglingBinding(ctx, target, tmux.GenerationBinding(ws.ID, role.ID, current.Generation), current.Pane); err != nil {
					return err
				}
			} else if err != nil && !errors.Is(err, tmux.ErrMissing) {
				return err
			}
		}
		if command == "retire" {
			return a.retireRole(ctx, m, ws, role, confirmStopped)
		}
		if resumeSession {
			return a.recycleResume(ctx, m, ws, role, desired[role.Name], confirmStopped)
		}
		return a.ensureRole(ctx, m, ws, role, desired[role.Name], command == "recycle", confirmStopped)
	}

	exe, err := os.Executable()
	if err != nil {
		return err
	}
	topCmd := append([]string{exe}, a.runtimeArgs(ws.ID)...)
	topCmd = append(topCmd, "top")
	if _, err := m.EnsureGeneration(ctx, "top", tmux.OverviewBinding(ws.ID), topCmd...); err != nil {
		return fmt.Errorf("restore overview: %w", err)
	}
	var errorsByRole []error
	for _, role := range roles {
		if err := a.ensureRoleMode(ctx, m, ws, role, desired[role.Name], false, false, true); err != nil {
			errorsByRole = append(errorsByRole, fmt.Errorf("%s: %w", role.Name, err))
		}
	}
	if err := errors.Join(errorsByRole...); err != nil {
		return err
	}
	_, err = fmt.Fprintf(a.out, "workspace %d ready (%s)\n", ws.ID, m.AttachCommand())
	return err
}

func (a *app) runtimeArgs(workspace int64) []string {
	args := []string{"--socket", a.socket, "--db", a.db, "--workspace", strconv.FormatInt(workspace, 10)}
	if a.tmuxSocket != "" {
		args = append(args, "--tmux-socket", a.tmuxSocket)
	}
	return args
}

func openLifecycleLock(path string) (*os.File, error) {
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_CREAT|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), path), nil
}

func lockLifecycle(ctx context.Context, path string) (*os.File, error) {
	file, err := openLifecycleLock(path)
	if err != nil {
		return nil, err
	}
	ticker := time.NewTicker(40 * time.Millisecond)
	defer ticker.Stop()
	for {
		err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return file, nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) {
			file.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
			file.Close()
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}

type hubHealth struct {
	Database string `json:"database"`
}

func (a *app) checkHub(ctx context.Context) error {
	var info hubHealth
	if err := a.client.call(ctx, http.MethodGet, "/healthz", nil, &info); err != nil {
		return err
	}
	db, err := filepath.EvalSymlinks(a.db)
	if err != nil {
		return fmt.Errorf("hub responded but database cannot be resolved: %v", err)
	}
	if info.Database != db {
		return fmt.Errorf("hub on %s owns database %q, expected %q", a.socket, info.Database, db)
	}
	return nil
}

func (a *app) ensureHub(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, startupBudget)
	defer cancel()
	err := a.checkHub(ctx)
	if err == nil {
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, unix.ECONNREFUSED) {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	logPath := filepath.Join(a.stateDir(), "hub.log")
	exited, err := startDetached(logPath, []string{filepath.Join(filepath.Dir(exe), "agt-hub"), "--db", a.db, "--socket", a.socket, "--observe-agy", "--tmux-socket", a.tmuxSocket})
	if err != nil {
		return err
	}
	ticker := time.NewTicker(30 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case err := <-exited:
			if a.checkHub(ctx) == nil {
				return nil
			}
			return fmt.Errorf("hub stopped during startup (%v), see %s", err, logPath)
		case <-ctx.Done():
			return fmt.Errorf("hub startup: %w (see %s)", ctx.Err(), logPath)
		case <-ticker.C:
			if a.checkHub(ctx) == nil {
				return nil
			}
		}
	}
}

func startDetached(logPath string, command []string) (<-chan error, error) {
	fd, err := unix.Open(logPath, unix.O_CREAT|unix.O_WRONLY|unix.O_APPEND|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil {
		return nil, err
	}
	log := os.NewFile(uintptr(fd), logPath)
	defer log.Close()
	process := exec.Command(command[0], command[1:]...)
	process.Stdout, process.Stderr = log, log
	process.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := process.Start(); err != nil {
		return nil, err
	}
	exited := make(chan error, 1)
	go func() { exited <- process.Wait() }()
	return exited, nil
}

func (a *app) lifecycleWorkspace(ctx context.Context, id int64, config workspaceConfig, create bool) (hub.Workspace, error) {
	var configPath string
	if create && a.configExplicit && config.Key != "" {
		var err error
		configPath, err = filepath.Abs(a.config)
		if err != nil {
			return hub.Workspace{}, err
		}
	}
	var all []hub.Workspace
	if err := a.client.call(ctx, http.MethodGet, "/v1/workspaces", nil, &all); err != nil {
		return hub.Workspace{}, err
	}
	for _, ws := range all {
		if (id > 0 && ws.ID == id) || (id == 0 && config.Key != "" && ws.Key == config.Key) {
			if config.Key != "" && (ws.Key != config.Key || ws.Root != config.Root) {
				return hub.Workspace{}, errors.New("workspace config key/root does not match the registered workspace")
			}
			if config.Key != "" {
				var values map[string]json.RawMessage
				if err := json.Unmarshal(ws.Config, &values); err != nil {
					return hub.Workspace{}, err
				}
				if values == nil {
					values = make(map[string]json.RawMessage)
				}
				changed := false
				updates := make(map[string]any)
				if configPath != "" {
					updates["config_path"] = configPath
				}
				if config.Profile != "" || len(values["profile"]) > 0 {
					updates["profile"] = config.Profile
				}
				if config.TmuxSession != "" || len(values["tmux_session"]) > 0 {
					updates["tmux_session"] = config.TmuxSession
				}
				if config.PolicyFiles != nil {
					updates["policy_files"] = config.PolicyFiles
				}
				if config.OptionalPolicyFiles != nil {
					updates["optional_policy_files"] = config.OptionalPolicyFiles
				}
				for key, value := range updates {
					encoded, err := json.Marshal(value)
					if err != nil {
						return hub.Workspace{}, err
					}
					if string(values[key]) != string(encoded) {
						values[key] = encoded
						changed = true
					}
				}
				if changed {
					merged, err := json.Marshal(values)
					if err != nil {
						return hub.Workspace{}, err
					}
					ws.Config = merged
					if err := a.client.call(ctx, http.MethodPut, fmt.Sprintf("/v1/workspaces/%d", ws.ID), ws, nil); err != nil {
						return hub.Workspace{}, err
					}
				}
			}
			return ws, nil
		}
	}
	switch {
	case id > 0:
		return hub.Workspace{}, fmt.Errorf("workspace %d does not exist", id)
	case config.Key != "" && create:
		ws := hub.Workspace{Key: config.Key, Root: config.Root}
		ws.Config, _ = json.Marshal(struct {
			policy.Workspace
			TmuxSession string `json:"tmux_session,omitempty"`
			ConfigPath  string `json:"config_path,omitempty"`
		}{policy.Workspace{Profile: config.Profile, Files: config.PolicyFiles, OptionalFiles: config.OptionalPolicyFiles}, config.TmuxSession, configPath})
		var result struct {
			ID int64 `json:"id"`
		}
		err := a.client.call(ctx, http.MethodPost, "/v1/workspaces", ws, &result)
		ws.ID = result.ID
		return ws, err
	case config.Key == "" && len(all) == 1:
		return all[0], nil
	default:
		return hub.Workspace{}, errors.New("provide --config for a new workspace or --workspace ID for an existing workspace")
	}
}

func (a *app) lifecycleRoles(ctx context.Context, workspace int64, config workspaceConfig, create bool) ([]hub.Role, error) {
	path := fmt.Sprintf("/v1/workspaces/%d/roles", workspace)
	var roles []hub.Role
	if err := a.client.call(ctx, http.MethodGet, path, nil, &roles); err != nil {
		return nil, err
	}
	if !create {
		return roles, nil
	}
	registered := make(map[string]hub.Role, len(roles))
	for _, role := range roles {
		registered[role.Name] = role
	}
	for _, conf := range config.Roles {
		if _, ok := registered[conf.Name]; ok {
			continue
		}
		policy, err := json.Marshal(conf)
		if err != nil {
			return nil, err
		}
		role := hub.Role{WorkspaceID: workspace, Name: conf.Name, CLI: conf.CLI, Duties: conf.Duties, Policy: policy, Subscriptions: conf.Subscriptions}
		var result struct {
			ID int64 `json:"id"`
		}
		if err := a.client.call(ctx, http.MethodPost, path, role, &result); err != nil {
			return nil, err
		}
		role.ID = result.ID
		roles = append(roles, role)
	}
	return roles, nil
}

func instancePath(workspace, role int64) string {
	return fmt.Sprintf("/v1/workspaces/%d/roles/%d/instances", workspace, role)
}

func (a *app) ensureRole(ctx context.Context, m *tmux.Manager, ws hub.Workspace, role hub.Role, desired *roleConfig, recycle, confirmStopped bool) error {
	return a.ensureRoleMode(ctx, m, ws, role, desired, recycle, confirmStopped, false)
}

func (a *app) ensureRoleMode(ctx context.Context, m *tmux.Manager, ws hub.Workspace, role hub.Role, desired *roleConfig, recycle, confirmStopped, standby bool) error {
	return a.ensureRoleModeResume(ctx, m, ws, role, desired, recycle, confirmStopped, standby, "")
}

func codexCanRecycle(status string, confirmed bool) bool {
	return status == "idle" || confirmed && status == "unknown"
}

func (a *app) ensureRoleModeResume(ctx context.Context, m *tmux.Manager, ws hub.Workspace, role hub.Role, desired *roleConfig, recycle, confirmStopped, standby bool, resumeSession string) error {
	if standby {
		var metadata policy.Role
		if err := json.Unmarshal(role.Policy, &metadata); err != nil {
			return err
		}
		if metadata.Ephemeral {
			return nil
		}
	}
	target := tmux.RoleTarget(ws.ID, role.ID)
	path := instancePath(ws.ID, role.ID)
	gen := role.CurrentGeneration
	next := gen + 1
	stageName := stageWindow(ws.ID, role.ID, next)
	var current currentInstance
	if gen > 0 {
		if err := a.client.call(ctx, http.MethodGet, path+"/current", nil, &current); err != nil {
			return err
		}
		if gen != current.Generation {
			return fmt.Errorf("role changed generation to %d during recovery", current.Generation)
		}
		if current.Status == "draining" {
			return errors.New("instance retirement/draining is unfinished; complete retire before spawning")
		}
		if err := a.finishPromotion(ctx, m, role, current); err != nil {
			return err
		}
	}
	staged, stageErr := m.Lookup(ctx, stageName)
	if stageErr != nil && !errors.Is(stageErr, tmux.ErrMissing) {
		return stageErr
	}
	var resumePath string
	var resume stagedLaunch
	if stageErr == nil && !staged.Dead {
		files, err := filepath.Glob(filepath.Join(a.instanceDir(ws.ID, role.ID, next), stagePattern))
		if err != nil {
			return err
		}
		binding := adapter.Binding{WorkspaceID: ws.ID, RoleID: role.ID, Generation: next, Socket: a.socket}
		if len(files) == 1 && staged.Generation == tmux.GenerationBinding(ws.ID, role.ID, next) {
			resume, err = readStage(files[0], binding)
			if err != nil {
				return err
			}
			if resume.Role.CLI != "codex" && resume.Deadline.IsZero() {
				resumePath = files[0]
			}
		}
	}

	pane, lookupErr := m.Lookup(ctx, target)
	if lookupErr != nil && !errors.Is(lookupErr, tmux.ErrMissing) {
		return lookupErr
	}
	binding := tmux.GenerationBinding(ws.ID, role.ID, gen)
	if lookupErr == nil && (gen == 0 || pane.Generation != binding || current.Pane != "" && current.Pane != pane.Pane) {
		return fmt.Errorf("tmux pane %s does not match registered generation %s; inspect agt doctor", pane.Pane, binding)
	}
	live := lookupErr == nil && !pane.Dead
	var adopted hub.AdoptedProcess
	if len(current.Process) != 0 {
		if err := json.Unmarshal(current.Process, &adopted); err != nil {
			return err
		}
	}
	if !live && adopted.Adopted && current.Pane != "" {
		// A full down unlinks an adopted window without ending its native
		// process. Reuse that process only if both tmux identities still match.
		existing, err := m.InspectPane(ctx, current.Pane)
		if err != nil && !errors.Is(err, tmux.ErrMissing) {
			return err
		}
		if err == nil && !existing.Dead &&
			existing.PID == strconv.FormatInt(adopted.PanePID, 10) &&
			existing.ServerPID == strconv.FormatInt(adopted.TmuxServerPID, 10) {
			if recycle {
				return fmt.Errorf("role %s still uses adopted native pane %s; close that native session before recycling", role.Name, existing.Pane)
			}
			pane, err = m.Adopt(ctx, existing.Pane, target, binding, role.Name, a.socket)
			if err != nil {
				return err
			}
			live = true
		}
	}
	if live && adopted.Adopted {
		if strconv.FormatInt(adopted.PanePID, 10) != pane.PID {
			return fmt.Errorf("adopted pane %s changed process identity", pane.Pane)
		}
		if recycle {
			return fmt.Errorf("role %s still uses adopted native pane %s; close that native session before recycling", role.Name, pane.Pane)
		}
	}
	var attachment *codexAttachment
	if current.Adapter == "codex" && gen > 0 && !adopted.Adopted {
		var err error
		attachment, err = a.codexAttachment(ctx, ws.ID, role.ID, gen)
		if err != nil {
			return err
		}
	}

	var scheduling policy.Role
	if desired != nil {
		scheduling = desired.Role
	} else if err := json.Unmarshal(role.Policy, &scheduling); err != nil {
		return err
	}
	onDemand, modeErr := scheduling.OnDemand()
	if modeErr != nil {
		return modeErr
	}
	deferMetadata := standby && onDemand && !live && attachment == nil && resumePath == "" && (current.Status == "" || current.Status == "offline")
	metadataChanged := false
	nextRole := role
	if desired != nil {
		var previous roleConfig
		if err := json.Unmarshal(role.Policy, &previous); err != nil {
			return err
		}
		configured := *desired
		persisted := previous
		previous.Name, previous.CLI = role.Name, role.CLI
		previous.Mode, configured.Mode = "", ""
		previous.Pools, configured.Pools = nil, nil
		previous.Commander, configured.Commander = false, false
		previous.Duties, previous.ReviewRole, previous.Subscriptions = "", "", nil
		configured.Duties, configured.ReviewRole, configured.Subscriptions = "", "", nil
		oldLaunch, err := json.Marshal(previous)
		if err != nil {
			return err
		}
		newLaunch, err := json.Marshal(configured)
		if err != nil {
			return err
		}
		launchChanged := !bytes.Equal(oldLaunch, newLaunch)
		metadataChanged = role.Duties != desired.Duties ||
			desired.Subscriptions != nil && !jsonEqual(desired.Subscriptions, role.Subscriptions)
		metadataChanged = metadataChanged || persisted.ReviewRole != desired.ReviewRole || persisted.Mode != desired.Mode || persisted.Commander != desired.Commander || !slices.Equal(persisted.Pools, desired.Pools)
		if metadataChanged {
			persisted.Commander = desired.Commander
			persisted.Pools = desired.Pools
			persisted.Duties, persisted.ReviewRole, persisted.Mode = desired.Duties, desired.ReviewRole, desired.Mode
			role.Policy, err = json.Marshal(persisted)
			if err != nil {
				return err
			}
			role.Duties = desired.Duties
			if desired.Subscriptions != nil {
				role.Subscriptions = desired.Subscriptions
			}
			if !deferMetadata {
				if err := a.client.call(ctx, http.MethodPut, fmt.Sprintf("/v1/workspaces/%d/roles/%d", ws.ID, role.ID), role, nil); err != nil {
					return err
				}
			}
		}
		nextRole = role
		if launchChanged {
			if !recycle && (live || attachment != nil) && !adopted.Adopted && resumePath == "" {
				return fmt.Errorf("configured CLI or launch settings changed; apply with agt recycle --role %d", role.ID)
			}
			nextRole.CLI = desired.CLI
			nextRole.Policy, err = json.Marshal(desired)
			if err != nil {
				return err
			}
		}
	}

	if onDemand && resumePath == "" {
		pending, err := a.codexAttachment(ctx, ws.ID, role.ID, next)
		if err != nil {
			return err
		}
		if pending != nil {
			return errors.New("on_demand candidate controller is still running without resumable stage evidence; inspect recovery before retrying")
		}
	}
	if resumePath == "" {
		if err := a.discardStage(ctx, m, role, next, stageName, ""); err != nil {
			return err
		}
		a.clearStageFiles(ws.ID, role.ID, next)
	}
	a.clearStageFiles(ws.ID, role.ID, gen)

	if standby && onDemand && !live && attachment == nil && resumePath == "" && (current.Status == "" || current.Status == "offline") {
		if metadataChanged || !bytes.Equal(nextRole.Policy, role.Policy) || nextRole.CLI != role.CLI {
			if err := a.client.call(ctx, http.MethodPut, fmt.Sprintf("/v1/workspaces/%d/roles/%d", ws.ID, role.ID), nextRole, nil); err != nil {
				return err
			}
		}
		return nil
	}
	if live && adopted.Adopted {
		return a.launchAdoptedResident(role, gen)
	}
	savePane := func(pane string) error {
		return a.client.call(ctx, http.MethodPost, path+"/bind", map[string]any{"generation": gen, "pane": pane}, nil)
	}
	if live && !recycle && resumePath == "" && (current.Adapter != "codex" || attachment != nil) {
		if current.Pane == pane.Pane {
			return nil
		}
		return savePane(pane.Pane)
	}
	if !live && !recycle && resumePath == "" && attachment != nil {
		command, err := a.roleCommand(ws.ID, role.ID, gen, "run-tui")
		if err != nil {
			return err
		}
		pane, err := m.EnsureGenerationNamed(ctx, target, binding, role.Name, command...)
		if err != nil {
			return err
		}
		if pane.Dead {
			return fmt.Errorf("Codex TUI exited; inspect pane %s and run agt doctor", pane.Pane)
		}
		return savePane(pane.Pane)
	}
	gone := attachment == nil && (!live || current.Adapter == "codex" && current.Status == "offline")
	if current.Adapter == "codex" && live && attachment == nil && !gone {
		return errors.New("Codex controller is unreachable while the previous TUI is alive; close that TUI before retrying")
	}
	confirmed := confirmStopped && current.Status == "unknown" && (attachment != nil || live && (current.Adapter == "claude" || current.Adapter == "agy"))
	if gen > 0 && !gone && current.Status != "idle" && current.Status != "offline" && !confirmed {
		if current.Status == "unknown" {
			return fmt.Errorf("%w; inspect pane %s for pending work, then use agt recycle --role %d --confirm-stopped if the client is stopped", errStageNeedsIdle, pane.Pane, role.ID)
		}
		return fmt.Errorf("%w (current: %s)", errStageNeedsIdle, current.Status)
	}
	if attachment != nil && !codexCanRecycle(attachment.Status, confirmed) {
		return fmt.Errorf("recycle requires the Codex controller to confirm idle (current: %s)", attachment.Status)
	}

	var handoff json.RawMessage
	if gen > 0 {
		var snapshot hub.Recovery
		recovery := fmt.Sprintf("/v1/workspaces/%d/roles/%d/recovery?generation=%d", ws.ID, role.ID, gen)
		if err := a.client.call(ctx, http.MethodGet, recovery, nil, &snapshot); err != nil {
			return err
		}
		if !gone && len(snapshot.Prompts) > 0 {
			return errStageNeedsPrompt
		}
		snapshot.Handoff = nil
		reason := "native_instance_lost"
		if recycle {
			reason = "operator_recycle"
		}
		var err error
		handoff, err = json.Marshal(struct {
			Reason string `json:"reason"`
			hub.Recovery
		}{reason, snapshot})
		if err != nil {
			return err
		}
	}

	if nextRole.CLI == "codex" {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, startupBudget)
		defer cancel()
	}
	var launch []string
	var caps json.RawMessage
	var launchContext hub.LaunchContext
	var err error
	stagePath := resumePath
	if stagePath == "" {
		launch, caps, launchContext, err = a.prepareInstance(ctx, ws, nextRole, next, resumeSession)
		if err != nil {
			return err
		}
		stagePath, err = a.writeStage(ctx, nextRole, next, launchContext, caps, confirmed)
		if err != nil {
			return err
		}
	} else {
		if resumeSession != "" && resume.Launch.ResumeSession != resumeSession {
			return errors.New("pending stage belongs to a different resume session")
		}
		// The waiting pane already loaded its launch configuration.
		caps, launchContext = resume.Capabilities, resume.Launch
		if nextRole.CLI != resume.Role.CLI {
			return fmt.Errorf("pending startup uses %s in pane %s; finish it or close that pane before changing its CLI", resume.Role.CLI, staged.Pane)
		}
		var launched, desiredConfig roleConfig
		if err := json.Unmarshal(resume.Role.Policy, &launched); err != nil {
			return err
		}
		if err := json.Unmarshal(nextRole.Policy, &desiredConfig); err != nil {
			return err
		}
		launched.Mode, desiredConfig.Mode = "", ""
		launched.Pools, desiredConfig.Pools = nil, nil
		launched.Duties, launched.ReviewRole, launched.Subscriptions = "", "", nil
		desiredConfig.Duties, desiredConfig.ReviewRole, desiredConfig.Subscriptions = "", "", nil
		started, _ := json.Marshal(launched)
		requested, _ := json.Marshal(desiredConfig)
		if !bytes.Equal(started, requested) {
			return fmt.Errorf("launch configuration changed while pane %s awaits startup; restore the configuration or close the pane and run agt up", staged.Pane)
		}
	}
	discard := true
	defer func() {
		if discard {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if err := a.discardStage(cleanup, m, nextRole, next, stageName, current.Pane); err != nil {
				fmt.Fprintf(a.out, "provisional cleanup failed: %v\n", err)
			}
			clearStage(stagePath)
		}
	}()

	spec := hub.InstanceSpec{Adapter: nextRole.CLI, Capabilities: caps, Status: "unknown", Launch: launchContext}
	if nextRole.CLI == "codex" {
		attached, err := a.startCodex(ctx, ws.ID, role.ID, next, stagePath, stagedCommand(stagePath, launch))
		if err != nil {
			return err
		}
		spec.CLISession, spec.Status = attached.ThreadID, attached.Status
		spec.Capabilities, err = json.Marshal(codex.Capabilities(attached.CLIVersion))
		if err != nil {
			return err
		}
		launch, err = a.roleCommand(ws.ID, role.ID, next, "run-tui")
		if err != nil {
			return err
		}
	}
	if resumePath == "" {
		generation := tmux.GenerationBinding(ws.ID, role.ID, next)
		command := stagedCommand(stagePath, launch)
		if lookupErr == nil && (pane.Dead || resumeSession != "") && !pane.Adopted && current.Pane == pane.Pane {
			staged, err = m.RespawnPane(ctx, target, pane, stageName, generation, command...)
		} else {
			staged, err = m.EnsureGenerationNamed(ctx, stageName, generation, fmt.Sprintf("%s-g%d", nextRole.Name, next), command...)
		}
		if err != nil {
			return err
		}
	}
	if nextRole.CLI != "codex" {
		var ready adapter.Callback
		wait, cancel := context.WithTimeout(ctx, 3*time.Second)
		staged, ready, err = waitNativeReady(wait, m, stageName, staged, stagePath, nextRole.CLI, launchContext.ResumeSession)
		cancel()
		if err != nil && errors.Is(wait.Err(), context.DeadlineExceeded) {
			if err := os.WriteFile(stagePath+".pending", nil, 0600); err != nil {
				return err
			}
			discard = false
			return fmt.Errorf("native startup pending in pane %s; complete the startup there to continue automatically", staged.Pane)
		}
		if err != nil {
			return err
		}
		spec.CLISession = ready.SessionID
		if ready.FullyIdle {
			spec.Status = "idle"
		} else if nextRole.CLI == "agy" {
			if frame, _ := m.AGYIdleEvidence(ctx, stageName, staged); frame != "" {
				spec.Status = "idle"
			}
		}
	} else {
		if _, err := waitStageReady(ctx, m, stageName, staged, stagePath+".tui"); err != nil {
			return err
		}
		attached, err := a.codexAttachment(ctx, ws.ID, role.ID, next)
		if err != nil {
			return err
		}
		if attached == nil || attached.ThreadID != spec.CLISession || attached.Status == "waiting" {
			return errors.New("staged Codex attachment changed or requires native input before take-over")
		}
		spec.Status = attached.Status
	}
	if attachment != nil {
		old, err := a.codexAttachment(ctx, ws.ID, role.ID, gen)
		if err != nil {
			return err
		}
		if old == nil || old.ThreadID != attachment.ThreadID || !codexCanRecycle(old.Status, confirmed) {
			return errors.New("previous Codex attachment is no longer confirmed idle")
		}
	}
	spec.Pane = staged.Pane
	endpoint := "/activate"
	if gen == 0 {
		endpoint = "/register"
	}
	nextState := currentInstance{InstanceSpec: spec, Generation: next}
	input := struct {
		hub.InstanceSpec
		Generation int64                  `json:"generation"`
		Handoff    json.RawMessage        `json:"handoff,omitempty"`
		Activation hub.InstanceActivation `json:"activation"`
	}{spec, gen, handoff, hub.InstanceActivation{Role: &nextRole, PreviousPane: current.Pane, PreviousGone: gone, ConfirmedStopped: confirmed}}
	if err := validateResumedSession(launchContext.ResumeSession, spec.CLISession); err != nil {
		return err
	}
	var actor hub.Actor
	if err := a.client.call(ctx, http.MethodPost, path+endpoint, input, &actor); err != nil {
		// A timed-out response can follow a successful commit. Never kill the staged
		// owner unless an authoritative role read proves the old fence is still current.
		check, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		var observed hub.Role
		if checkErr := a.client.call(check, http.MethodGet, fmt.Sprintf("/v1/workspaces/%d/roles/%d", ws.ID, role.ID), nil, &observed); checkErr != nil {
			discard = false
			return fmt.Errorf("handoff outcome not confirmed; run agt up to reconcile: %w", err)
		}
		if observed.CurrentGeneration == gen {
			return err
		}
		discard = false
		if observed.CurrentGeneration != next {
			return fmt.Errorf("role advanced unexpectedly; run agt up to reconcile: %w", err)
		}
		var actual currentInstance
		if checkErr := a.client.call(check, http.MethodGet, path+"/current", nil, &actual); checkErr != nil || actual.Pane != nextState.Pane {
			return fmt.Errorf("new pane ownership not confirmed; run agt up to reconcile: %w", err)
		}
	}
	discard = false
	if err := a.finishPromotion(ctx, m, nextRole, nextState); err != nil {
		return fmt.Errorf("generation %d committed; run agt up to finish pane handoff: %w", next, err)
	}
	clearStage(stagePath)
	if recycle {
		if launchContext.ResumeSession == "" {
			if err := a.notifyRecycleSession(ctx, ws.ID, role.ID, current, next); err != nil {
				return err
			}
		}
		_, err = fmt.Fprintf(a.out, "role %d moved to generation %d\n", role.ID, next)
	}
	return err
}

func waitNativeReady(ctx context.Context, m *tmux.Manager, name string, original tmux.Binding, path, vendor, session string) (tmux.Binding, adapter.Callback, error) {
	var ready adapter.Callback
	allowComposer := vendor == "agy"
	data, err := waitStageEvidence(ctx, m, name, original, path+".ready", allowComposer, session != "")
	if err != nil {
		return original, ready, err
	}
	if data != nil {
		err = json.Unmarshal(data, &ready)
	} else {
		// AGY resume need not emit SessionStart. Only owned composer evidence
		// may carry forward the session explicitly requested for this generation.
		ready.SessionID = session
	}
	return original, ready, err
}

func waitStageReady(ctx context.Context, m *tmux.Manager, name string, original tmux.Binding, path string) ([]byte, error) {
	return waitStageEvidence(ctx, m, name, original, path, false, false)
}

func waitStageEvidence(ctx context.Context, m *tmux.Manager, name string, original tmux.Binding, path string, allowAGYComposer, resume bool) ([]byte, error) {
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		data, err := os.ReadFile(path)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		hasMarker := err == nil
		if hasMarker || !allowAGYComposer {
			observed, err := m.Lookup(ctx, name)
			if err != nil {
				return nil, err
			}
			if observed != original || observed.Dead {
				return nil, errors.New("native process exited or pane changed before readiness")
			}
			if hasMarker {
				return data, nil
			}
		} else {
			ready, err := m.AGYStartupReady(ctx, name, original, resume)
			if err != nil {
				return nil, err
			}
			if ready {
				return nil, nil
			}
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("native readiness: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

func (a *app) discardStage(ctx context.Context, m *tmux.Manager, role hub.Role, generation int64, name, previousPane string) error {
	pane, err := m.Lookup(ctx, name)
	if err == nil {
		if pane.Generation != tmux.GenerationBinding(role.WorkspaceID, role.ID, generation) {
			return tmux.ErrAmbiguous
		}
		if pane.Pane == previousPane {
			_, err = m.RespawnPane(ctx, name, pane, tmux.RoleTarget(role.WorkspaceID, role.ID), tmux.GenerationBinding(role.WorkspaceID, role.ID, generation-1))
		} else {
			err = m.StopPane(ctx, name, pane)
		}
		if err != nil {
			return err
		}
	} else if !errors.Is(err, tmux.ErrMissing) {
		return err
	}
	// Previous unsuccessful staging may have used another selected CLI.
	return a.stopCodex(ctx, role.WorkspaceID, role.ID, generation)
}

// finishPromotion is replayable after a successful database commit. Only the
// pane named by that commit can take over the public role target.
func (a *app) finishPromotion(ctx context.Context, m *tmux.Manager, role hub.Role, current currentInstance) error {
	workspace, generation := role.WorkspaceID, current.Generation
	target := tmux.RoleTarget(workspace, role.ID)
	stage := stageWindow(workspace, role.ID, generation)
	staged, err := m.LookupStage(ctx, stage, target)
	if errors.Is(err, tmux.ErrMissing) {
		return m.SetDisplayName(ctx, target, role.Name)
	}
	if err != nil {
		return err
	}
	if staged.Pane != current.Pane || staged.Generation != tmux.GenerationBinding(workspace, role.ID, generation) {
		return tmux.ErrAmbiguous
	}
	if generation > 1 {
		old, err := m.Lookup(ctx, target)
		if err == nil {
			if old.Generation != tmux.GenerationBinding(workspace, role.ID, generation-1) {
				return tmux.ErrAmbiguous
			}
			if old.Adopted {
				err = m.Remove(ctx, target, old)
			} else {
				err = m.SwapStage(ctx, target, stage, old, staged)
			}
			if err != nil {
				return err
			}
		} else if !errors.Is(err, tmux.ErrMissing) {
			return err
		}
		if err := a.stopCodex(ctx, workspace, role.ID, generation-1); err != nil {
			return err
		}
	}
	_, err = m.PromoteNamed(ctx, stage, target, role.Name, staged)
	return err
}

func (a *app) prepareInstance(ctx context.Context, ws hub.Workspace, role hub.Role, generation int64, resumeSession string) ([]string, json.RawMessage, hub.LaunchContext, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, nil, hub.LaunchContext{}, err
	}
	binding := adapter.Binding{WorkspaceID: ws.ID, RoleID: role.ID, Generation: generation, Socket: a.socket}
	var config roleConfig
	if err := json.Unmarshal(role.Policy, &config); err != nil {
		return nil, nil, hub.LaunchContext{}, err
	}
	if err := config.ValidateModel(); err != nil {
		return nil, nil, hub.LaunchContext{}, err
	}
	if err := config.ValidateToolProfile(); err != nil {
		return nil, nil, hub.LaunchContext{}, err
	}
	vendor := nativeHooks(role.CLI)
	if vendor == nil {
		return nil, nil, hub.LaunchContext{}, fmt.Errorf("unsupported CLI %q", role.CLI)
	}
	dir := a.instanceDir(ws.ID, role.ID, generation)
	launch := hub.LaunchContext{CWD: ws.Root, ResumeSession: resumeSession}
	if config.WorktreeRepo != "" {
		tree, err := worktree.Resolve(ctx, ws.Root, config.WorktreeRepo, a.stateDir(), ws.ID, role.ID)
		if err != nil {
			return nil, nil, launch, err
		}
		if err := tree.Ensure(ctx); err != nil {
			return nil, nil, launch, err
		}
		launch.CWD, launch.Worktree = tree.Path, &tree
	}
	snapshot, rules, err := policy.LoadForRole(ws.Root, ws.Config, role.Policy)
	if err != nil {
		return nil, nil, launch, err
	}
	if snapshot != nil {
		entry := "project-policy.md"
		if role.CLI == "agy" {
			entry = "GEMINI.md"
		}
		snapshot.Entry = filepath.Join(dir, entry)
		launch.Policy = snapshot
	}
	spec := adapter.LaunchSpec{
		Model: config.Model, ToolProfile: config.ToolProfile, ResumeSession: launch.ResumeSession, Commander: config.Commander, Binding: binding, ConfigDir: dir, WorkspaceDir: launch.CWD, PolicyPath: launchPolicyPath(launch), NativeProgram: config.Program, NativeHome: config.Env["HOME"],
		HookProgram: exe, HookArgs: []string{"hook"}, MCPProgram: filepath.Join(filepath.Dir(exe), "agt-mcp"),
	}
	managed, err := vendor.Configure(spec)
	if err != nil {
		return nil, nil, hub.LaunchContext{}, err
	}
	executables := []string{managed.Program, spec.MCPProgram}
	if role.CLI == "agy" {
		program := config.Program
		if program == "" {
			program = "agy"
		}
		executables = append(executables, program)
	}
	for _, executable := range executables {
		if _, err := exec.LookPath(executable); err != nil {
			return nil, nil, hub.LaunchContext{}, err
		}
	}
	metadata, err := json.Marshal(launch)
	if err != nil {
		return nil, nil, launch, err
	}
	managed.Files["launch-context.json"] = metadata
	nativeLaunch := adapter.Managed{Program: managed.Program, Args: managed.Args, FinalArgs: managed.FinalArgs, Env: managed.Env}
	managed.Files["native-launch.json"], err = json.Marshal(nativeLaunch)
	if err != nil {
		return nil, nil, launch, err
	}
	if snapshot != nil {
		managed.Files[filepath.Base(snapshot.Entry)] = rules
	}
	if err := writeManagedFiles(a.stateDir(), dir, managed.Files); err != nil {
		return nil, nil, hub.LaunchContext{}, err
	}
	var caps []adapter.Capability
	switch role.CLI {
	case "claude":
		caps = claude.Capabilities()
	case "agy":
		if err := agy.InstallRegistry(spec.NativeHome, spec.HookProgram, spec.MCPProgram); err != nil {
			return nil, nil, launch, err
		}
		caps = agy.Capabilities()
	case "codex":
		caps = codex.Capabilities("")
	}
	body, err := json.Marshal(caps)
	if err != nil {
		return nil, nil, hub.LaunchContext{}, err
	}
	command := "run-role"
	if role.CLI == "codex" {
		command = "run-codex"
	}
	args, err := a.roleCommand(ws.ID, role.ID, generation, command)
	return args, body, launch, err
}

func (a *app) roleCommand(workspace, role, generation int64, command string) ([]string, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	args := append([]string{exe}, a.runtimeArgs(workspace)...)
	return append(args, command, strconv.FormatInt(role, 10), strconv.FormatInt(generation, 10)), nil
}

// Restrict writes to the private state tree even if a generated path has been
// replaced by a symlink since its directory was created.
func writeManagedFiles(state, directory string, files map[string][]byte) error {
	root, err := os.OpenRoot(state)
	if err != nil {
		return err
	}
	defer root.Close()
	relative, err := filepath.Rel(state, directory)
	if err != nil {
		return err
	}
	for name, data := range files {
		path := filepath.Join(relative, name)
		parent := ""
		for _, component := range strings.Split(filepath.Dir(path), string(filepath.Separator)) {
			parent = filepath.Join(parent, component)
			if err := root.Mkdir(parent, 0700); err != nil && !errors.Is(err, os.ErrExist) {
				return err
			}
		}
		file, err := root.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|unix.O_NOFOLLOW, 0600)
		if err != nil {
			return err
		}
		_, writeErr := file.Write(data)
		if err := errors.Join(writeErr, file.Close()); err != nil {
			return err
		}
	}
	return nil
}

func launchPolicyPath(launch hub.LaunchContext) string {
	if launch.Policy != nil {
		return launch.Policy.Entry
	}
	return ""
}

func jsonEqual(left, right json.RawMessage) bool {
	var a, b bytes.Buffer
	return json.Compact(&a, left) == nil && json.Compact(&b, right) == nil && bytes.Equal(a.Bytes(), b.Bytes())
}
