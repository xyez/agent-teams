package hub

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"

	"agent-teams/internal/adapter"
)

type api struct{ h *Hub }

func NewHTTPHandler(h *Hub) http.Handler {
	a := api{h}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/workspaces/{workspace}/mcp/tools", a.mcpTools)
	mux.HandleFunc("POST /v1/workspaces/{workspace}/mcp/call", a.mcpCall)
	mux.HandleFunc("GET /v1/workspaces/{workspace}/commander/roles", a.commanderRoles)
	mux.HandleFunc("POST /v1/workspaces/{workspace}/commander/roles", a.commanderCreateRole)
	mux.HandleFunc("POST /v1/workspaces/{workspace}/commander/roles/{role}/delete", a.commanderDeleteRole)
	for _, action := range []string{"spawn", "recycle", "retire"} {
		mux.HandleFunc("POST /v1/workspaces/{workspace}/commander/roles/{role}/"+action, func(w http.ResponseWriter, r *http.Request) { a.commanderRoleLifecycle(w, r, action) })
	}
	mux.HandleFunc("POST /v1/workspaces/{workspace}/commander/roles/{role}", a.commanderUpdateRole)
	mux.HandleFunc("POST /v1/workspaces/{workspace}/commander/tasks", a.commanderCreateTask)
	mux.HandleFunc("POST /v1/workspaces/{workspace}/commander/tasks/{task}/amend", a.commanderAmendTask)
	mux.HandleFunc("POST /v1/workspaces/{workspace}/commander/tasks/{task}/cancel", a.commanderCancelTask)
	mux.HandleFunc("POST /v1/workspaces/{workspace}/feishu/create-group", a.createFeishuGroup)
	mux.HandleFunc("POST /v1/workspaces/{workspace}/commander/feishu/create-group", a.commanderCreateFeishuGroup)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, http.StatusOK, map[string]bool{"ok": true}) })
	mux.HandleFunc("GET /v1/panes/{pane}/binding", a.paneBinding)
	mux.HandleFunc("/v1/workspaces", a.workspaces)
	mux.HandleFunc("/v1/workspaces/{workspace}", a.workspace)
	mux.HandleFunc("/v1/workspaces/{workspace}/roles", a.roles)
	mux.HandleFunc("/v1/workspaces/{workspace}/roles/{role}", a.role)
	mux.HandleFunc("GET /v1/workspaces/{workspace}/roles/{role}/inbox", a.inbox)
	mux.HandleFunc("GET /v1/workspaces/{workspace}/roles/{role}/prompts", a.promptList)
	mux.HandleFunc("GET /v1/workspaces/{workspace}/roles/{role}/recovery", a.recovery)
	mux.HandleFunc("/v1/workspaces/{workspace}/messages", a.messages)
	mux.HandleFunc("POST /v1/workspaces/{workspace}/messages/ack", a.ack)
	mux.HandleFunc("POST /v1/workspaces/{workspace}/messages/act", a.actInbox)
	mux.HandleFunc("POST /v1/workspaces/{workspace}/messages/{message}/activation", a.activation)
	mux.HandleFunc("POST /v1/workspaces/{workspace}/tasks", a.createTask)
	mux.HandleFunc("GET /v1/workspaces/{workspace}/tasks", a.listTasks)
	mux.HandleFunc("GET /v1/workspaces/{workspace}/dashboard", a.dashboard)
	mux.HandleFunc("GET /v1/workspaces/{workspace}/roles/{role}/instances/current", a.currentInstance)
	mux.HandleFunc("GET /v1/workspaces/{workspace}/tasks/{task}", a.task)
	mux.HandleFunc("POST /v1/workspaces/{workspace}/tasks/{task}/{action}", a.taskAction)
	mux.HandleFunc("POST /v1/workspaces/{workspace}/tasks/{task}/amend", a.amendTask)
	mux.HandleFunc("POST /v1/workspaces/{workspace}/roles/{role}/instances/{action}", a.instance)
	mux.HandleFunc("POST /v1/workspaces/{workspace}/roles/{role}/instances/retire", func(w http.ResponseWriter, r *http.Request) { a.retireInstance(w, r, false) })
	mux.HandleFunc("POST /v1/workspaces/{workspace}/roles/{role}/instances/retired", func(w http.ResponseWriter, r *http.Request) { a.retireInstance(w, r, true) })
	mux.HandleFunc("POST /v1/workspaces/{workspace}/prompts", a.openPrompt)
	mux.HandleFunc("POST /v1/workspaces/{workspace}/prompts/{prompt}/answer", a.answerPrompt)
	mux.HandleFunc("GET /v1/workspaces/{workspace}/events", a.events)
	mux.HandleFunc("POST /v1/workspaces/{workspace}/events", a.publishEvent)
	mux.HandleFunc("GET /v1/workspaces/{workspace}/events/subscribe", a.subscribe)
	return mux
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func reply(w http.ResponseWriter, status int, value any, err error) {
	if err == nil {
		writeJSON(w, status, value)
		return
	}
	status, code, text := apiError(err)
	writeJSON(w, status, map[string]string{"code": code, "error": text})
}

func apiError(err error) (status int, code, text string) {
	code, text = "internal", "internal error"
	var sqliteError interface{ Code() int }
	switch {
	case errors.Is(err, ErrConflict):
		status, code, text = http.StatusConflict, "conflict", err.Error()
	case errors.Is(err, ErrNotFound):
		status, code, text = http.StatusNotFound, "not_found", err.Error()
	case errors.Is(err, ErrInvalid):
		status, code, text = http.StatusBadRequest, "invalid", err.Error()
	case errors.As(err, &sqliteError) && sqliteError.Code()&0xff == 19:
		status, code, text = http.StatusConflict, "conflict", "database constraint rejected the request"
	default:
		status = http.StatusInternalServerError
		log.Printf("hub request failed (%T): %v", err, err)
	}
	return status, code, text
}

func decode(w http.ResponseWriter, r *http.Request, out any) error {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	d.DisallowUnknownFields()
	if err := d.Decode(out); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return fmt.Errorf("%w: expected one JSON object", ErrInvalid)
	}
	return nil
}

func pathID(r *http.Request, name string) int64 {
	id, _ := strconv.ParseInt(r.PathValue(name), 10, 64)
	return id
}

func routeIDs(r *http.Request, names ...string) error {
	for _, name := range names {
		if pathID(r, name) <= 0 {
			return fmt.Errorf("%w: positive %s ID required", ErrInvalid, name)
		}
	}
	return nil
}

func workspaceID(r *http.Request) int64 { return pathID(r, "workspace") }
func idReply(w http.ResponseWriter, status int, id int64, err error) {
	reply(w, status, map[string]int64{"id": id}, err)
}
func success(w http.ResponseWriter, err error) {
	reply(w, http.StatusOK, map[string]bool{"ok": true}, err)
}
func badMethod(w http.ResponseWriter, methods string) {
	w.Header().Set("Allow", methods)
	writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
}
func boundActor(r *http.Request, role, generation int64) Actor {
	return Actor{WorkspaceID: workspaceID(r), RoleID: role, Generation: generation}
}

type binding struct {
	RoleID     int64 `json:"role_id"`
	Generation int64 `json:"generation"`
}

func page(r *http.Request, header bool) (int64, int, error) {
	query := r.URL.Query()
	cursor := query.Get("after")
	if header && cursor == "" {
		cursor = r.Header.Get("Last-Event-ID")
	}
	var after int64
	var err error
	if cursor != "" {
		after, err = strconv.ParseInt(cursor, 10, 64)
	}
	if err != nil || after < 0 {
		return 0, 0, fmt.Errorf("%w: invalid cursor", ErrInvalid)
	}
	limit := 50
	if raw := query.Get("limit"); raw != "" {
		limit, err = strconv.Atoi(raw)
	}
	if err != nil || limit < 1 || limit > 100 {
		return 0, 0, fmt.Errorf("%w: limit must be between 1 and 100", ErrInvalid)
	}
	return after, limit, nil
}

func requestActor(r *http.Request) (Actor, error) {
	if err := routeIDs(r, "workspace", "role"); err != nil {
		return Actor{}, err
	}
	gen, err := strconv.ParseInt(r.URL.Query().Get("generation"), 10, 64)
	if err != nil || gen < 1 {
		return Actor{}, fmt.Errorf("%w: positive generation required", ErrInvalid)
	}
	return boundActor(r, pathID(r, "role"), gen), nil
}

func (a api) workspaces(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		out, err := a.h.Workspaces(r.Context())
		reply(w, 200, out, err)
	case http.MethodPost:
		var in Workspace
		if err := decode(w, r, &in); err != nil {
			reply(w, 0, nil, err)
			return
		}
		in.ID = 0
		id, err := a.h.PutWorkspace(r.Context(), in)
		idReply(w, 201, id, err)
	default:
		badMethod(w, "GET, POST")
	}
}
func (a api) workspace(w http.ResponseWriter, r *http.Request) {
	if err := routeIDs(r, "workspace"); err != nil {
		reply(w, 0, nil, err)
		return
	}
	switch r.Method {
	case http.MethodGet:
		out, err := a.h.Workspace(r.Context(), workspaceID(r))
		reply(w, 200, out, err)
	case http.MethodPut:
		var in Workspace
		if err := decode(w, r, &in); err != nil {
			reply(w, 0, nil, err)
			return
		}
		in.ID = workspaceID(r)
		id, err := a.h.PutWorkspace(r.Context(), in)
		idReply(w, 200, id, err)
	case http.MethodDelete:
		success(w, a.h.DeleteWorkspace(r.Context(), workspaceID(r)))
	default:
		badMethod(w, "GET, PUT, DELETE")
	}
}
func (a api) roles(w http.ResponseWriter, r *http.Request) {
	if err := routeIDs(r, "workspace"); err != nil {
		reply(w, 0, nil, err)
		return
	}
	switch r.Method {
	case http.MethodGet:
		out, err := a.h.Roles(r.Context(), workspaceID(r))
		reply(w, 200, out, err)
	case http.MethodPost:
		var in Role
		if err := decode(w, r, &in); err != nil {
			reply(w, 0, nil, err)
			return
		}
		in.ID, in.WorkspaceID = 0, workspaceID(r)
		id, err := a.h.PutRole(r.Context(), in)
		idReply(w, 201, id, err)
	default:
		badMethod(w, "GET, POST")
	}
}
func (a api) role(w http.ResponseWriter, r *http.Request) {
	if err := routeIDs(r, "workspace", "role"); err != nil {
		reply(w, 0, nil, err)
		return
	}
	id := pathID(r, "role")
	switch r.Method {
	case http.MethodGet:
		out, err := a.h.Role(r.Context(), workspaceID(r), id)
		reply(w, 200, out, err)
	case http.MethodPut:
		var in Role
		if err := decode(w, r, &in); err != nil {
			reply(w, 0, nil, err)
			return
		}
		in.ID, in.WorkspaceID = id, workspaceID(r)
		id, err := a.h.PutRole(r.Context(), in)
		idReply(w, 200, id, err)
	case http.MethodDelete:
		success(w, a.h.DeleteRole(r.Context(), workspaceID(r), id))
	default:
		badMethod(w, "GET, PUT, DELETE")
	}
}

type messageView struct {
	ID                 int64           `json:"id"`
	TaskID             int64           `json:"task_id,omitempty"`
	SenderRoleID       int64           `json:"sender_role_id,omitempty"`
	RecipientRoleID    int64           `json:"recipient_role_id"`
	State              string          `json:"state"`
	NotifiedGeneration int64           `json:"notified_generation,omitempty"`
	RetryAt            string          `json:"retry_at,omitempty"`
	Payload            json.RawMessage `json:"payload"`
	TaskPolicy         json.RawMessage `json:"task_policy,omitempty"`
}

func messagesView(rows []Message) []messageView {
	out := make([]messageView, 0, len(rows))
	for _, m := range rows {
		out = append(out, messageView{m.ID, m.TaskID.Int64, m.SenderRoleID.Int64, m.RecipientRoleID, m.State, m.NotifiedGeneration.Int64, m.RetryAt.String, m.Payload, m.TaskPolicy})
	}
	return out
}
func (a api) messages(w http.ResponseWriter, r *http.Request) {
	if err := routeIDs(r, "workspace"); err != nil {
		reply(w, 0, nil, err)
		return
	}
	switch r.Method {
	case http.MethodPost:
		var in struct {
			binding
			MessageSpec
		}
		if err := decode(w, r, &in); err != nil {
			reply(w, 0, nil, err)
			return
		}
		in.Key = r.Header.Get("Idempotency-Key")
		id, err := a.h.Send(r.Context(), boundActor(r, in.RoleID, in.Generation), in.MessageSpec)
		idReply(w, 201, id, err)
	case http.MethodGet:
		after, limit, err := page(r, false)
		if err != nil {
			reply(w, 0, nil, err)
			return
		}
		rows, err := a.h.store.Reader().QueryContext(r.Context(), "SELECT "+messageFields+
			" FROM messages WHERE workspace_id=? AND id>? ORDER BY id LIMIT ?", workspaceID(r), after, limit)
		if err != nil {
			reply(w, 0, nil, err)
			return
		}
		out, err := readRows(rows, func(row scanner) (Message, error) { return readMessage(row) })
		reply(w, 200, messagesView(out), err)
	default:
		badMethod(w, "GET, POST")
	}
}
func (a api) inbox(w http.ResponseWriter, r *http.Request) {
	actor, err := requestActor(r)
	if err != nil {
		reply(w, 0, nil, err)
		return
	}
	after, limit, err := page(r, false)
	if err != nil {
		reply(w, 0, nil, err)
		return
	}
	if r.URL.Query().Get("roster") == "1" {
		rows, roster, err := a.h.instanceInbox(r.Context(), actor, after, limit, true)
		reply(w, 200, struct {
			Items  []messageView     `json:"items"`
			Roster []inboxRosterRole `json:"roster,omitempty"`
		}{messagesView(rows), roster}, err)
		return
	}
	rows, err := a.h.InstanceInbox(r.Context(), actor, after, limit)
	reply(w, 200, messagesView(rows), err)
}
func (a api) ack(w http.ResponseWriter, r *http.Request) {
	if err := routeIDs(r, "workspace"); err != nil {
		reply(w, 0, nil, err)
		return
	}
	var in struct {
		binding
		IDs []int64 `json:"ids"`
	}
	if err := decode(w, r, &in); err != nil {
		reply(w, 0, nil, err)
		return
	}
	success(w, a.h.AcknowledgeMany(r.Context(), boundActor(r, in.RoleID, in.Generation), in.IDs))
}
func (a api) actInbox(w http.ResponseWriter, r *http.Request) {
	if err := routeIDs(r, "workspace"); err != nil {
		reply(w, 0, nil, err)
		return
	}
	var input struct {
		binding
		IDs []int64 `json:"ids"`
	}
	if err := decode(w, r, &input); err != nil {
		reply(w, 0, nil, err)
		return
	}
	success(w, a.h.ActMany(r.Context(), boundActor(r, input.RoleID, input.Generation), input.IDs))
}

func (a api) activation(w http.ResponseWriter, r *http.Request) {
	if err := routeIDs(r, "workspace", "message"); err != nil {
		reply(w, 0, nil, err)
		return
	}
	var in struct {
		binding
		Activation
	}
	if err := decode(w, r, &in); err != nil {
		reply(w, 0, nil, err)
		return
	}
	success(w, a.h.RecordActivation(r.Context(), boundActor(r, in.RoleID, in.Generation), pathID(r, "message"), in.Activation))
}
func (a api) createTask(w http.ResponseWriter, r *http.Request) {
	if err := routeIDs(r, "workspace"); err != nil {
		reply(w, 0, nil, err)
		return
	}
	var in TaskSpec
	if err := decode(w, r, &in); err != nil {
		reply(w, 0, nil, err)
		return
	}
	id, err := a.h.CreateTask(r.Context(), workspaceID(r), in)
	idReply(w, 201, id, err)
}
func (a api) task(w http.ResponseWriter, r *http.Request) {
	if err := routeIDs(r, "workspace", "task"); err != nil {
		reply(w, 0, nil, err)
		return
	}
	out, err := a.h.Task(r.Context(), workspaceID(r), pathID(r, "task"))
	reply(w, 200, out, err)
}
func (a api) amendTask(w http.ResponseWriter, r *http.Request) {
	if err := routeIDs(r, "workspace", "task"); err != nil {
		reply(w, 0, nil, err)
		return
	}
	var input struct {
		binding
		Version int64 `json:"contract_version"`
		TaskAmendment
	}
	if err := decode(w, r, &input); err != nil {
		reply(w, 0, nil, err)
		return
	}
	actor := boundActor(r, input.RoleID, input.Generation)
	if actor.RoleID == 0 && actor.Generation != 0 {
		reply(w, 0, nil, fmt.Errorf("%w: instance generation requires a role", ErrInvalid))
		return
	}
	if actor.RoleID != 0 || actor.Generation != 0 {
		reply(w, 0, nil, fmt.Errorf("%w: operator action cannot be submitted as an instance", ErrConflict))
		return
	}
	success(w, a.h.Amend(r.Context(), actor.WorkspaceID, pathID(r, "task"), input.Version, input.TaskAmendment))
}

func (a api) taskAction(w http.ResponseWriter, r *http.Request) {
	if err := routeIDs(r, "workspace", "task"); err != nil {
		reply(w, 0, nil, err)
		return
	}
	var in struct {
		binding
		Version   int64           `json:"contract_version"`
		MessageID int64           `json:"message_id"`
		Evidence  string          `json:"evidence"`
		Handoff   json.RawMessage `json:"handoff"`
	}
	if err := decode(w, r, &in); err != nil {
		reply(w, 0, nil, err)
		return
	}
	ctx := r.Context()
	actor := boundActor(r, in.RoleID, in.Generation)
	if actor.RoleID == 0 && actor.Generation != 0 {
		reply(w, 0, nil, fmt.Errorf("%w: instance generation requires a role", ErrInvalid))
		return
	}
	id := pathID(r, "task")
	var err error
	switch r.PathValue("action") {
	case "claim":
		err = a.h.Claim(ctx, actor, id, in.Version)
	case "block":
		err = a.h.BlockWithMessage(ctx, actor, id, in.Version, in.MessageID, in.Evidence)
	case "unblock":
		err = a.h.Unblock(ctx, actor, id, in.Version)
	case "deliver":
		err = a.h.DeliverWithMessage(ctx, actor, id, in.Version, in.MessageID, in.Evidence)
	case "close":
		err = a.h.CloseWithMessage(ctx, actor, id, in.Version, in.MessageID)
	case "return":
		err = a.h.ReturnTask(ctx, actor, id, in.Version, in.MessageID, in.Evidence)
	case "cancel", "request-cancel", "reopen":
		if actor.RoleID != 0 || actor.Generation != 0 {
			err = fmt.Errorf("%w: operator action cannot be submitted as an instance", ErrConflict)
			break
		}
		switch r.PathValue("action") {
		case "cancel":
			err = a.h.Cancel(ctx, actor.WorkspaceID, id, in.Version, in.Evidence)
		case "request-cancel":
			err = a.h.RequestCancellation(ctx, actor.WorkspaceID, id, in.Version)
		case "reopen":
			err = a.h.Reopen(ctx, actor.WorkspaceID, id, in.Version, in.Handoff)
		}
	default:
		err = ErrNotFound
	}
	success(w, err)
}
func (a api) instance(w http.ResponseWriter, r *http.Request) {
	if err := routeIDs(r, "workspace", "role"); err != nil {
		reply(w, 0, nil, err)
		return
	}
	var in struct {
		InstanceSpec
		Generation int64              `json:"generation"`
		Handoff    json.RawMessage    `json:"handoff"`
		Activation InstanceActivation `json:"activation"`
		Callback   adapter.Callback   `json:"callback"`
	}
	if err := decode(w, r, &in); err != nil {
		reply(w, 0, nil, err)
		return
	}
	actor := boundActor(r, pathID(r, "role"), in.Generation)
	switch r.PathValue("action") {
	case "register", "activate":
		if (r.PathValue("action") == "register" && in.Generation != 0) ||
			(r.PathValue("action") == "activate" && in.Generation < 1) {
			reply(w, 0, nil, fmt.Errorf("%w: registration uses generation zero; reactivation requires prior generation", ErrConflict))
			return
		}
		out, err := a.h.activate(r.Context(), actor, in.InstanceSpec, in.Handoff, in.Activation)
		reply(w, 201, out, err)
	case "adopt":
		out, err := a.h.adoptInstance(r.Context(), actor, in.InstanceSpec, in.Activation)
		reply(w, http.StatusCreated, out, err)
	case "bind":
		success(w, a.h.bindPane(r.Context(), actor, in.Pane))
	case "callback":
		out, err := a.h.ApplyCallback(r.Context(), actor, in.Callback)
		reply(w, 200, out, err)
	case "status":
		success(w, a.h.SetInstanceStatus(r.Context(), actor, in.Status))
	default:
		reply(w, 0, nil, ErrNotFound)
	}
}
func (a api) retireInstance(w http.ResponseWriter, r *http.Request, finish bool) {
	if err := routeIDs(r, "workspace", "role"); err != nil {
		reply(w, 0, nil, err)
		return
	}
	var in struct {
		Generation     int64  `json:"generation"`
		Pane           string `json:"pane"`
		ConfirmStopped bool   `json:"confirm_stopped"`
		Resume         bool   `json:"resume"`
	}
	if err := decode(w, r, &in); err != nil {
		reply(w, 0, nil, err)
		return
	}
	actor := boundActor(r, pathID(r, "role"), in.Generation)
	if finish {
		success(w, a.h.FinishRetire(r.Context(), actor, in.Pane))
	} else {
		success(w, a.h.retire(r.Context(), actor, in.Pane, retireOptions{confirmed: in.ConfirmStopped, resume: in.Resume}))
	}
}

func (a api) openPrompt(w http.ResponseWriter, r *http.Request) {
	if err := routeIDs(r, "workspace"); err != nil {
		reply(w, 0, nil, err)
		return
	}
	var in struct {
		binding
		PromptSpec
	}
	if err := decode(w, r, &in); err != nil {
		reply(w, 0, nil, err)
		return
	}
	id, err := a.h.OpenPrompt(r.Context(), boundActor(r, in.RoleID, in.Generation), in.PromptSpec)
	idReply(w, 201, id, err)
}
func (a api) promptList(w http.ResponseWriter, r *http.Request) {
	actor, err := requestActor(r)
	if err != nil {
		reply(w, 0, nil, err)
		return
	}
	after, limit, err := page(r, false)
	if err != nil {
		reply(w, 0, nil, err)
		return
	}
	out, err := a.h.PromptList(r.Context(), actor, after, limit)
	reply(w, 200, out, err)
}
func (a api) answerPrompt(w http.ResponseWriter, r *http.Request) {
	if err := routeIDs(r, "workspace", "prompt"); err != nil {
		reply(w, 0, nil, err)
		return
	}
	var in struct {
		binding
		Answer json.RawMessage `json:"answer"`
		Origin string          `json:"origin"`
	}
	if err := decode(w, r, &in); err != nil {
		reply(w, 0, nil, err)
		return
	}
	actor := boundActor(r, in.RoleID, in.Generation)
	out, err := a.h.AnswerPrompt(r.Context(), actor, pathID(r, "prompt"), in.Answer, in.Origin)
	reply(w, 200, out, err)
}

func (a api) recovery(w http.ResponseWriter, r *http.Request) {
	actor, err := requestActor(r)
	if err != nil {
		reply(w, 0, nil, err)
		return
	}
	out, err := a.h.Recover(r.Context(), actor)
	reply(w, 200, out, err)
}

type eventView struct {
	Seq        int64           `json:"seq"`
	RoleID     int64           `json:"role_id,omitempty"`
	InstanceID int64           `json:"instance_id,omitempty"`
	Generation int64           `json:"generation,omitempty"`
	Type       string          `json:"type"`
	EntityID   int64           `json:"entity_id"`
	Source     string          `json:"source"`
	HappenedAt string          `json:"happened_at"`
	RecordedAt string          `json:"recorded_at"`
	Data       json.RawMessage `json:"data"`
}

func eventViews(rows []Event) []eventView {
	result := make([]eventView, 0, len(rows))
	for _, e := range rows {
		result = append(result, eventView{e.Seq, e.RoleID.Int64, e.InstanceID.Int64, e.Generation.Int64, e.Type, e.EntityID, e.Source, e.HappenedAt, e.RecordedAt, e.Data})
	}
	return result
}
func (a api) events(w http.ResponseWriter, r *http.Request) {
	if err := routeIDs(r, "workspace"); err != nil {
		reply(w, 0, nil, err)
		return
	}
	after, limit, err := page(r, false)
	if err != nil {
		reply(w, 0, nil, err)
		return
	}
	events, err := a.h.Events(r.Context(), workspaceID(r), after, limit)
	reply(w, 200, eventViews(events), err)
}
func (a api) subscribe(w http.ResponseWriter, r *http.Request) {
	if err := routeIDs(r, "workspace"); err != nil {
		reply(w, 0, nil, err)
		return
	}
	after, limit, err := page(r, true)
	if err != nil {
		reply(w, 0, nil, err)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	controller := http.NewResponseController(w)
	if err := controller.Flush(); err != nil {
		return
	}
	ctx := r.Context()
	for ctx.Err() == nil {
		changed := a.h.store.Changed()
		events, err := a.h.Events(ctx, workspaceID(r), after, limit)
		if err != nil {
			return
		}
		for _, e := range eventViews(events) {
			payload, err := json.Marshal(e)
			if err != nil {
				return
			}
			if _, err := fmt.Fprintf(w, "id: %d\ndata: %s\n\n", e.Seq, payload); err != nil {
				return
			}
			after = e.Seq
		}
		if len(events) > 0 {
			if err := controller.Flush(); err != nil {
				return
			}
			continue
		}
		select {
		case <-ctx.Done():
		case <-changed:
		}
	}
}
