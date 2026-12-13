package hub

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
)

func (a api) mcpTools(w http.ResponseWriter, r *http.Request) {
	role, roleErr := strconv.ParseInt(r.URL.Query().Get("role_id"), 10, 64)
	generation, genErr := strconv.ParseInt(r.URL.Query().Get("generation"), 10, 64)
	if roleErr != nil || genErr != nil || role < 1 || generation < 1 {
		reply(w, 0, nil, fmt.Errorf("%w: positive role_id and generation required", ErrInvalid))
		return
	}
	catalog, err := a.h.mcpTools(r.Context(), boundActor(r, role, generation))
	reply(w, http.StatusOK, catalog, err)
}

func (a api) mcpCall(w http.ResponseWriter, r *http.Request) {
	var input struct {
		binding
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := decode(w, r, &input); err != nil {
		reply(w, 0, nil, err)
		return
	}
	if input.RoleID < 1 || input.Generation < 1 || input.Name == "" {
		reply(w, 0, nil, fmt.Errorf("%w: bound instance and tool name required", ErrInvalid))
		return
	}
	writeJSON(w, http.StatusOK, a.h.mcpCall(r.Context(), boundActor(r, input.RoleID, input.Generation), input.Name, input.Arguments))
}
