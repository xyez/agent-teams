package hub

import (
	"net/http"
	"strconv"
)

func (a api) commanderRoles(w http.ResponseWriter, r *http.Request) {
	role, _ := strconv.ParseInt(r.URL.Query().Get("role_id"), 10, 64)
	generation, _ := strconv.ParseInt(r.URL.Query().Get("generation"), 10, 64)
	out, err := a.h.CommanderRoles(r.Context(), boundActor(r, role, generation))
	reply(w, 200, out, err)
}

func (a api) commanderUpdateRole(w http.ResponseWriter, r *http.Request) {
	var in struct {
		binding
		RoleUpdate
	}
	if err := decode(w, r, &in); err != nil {
		reply(w, 0, nil, err)
		return
	}
	result, err := a.h.CommanderUpdateRole(r.Context(), boundActor(r, in.RoleID, in.Generation), pathID(r, "role"), in.RoleUpdate)
	reply(w, http.StatusOK, result, err)
}

func (a api) commanderCreateTask(w http.ResponseWriter, r *http.Request) {
	var in struct {
		binding
		TaskSpec
	}
	if err := decode(w, r, &in); err != nil {
		reply(w, 0, nil, err)
		return
	}
	id, err := a.h.CommanderCreateTask(r.Context(), boundActor(r, in.RoleID, in.Generation), in.TaskSpec)
	idReply(w, 201, id, err)
}

func (a api) commanderAmendTask(w http.ResponseWriter, r *http.Request) {
	var in struct {
		binding
		TaskAmendment
		Version int64 `json:"contract_version"`
	}
	if err := decode(w, r, &in); err != nil {
		reply(w, 0, nil, err)
		return
	}
	success(w, a.h.CommanderAmend(r.Context(), boundActor(r, in.RoleID, in.Generation), pathID(r, "task"), in.Version, in.TaskAmendment))
}

func (a api) commanderCreateRole(w http.ResponseWriter, r *http.Request) {
	var input struct {
		binding
		RoleCreate
	}
	if err := decode(w, r, &input); err != nil {
		reply(w, 0, nil, err)
		return
	}
	result, err := a.h.CommanderCreateRole(r.Context(), boundActor(r, input.RoleID, input.Generation), input.RoleCreate)
	reply(w, http.StatusCreated, result, err)
}

func (a api) commanderDeleteRole(w http.ResponseWriter, r *http.Request) {
	var input binding
	if err := decode(w, r, &input); err != nil {
		reply(w, 0, nil, err)
		return
	}
	result, err := a.h.CommanderDeleteRole(r.Context(), boundActor(r, input.RoleID, input.Generation), pathID(r, "role"))
	reply(w, http.StatusOK, result, err)
}

func (a api) commanderCancelTask(w http.ResponseWriter, r *http.Request) {
	var input struct {
		binding
		Version  int64  `json:"contract_version"`
		Evidence string `json:"evidence"`
	}
	if err := decode(w, r, &input); err != nil {
		reply(w, 0, nil, err)
		return
	}
	success(w, a.h.CommanderCancelTask(r.Context(), boundActor(r, input.RoleID, input.Generation), pathID(r, "task"), input.Version, input.Evidence))
}
