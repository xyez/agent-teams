package tmux

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
)

// PaneInfo identifies the running command before it is bound to an AGT role.
type PaneInfo struct {
	Binding
	CWD     string
	Command string
	Managed bool
}

func (m *Manager) InspectPane(ctx context.Context, pane string) (PaneInfo, error) {
	if !paneID.MatchString(pane) {
		return PaneInfo{}, fmt.Errorf("invalid tmux pane %q", pane)
	}
	const format = "#{pane_id}\t#{window_id}\t#{pane_dead}\t#{pane_pid}\t#{pid}\t#{pane_current_command}\t#{@agt_role}\t#{@agt_binding}\t#{@agt_pane}\t#{@agt_hub_socket}\t#{pane_current_path}"
	out, err := m.run(ctx, "display-message", "-p", "-t", pane, format)
	if err != nil {
		if strings.Contains(err.Error(), "can't find pane") || strings.Contains(err.Error(), "no server running") {
			return PaneInfo{}, ErrMissing
		}
		return PaneInfo{}, err
	}
	fields := strings.SplitN(strings.TrimSuffix(out, "\n"), "\t", 11)
	if len(fields) != 11 || fields[0] != pane || !windowID.MatchString(fields[1]) || (fields[2] != "0" && fields[2] != "1") {
		return PaneInfo{}, ErrMissing
	}
	return PaneInfo{
		Binding: Binding{Window: fields[1], Pane: pane, Dead: fields[2] == "1", PID: fields[3], ServerPID: fields[4], Generation: fields[7]},
		Command: fields[5], CWD: fields[10],
		Managed: fields[6] != "" || fields[7] != "" || fields[8] != "" || fields[9] != "",
	}, nil
}

type adoptionRecord struct {
	Linked          bool
	Name            string
	AutomaticRename string
	AllowRename     string
}

// Adopt links an existing window to the AGT session without moving or
// restarting the pane. Other panes in the same window remain unmanaged.
func (m *Manager) Adopt(ctx context.Context, pane, role, generation, display, hubSocket string) (Binding, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !identifier.MatchString(role) || generation == "" || !filepath.IsAbs(hubSocket) {
		return Binding{}, errors.New("invalid tmux adoption binding")
	}
	inspected, err := m.InspectPane(ctx, pane)
	if err != nil {
		return Binding{}, err
	}
	if inspected.Dead {
		return Binding{}, ErrDead
	}
	if inspected.Managed {
		return Binding{}, fmt.Errorf("pane %s already belongs to a managed window: %w", pane, ErrAmbiguous)
	}
	if _, err := m.lookup(ctx, role); !errors.Is(err, ErrMissing) {
		if err == nil {
			return Binding{}, ErrAmbiguous
		}
		return Binding{}, err
	}
	exists, err := m.hasSession(ctx)
	if err != nil {
		return Binding{}, err
	}
	if !exists {
		return Binding{}, errors.New("AGT tmux session does not exist")
	}

	window := inspected.Window
	windows, err := m.run(ctx, "list-windows", "-t", "="+m.session+":", "-F", "#{window_id}")
	if err != nil {
		return Binding{}, err
	}
	original := adoptionRecord{Linked: !strings.Contains("\n"+windows, "\n"+window+"\n")}
	name, err := m.run(ctx, "display-message", "-p", "-t", pane, "#{window_name}")
	if err != nil {
		return Binding{}, err
	}
	original.Name = strings.TrimSuffix(name, "\n")
	for _, option := range []struct {
		name  string
		value *string
	}{
		{"automatic-rename", &original.AutomaticRename},
		{"allow-rename", &original.AllowRename},
	} {
		value, err := m.run(ctx, "show-options", "-wqv", "-t", window, option.name)
		if err != nil {
			return Binding{}, err
		}
		*option.value = strings.TrimSuffix(value, "\n")
	}
	record, err := json.Marshal(original)
	if err != nil {
		return Binding{}, err
	}

	if original.Linked {
		if _, err := m.run(ctx, "link-window", "-d", "-s", window, "-t", "="+m.session+":"); err != nil {
			return Binding{}, err
		}
	}
	attached := false
	defer func() {
		if !attached {
			_ = m.releaseAdopted(context.WithoutCancel(ctx), inspected.Binding, original)
		}
	}()
	_, err = m.run(ctx, "set-option", "-w", "-t", window, "@agt_adopted", string(record),
		";", "set-option", "-w", "-t", window, "@agt_role", role,
		";", "set-option", "-w", "-t", window, "@agt_binding", generation,
		";", "set-option", "-w", "-t", window, "@agt_pane", pane,
		";", "set-option", "-p", "-t", pane, "@agt_hub_socket", hubSocket,
		";", "set-option", "-w", "-t", window, "automatic-rename", "off",
		";", "set-option", "-w", "-t", window, "allow-rename", "off")
	if err != nil {
		return Binding{}, err
	}

	binding, err := m.lookup(ctx, role)
	if err != nil {
		return Binding{}, err
	}
	if binding.Pane != pane || binding.PID != inspected.PID || binding.Dead || binding.Generation != generation {
		return Binding{}, ErrAmbiguous
	}
	binding, err = m.setDisplayName(ctx, binding, display)
	attached = err == nil
	return binding, err
}

// Unadopt releases ownership without closing the native process or its window.
func (m *Manager) Unadopt(ctx context.Context, role string, expected Binding) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	found, err := m.lookup(ctx, role)
	if err != nil {
		return err
	}
	if found.Pane != expected.Pane || found.Window != expected.Window ||
		found.PID != expected.PID || found.Generation != expected.Generation {
		return ErrAmbiguous
	}
	return m.unadoptLocked(ctx, found)
}

func (m *Manager) unadoptLocked(ctx context.Context, binding Binding) error {
	if !binding.Adopted {
		return ErrAmbiguous
	}
	out, err := m.run(ctx, "show-options", "-wqv", "-t", binding.Window, "@agt_adopted")
	if err != nil {
		return err
	}
	var original adoptionRecord
	if err := json.Unmarshal([]byte(out), &original); err != nil {
		return err
	}
	return m.releaseAdopted(ctx, binding, original)
}

func (m *Manager) releaseAdopted(ctx context.Context, binding Binding, original adoptionRecord) error {
	window, pane := binding.Window, binding.Pane
	// Clear markers before preserving the existing user window. Unlinking an
	// adopted window must not use -k, even if its original session went away.
	args := []string{"set-option", "-wu", "-t", window, "@agt_adopted",
		";", "set-option", "-wu", "-t", window, "@agt_role",
		";", "set-option", "-wu", "-t", window, "@agt_binding",
		";", "set-option", "-wu", "-t", window, "@agt_pane"}
	if current, err := m.InspectPane(ctx, pane); err == nil && current.Window == window {
		args = append(args, ";", "set-option", "-pu", "-t", pane, "@agt_hub_socket")
	} else if err != nil && !errors.Is(err, ErrMissing) {
		return err
	}
	_, err := m.run(ctx, args...)
	if err != nil {
		return err
	}
	if _, err := m.setDisplayName(ctx, binding, original.Name); err != nil {
		return err
	}
	for _, option := range []struct{ name, value string }{
		{"automatic-rename", original.AutomaticRename},
		{"allow-rename", original.AllowRename},
	} {
		args := []string{"set-option", "-w", "-t", window, option.name, option.value}
		if option.value == "" {
			args = []string{"set-option", "-wu", "-t", window, option.name}
		}
		if _, err := m.run(ctx, args...); err != nil {
			return err
		}
	}
	if original.Linked {
		if _, err := m.run(ctx, "unlink-window", "-t", "="+m.session+":"+window); err != nil && !strings.Contains(err.Error(), "only linked") {
			return err
		}
	}
	return nil
}
