package tmux

import (
	"context"
	"errors"
	"strings"
)

// RefreshOverview replaces only an existing live, ownership-checked top pane.
// It never creates an overview or respawns a role or user pane.
func (m *Manager) RefreshOverview(ctx context.Context, workspace int64, argv ...string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	binding, err := m.lookup(ctx, "top")
	if errors.Is(err, ErrMissing) {
		// Distinguish a missing overview from a session owned by another tool.
		_, err = m.hasSession(ctx)
		return false, err
	}
	if err != nil {
		return false, err
	}
	if binding.Dead {
		return false, nil
	}
	if binding.Generation != OverviewBinding(workspace) {
		return false, ErrAmbiguous
	}
	if len(argv) == 0 || argv[0] == "" {
		return false, errors.New("missing overview launch command")
	}
	quoted := make([]string, len(argv))
	for i, arg := range argv {
		quoted[i] = shellQuote(arg)
	}
	_, err = m.run(ctx, "respawn-pane", "-k", "-t", binding.Pane, "-c", m.cwd, "exec "+strings.Join(quoted, " "))
	return err == nil, err
}
