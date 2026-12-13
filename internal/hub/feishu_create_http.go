package hub

import "net/http"

func (a api) createFeishuGroup(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Name string `json:"name"`
	}
	if err := decode(w, r, &input); err != nil {
		reply(w, 0, nil, err)
		return
	}
	result, err := a.h.CreateFeishuGroup(r.Context(), workspaceID(r), input.Name)
	feishuGroupReply(w, result, err)
}

func (a api) commanderCreateFeishuGroup(w http.ResponseWriter, r *http.Request) {
	var input struct {
		binding
		Name string `json:"name"`
	}
	if err := decode(w, r, &input); err != nil {
		reply(w, 0, nil, err)
		return
	}
	result, err := a.h.CommanderCreateFeishuGroup(r.Context(), boundActor(r, input.RoleID, input.Generation), input.Name)
	feishuGroupReply(w, result, err)
}

func feishuGroupReply(w http.ResponseWriter, result FeishuGroupResult, err error) {
	if err != nil && result.ChatID != "" {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"chat_id": result.ChatID, "error": err.Error()})
		return
	}
	reply(w, http.StatusOK, result, err)
}
