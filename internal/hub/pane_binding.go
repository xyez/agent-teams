package hub

import (
	"fmt"
	"net/http"
	"strconv"

	"agent-teams/internal/adapter"
)

func (a api) paneBinding(w http.ResponseWriter, r *http.Request) {
	pane := r.PathValue("pane")
	panePID, err := strconv.ParseInt(r.URL.Query().Get("pane_pid"), 10, 64)
	if err != nil || panePID < 1 {
		reply(w, 0, nil, fmt.Errorf("%w: pane PID required", ErrInvalid))
		return
	}
	serverPID, err := strconv.ParseInt(r.URL.Query().Get("server_pid"), 10, 64)
	if err != nil || serverPID < 1 {
		reply(w, 0, nil, fmt.Errorf("%w: server PID required", ErrInvalid))
		return
	}

	var binding adapter.Binding
	err = a.h.store.Reader().QueryRowContext(r.Context(), `
		SELECT i.workspace_id,i.role_id,i.generation FROM instances i
		JOIN roles r ON r.id=i.role_id AND r.current_generation=i.generation AND r.deleted_at IS NULL
		JOIN workspaces w ON w.id=i.workspace_id AND w.deleted_at IS NULL
		WHERE i.tmux_pane=? AND i.status <> 'offline'
		AND json_extract(i.process_json,'$.adopted')=1
		AND json_extract(i.process_json,'$.tmux_server_pid')=?
		AND json_extract(i.process_json,'$.pane_pid')=?`, pane, serverPID, panePID).
		Scan(&binding.WorkspaceID, &binding.RoleID, &binding.Generation)
	reply(w, http.StatusOK, binding, notFound(err))
}
