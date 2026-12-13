package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"agent-teams/internal/adapter"
	"agent-teams/internal/hub"
	"agent-teams/internal/tmux"
)

const stageEnv = "AGT_STAGE_DIR"
const stagePattern = "launch-[0-9]*.json"

var (
	errStageNeedsIdle   = errors.New("recycle requires native idle evidence")
	errStageNeedsPrompt = errors.New("resolve the pending prompt in agt prompt or the native terminal before recycling")
)

type stagedLaunch struct {
	Binding          adapter.Binding
	Role             hub.Role
	Launch           hub.LaunchContext
	Capabilities     json.RawMessage
	Deadline         time.Time
	ConfirmedStopped bool
}

func readStage(path string, binding adapter.Binding) (stagedLaunch, error) {
	var stage stagedLaunch
	data, err := os.ReadFile(path)
	if err != nil {
		return stage, err
	}
	if err := json.Unmarshal(data, &stage); err != nil {
		return stage, err
	}
	if stage.Binding != binding || stage.Role.ID != binding.RoleID || stage.Role.WorkspaceID != binding.WorkspaceID {
		return stage, errors.New("staged binding does not belong to this role")
	}
	return stage, nil
}

func (a *app) stageRole(_ context.Context, binding adapter.Binding, _ hub.Workspace, role hub.Role) (hub.Role, error) {
	path := os.Getenv(stageEnv)
	if path == "" {
		return role, nil
	}
	if filepath.Dir(path) != a.instanceDir(binding.WorkspaceID, binding.RoleID, binding.Generation) {
		return role, errors.New("staged path does not belong to this instance")
	}
	stage, err := readStage(path, binding)
	if errors.Is(err, os.ErrNotExist) && role.CurrentGeneration == binding.Generation {
		return role, nil
	}
	if err != nil {
		return role, err
	}
	if role.CurrentGeneration != binding.Generation && role.CurrentGeneration != binding.Generation-1 {
		return role, fmt.Errorf("role generation changed to %d", role.CurrentGeneration)
	}
	return stage.Role, nil
}

func (a *app) waitStageActivation(ctx context.Context, binding adapter.Binding, diagnostics io.Writer) error {
	path := os.Getenv(stageEnv)
	stage, err := readStage(path, binding)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if stage.Role.CLI == "claude" || stage.Role.CLI == "agy" {
		if err := a.finishPendingNativeStage(ctx, path, stage, diagnostics); err != nil && ctx.Err() == nil {
			// Keep a living candidate available when ownership or native work
			// changes while the operator is completing its startup.
			fmt.Fprintln(diagnostics, "agt:", err)
		}
	}
	return waitForStage(ctx, a.client, binding, stage.Deadline)
}

func (a *app) finishPendingNativeStage(ctx context.Context, path string, stage stagedLaunch, diagnostics io.Writer) error {
	binding := stage.Binding
	var ws hub.Workspace
	if err := a.client.call(ctx, http.MethodGet, fmt.Sprintf("/v1/workspaces/%d", binding.WorkspaceID), nil, &ws); err != nil {
		return err
	}
	m, err := a.tmux(ws, stage.Launch.CWD)
	if err != nil {
		return err
	}
	name := stageWindow(binding.WorkspaceID, binding.RoleID, binding.Generation)
	ticker := time.NewTicker(30 * time.Millisecond)
	defer ticker.Stop()
	waitingForOperator := false
	reportedBlocked := false
	for {
		if _, err := os.Stat(path); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil // The foreground owner finalized this stage.
			}
			return err
		}
		if _, err := os.Stat(path + ".pending"); err == nil {
			if !waitingForOperator {
				ticker.Reset(time.Second)
				waitingForOperator = true
			}
			pane, lookupErr := m.Lookup(ctx, name)
			if errors.Is(lookupErr, tmux.ErrMissing) {
				return nil
			}
			if lookupErr != nil {
				return lookupErr
			}
			if pane.Dead || pane.Generation != tmux.GenerationBinding(binding.WorkspaceID, binding.RoleID, binding.Generation) {
				return errors.New("native startup candidate changed before automatic activation")
			}
			_, readyErr := os.Stat(path + ".ready")
			ready := readyErr == nil
			if errors.Is(readyErr, os.ErrNotExist) && stage.Role.CLI == "agy" {
				ready, readyErr = m.AGYStartupReady(ctx, name, pane, stage.Launch.ResumeSession != "")
			}
			if readyErr != nil && !errors.Is(readyErr, os.ErrNotExist) {
				return readyErr
			}
			if ready {
				err := a.activatePendingNativeStage(ctx, m, path, stage, pane)
				if errors.Is(err, errStageNeedsIdle) || errors.Is(err, errStageNeedsPrompt) {
					if !reportedBlocked {
						fmt.Fprintln(diagnostics, "agt: candidate ready; waiting to finish activation:", err)
						reportedBlocked = true
					}
				} else if !stageHubUnavailable(err) {
					return err
				}
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (a *app) activatePendingNativeStage(ctx context.Context, m *tmux.Manager, path string, stage stagedLaunch, expected tmux.Binding) error {
	lock, err := lockLifecycle(ctx, a.lifecycleLock())
	if err != nil {
		return err
	}
	defer lock.Close()
	binding := stage.Binding
	if _, err := readStage(path, binding); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	var role hub.Role
	if err := a.client.call(ctx, http.MethodGet, fmt.Sprintf("/v1/workspaces/%d/roles/%d", binding.WorkspaceID, binding.RoleID), nil, &role); err != nil {
		return err
	}
	if role.CurrentGeneration == binding.Generation {
		var current currentInstance
		if err := a.client.call(ctx, http.MethodGet, instancePath(binding.WorkspaceID, binding.RoleID)+"/current", nil, &current); err != nil {
			return err
		}
		if current.Generation != binding.Generation || current.Pane != expected.Pane {
			return errors.New("committed generation does not own the pending pane")
		}
		if err := a.finishPromotion(ctx, m, role, current); err != nil {
			return err
		}
		clearStage(path)
		return nil
	}
	if role.CurrentGeneration != binding.Generation-1 {
		return fmt.Errorf("cannot activate candidate for generation %d from generation %d", binding.Generation, role.CurrentGeneration)
	}
	pane, err := m.Lookup(ctx, stageWindow(binding.WorkspaceID, binding.RoleID, binding.Generation))
	if err != nil {
		return err
	}
	if pane != expected || pane.Dead {
		return errors.New("native startup candidate changed before automatic activation")
	}
	var desired, current roleConfig
	if err := json.Unmarshal(stage.Role.Policy, &desired); err != nil {
		return err
	}
	if err := json.Unmarshal(role.Policy, &current); err != nil {
		return err
	}
	// The candidate represents a launch change, while current metadata can
	// receive independent updates during the operator's confirmation.
	desired.Name, desired.CLI = stage.Role.Name, stage.Role.CLI
	desired.Mode = current.Mode
	desired.Pools = current.Pools
	desired.Duties, desired.ReviewRole, desired.Subscriptions = role.Duties, current.ReviewRole, nil
	// Automatic activation runs inside the native pane, not the operator command.
	automatic := *a
	automatic.out = io.Discard
	return automatic.ensureRole(ctx, m, hub.Workspace{ID: binding.WorkspaceID}, role, &desired, true, stage.ConfirmedStopped)
}

func stageHubUnavailable(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, io.EOF)
}

func waitForStage(ctx context.Context, c *client, binding adapter.Binding, deadline time.Time) error {
	if !deadline.IsZero() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
	}
	ticker := time.NewTicker(30 * time.Millisecond)
	defer ticker.Stop()
	path := fmt.Sprintf("/v1/workspaces/%d/roles/%d", binding.WorkspaceID, binding.RoleID)
	for {
		var role hub.Role
		err := c.call(ctx, http.MethodGet, path, nil, &role)
		if err == nil {
			if role.CurrentGeneration == binding.Generation {
				return nil
			}
			if role.CurrentGeneration != binding.Generation-1 {
				return fmt.Errorf("role generation changed to %d", role.CurrentGeneration)
			}
		} else if !stageHubUnavailable(err) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// A native SessionStart proves the launch contract before the controller commits
// ownership. The hook stays parked until that generation actually owns the role.
func stageNativeHook(ctx context.Context, binding adapter.Binding, callback adapter.Callback) error {
	path := os.Getenv(stageEnv)
	if path == "" || callback.Adapter == "codex" {
		return nil
	}
	stage, err := readStage(path, binding)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if callback.Adapter != stage.Role.CLI {
		return errors.New("wrong staged hook adapter")
	}
	if callback.Event == "SessionStart" && callback.SessionID != "" {
		data, err := json.Marshal(callback)
		if err != nil {
			return err
		}
		root, err := os.OpenRoot(filepath.Dir(path))
		if err != nil {
			return err
		}
		ready := filepath.Base(path) + ".ready"
		// Write the ready record before making its final filename visible.
		tmp, err := root.OpenFile(ready+".tmp", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err == nil {
			_, writeErr := tmp.Write(data)
			err = errors.Join(writeErr, tmp.Close())
			if err == nil {
				err = os.Rename(filepath.Join(filepath.Dir(path), ready+".tmp"), filepath.Join(filepath.Dir(path), ready))
			}
		} else if errors.Is(err, os.ErrExist) {
			err = nil
		}
		root.Close()
		if err != nil {
			return err
		}
	}
	c := newClient(binding.Socket)
	defer c.http.CloseIdleConnections()
	return waitForStage(ctx, c, binding, stage.Deadline)
}

func stageWindow(workspace, role, generation int64) string {
	return fmt.Sprintf("w%d-r%d-g%d", workspace, role, generation)
}

func clearStage(path string) {
	for _, suffix := range []string{"", ".ready", ".ready.tmp", ".pending", ".tui"} {
		_ = os.Remove(path + suffix)
	}
}

func (a *app) writeStage(ctx context.Context, role hub.Role, generation int64, launch hub.LaunchContext, capabilities json.RawMessage, confirmedStopped bool) (string, error) {
	binding := adapter.Binding{WorkspaceID: role.WorkspaceID, RoleID: role.ID, Generation: generation, Socket: a.socket}
	dir := a.instanceDir(role.WorkspaceID, role.ID, generation)
	f, err := os.CreateTemp(dir, "launch-*.json")
	if err != nil {
		return "", err
	}
	deadline, _ := ctx.Deadline()
	if role.CLI != "codex" {
		deadline = time.Time{}
	}
	stage := stagedLaunch{Binding: binding, Role: role, Deadline: deadline, Launch: launch, Capabilities: capabilities, ConfirmedStopped: confirmedStopped}
	err = errors.Join(json.NewEncoder(f).Encode(stage), f.Close())
	if err != nil {
		clearStage(f.Name())
		return "", err
	}
	return f.Name(), nil
}

func stagedCommand(path string, command []string) []string {
	return append([]string{"env", stageEnv + "=" + path}, command...)
}

// markStageTUIReady acknowledges that the native TUI binary was exec'd while
// its attached app-server is still owned by the staged controller.
func markStageTUIReady() error {
	path := os.Getenv(stageEnv)
	f, err := os.OpenFile(path+".tui", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	return f.Close()
}

func (a *app) clearStageFiles(workspace, role, generation int64) {
	if generation < 1 {
		return
	}
	dir := a.instanceDir(workspace, role, generation)
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		name := entry.Name()
		if matches, _ := filepath.Match(stagePattern, name); matches {
			clearStage(filepath.Join(dir, name))
		}
	}
}
