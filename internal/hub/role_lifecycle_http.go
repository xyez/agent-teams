package hub

import "net/http"

func (a api) commanderRoleLifecycle(w http.ResponseWriter, r *http.Request, action string) {
	var input struct {
		binding
		Resume bool `json:"resume,omitempty"`
	}
	if action != "recycle" {
		var plain binding
		if err := decode(w, r, &plain); err != nil {
			reply(w, 0, nil, err)
			return
		}
		input.binding = plain
	} else {
		if err := decode(w, r, &input); err != nil {
			reply(w, 0, nil, err)
			return
		}
	}
	result, err := a.h.CommanderRoleLifecycle(r.Context(), boundActor(r, input.RoleID, input.Generation), pathID(r, "role"), action, RoleLifecycleOptions{Resume: input.Resume})
	if result != nil && err != nil {
		writeJSON(w, http.StatusConflict, map[string]any{"ok": false, "output": result.Output, "error": err.Error()})
		return
	}
	reply(w, http.StatusOK, result, err)
}
