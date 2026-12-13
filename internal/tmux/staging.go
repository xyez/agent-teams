package tmux

import (
	"context"
	"errors"
)

// LookupStage also recognizes a still-staged window that was marked for
// promotion immediately before an interrupted rename.
func (m *Manager) LookupStage(ctx context.Context, stage, role string) (Binding, error) {
	windows, err := m.OverviewWindows(ctx)
	if err != nil {
		return Binding{}, err
	}
	if found, exists := windows[stage]; exists {
		if found.Window == "" {
			return Binding{}, ErrAmbiguous
		}
		return found, nil
	}
	// Pre-name-upgrade versions could set @agt_role before renaming.
	found := windows[role]
	if found.Window != "" && found.Name == stage {
		return found, nil
	}
	return Binding{}, ErrMissing
}

// Promote transfers the exact staged window to the normal role target.
func (m *Manager) Promote(ctx context.Context, stage, role string, expected Binding) (Binding, error) {
	return m.PromoteNamed(ctx, stage, role, role, expected)
}

// PromoteNamed moves the staged binding into the normal role without relying on a title.
func (m *Manager) PromoteNamed(ctx context.Context, stage, role, display string, expected Binding) (Binding, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !identifier.MatchString(role) {
		return Binding{}, ErrAmbiguous
	}
	if _, err := m.lookup(ctx, role); !errors.Is(err, ErrMissing) {
		if err == nil {
			return Binding{}, ErrAmbiguous
		}
		return Binding{}, err
	}
	found, err := m.LookupStage(ctx, stage, role)
	if err != nil {
		return Binding{}, err
	}
	if found != expected {
		return Binding{}, ErrAmbiguous
	}
	if _, err := m.run(ctx, "set-option", "-w", "-t", found.Window, "@agt_role", role); err != nil {
		return Binding{}, err
	}
	return m.setDisplayName(ctx, found, display)
}

// RespawnPane replaces only the checked pane. A stop-only replacement exits
// immediately so remain-on-exit retains the slot across controller retirement.
func (m *Manager) RespawnPane(ctx context.Context, role string, expected Binding, nextRole, generation string, argv ...string) (Binding, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	found, err := m.lookup(ctx, role)
	if err != nil {
		return Binding{}, err
	}
	// The reserved stop command can exit between the two snapshots.
	if found.Dead {
		expected.Dead = true
	}
	if found != expected || found.Adopted || found.ServerPID == "" || found.PID == "" || !identifier.MatchString(nextRole) {
		return Binding{}, ErrAmbiguous
	}
	args := []string{"respawn-pane"}
	if !expected.Dead {
		args = append(args, "-k")
	}
	args = append(args, "-t", found.Pane, "-c", m.cwd)
	if len(argv) == 0 {
		args = append(args, "/bin/sh", "-c", "exit 0")
	} else {
		args = append(args, paneCommand(argv))
	}
	args = append(args, ";", "set-option", "-w", "-t", found.Window, "@agt_role", nextRole,
		";", "set-option", "-w", "-t", found.Window, "@agt_binding", generation,
		";", "set-option", "-w", "-t", found.Window, "@agt_pane", found.Pane)
	if _, err = m.run(ctx, args...); err != nil {
		return Binding{}, err
	}
	return m.lookup(ctx, nextRole)
}

// SwapStage keeps the old slot and removes only the old managed pane in
// the same tmux command queue. Sibling panes keep their original window.
func (m *Manager) SwapStage(ctx context.Context, role, stage string, old, staged Binding) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	windows, err := m.OverviewWindows(ctx)
	if err != nil {
		return err
	}
	if windows[role] != old || windows[stage] != staged || old.Window == staged.Window || old.Adopted || staged.Adopted || staged.Dead {
		return ErrAmbiguous
	}
	return m.stopPaneLocked(ctx, old, []string{"swap-window", "-d", "-s", staged.Window, "-t", old.Window, ";"})
}
