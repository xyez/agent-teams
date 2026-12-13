package hub

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"agent-teams/internal/policy"
	"agent-teams/internal/store"
)

type tool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Schema      map[string]any `json:"inputSchema"`
}

var integer = map[string]any{"type": "integer", "minimum": 1}
var text = map[string]any{"type": "string", "minLength": 1}
var paging = map[string]any{"after": map[string]any{"type": "integer", "minimum": 0}, "limit": map[string]any{"type": "integer", "minimum": 1, "maximum": 100}}

func properties(required []string, fields map[string]any) map[string]any {
	schema := map[string]any{"type": "object", "additionalProperties": false, "properties": fields}
	if len(required) != 0 {
		schema["required"] = required
	}
	return schema
}

func taskCreationSchema(required []string, fields map[string]any) map[string]any {
	schema := properties(required, fields)
	schema["oneOf"] = []any{map[string]any{"required": []string{"owner_role_id"}}, map[string]any{"required": []string{"pool"}}}
	if _, ok := fields["ephemeral_cli"]; ok {
		schema["oneOf"] = append(schema["oneOf"].([]any), map[string]any{"required": []string{"ephemeral_cli"}})
	}
	return schema
}

const taskIDField = "task_id"

type taskAction struct {
	action, description string
	linked, evidence    bool
}

func (t taskAction) name() string { return "task_" + t.action }

func (t taskAction) parameters() ([]string, map[string]any) {
	required := []string{taskIDField, "contract_version"}
	fields := map[string]any{taskIDField: integer, "contract_version": integer}
	if t.linked {
		fields["message_id"] = integer
	}
	if t.evidence {
		required = append(required, "evidence")
		fields["evidence"] = text
	}
	return required, fields
}

var taskActions = []taskAction{
	{"claim", "Claim a task at its current contract revision.", false, false},
	{"deliver", "Deliver evidence and optionally act on one explicitly linked, pulled message.", true, true},
	{"close", "Close a delivered task and optionally act on one explicitly linked, pulled message.", true, false},
	{"return", "Return a delivered task as its assigned reviewer and record evidence.", true, true},
	{"block", "Record evidence for a blocked task and optionally act on one explicitly linked, pulled message.", true, true},
	{"unblock", "Resume a manually blocked claimed task at its current contract revision.", false, false},
}

var tools = listTools()

func listTools() []tool {
	out := []tool{
		{"task_list", "List visible dedicated or shared-pool task summaries.", properties(nil, map[string]any{"pool": text, "state": map[string]any{"type": "string", "enum": []string{"open", "claimed", "blocked", "delivered", "closed", "cancelled"}}, "after": paging["after"], "limit": paging["limit"]})},
		{"subtask_create", "Create a second-level task as the delegated owner of a claimed parent task.", taskCreationSchema([]string{"parent_task_id", "contract_version"}, map[string]any{"parent_task_id": integer, "contract_version": integer, "owner_role_id": integer, "pool": text, "handoff": taskHandoffSchema, "prerequisites": map[string]any{"type": "array", "items": integer}, "deadline": map[string]any{"type": "string", "format": "date-time"}})},
		{"discussion_read", "Read a discussion and incremental posts as a member or commander.", properties([]string{"discussion_id"}, map[string]any{"discussion_id": integer, "after": map[string]any{"type": "integer", "minimum": 0}, "limit": map[string]any{"type": "integer", "minimum": 0, "maximum": 100, "default": 50}})},
		{"discussion_post", "Post to an open discussion within the participant round budget; hosts post at round zero.", properties([]string{"discussion_id", "body"}, map[string]any{"discussion_id": integer, "body": text})},
		{"message_send", "Send a message as the bound role. Returns its ID and idempotency key for explicit retries.", properties([]string{"to_role_id", "body"}, map[string]any{
			"to_role_id": integer, "body": text, "task_id": integer, "subject": map[string]any{"type": "string"}, "idempotency_key": map[string]any{"type": "string"},
		})},
		{"inbox_list", "List pending messages after a cursor without acknowledging them.", properties(nil, paging)},
		{"inbox_ack", "Acknowledge pulled messages without marking them acted.", properties([]string{"ids"},
			map[string]any{"ids": map[string]any{"type": "array", "minItems": 1, "maxItems": 100, "items": integer}})},
		{"inbox_act", "Settle pulled non-task messages, genuine event subscription notices, or closed/cancelled-task messages.", properties([]string{"ids"}, map[string]any{"ids": map[string]any{"type": "array", "minItems": 1, "maxItems": 100, "items": integer}})},
	}
	for _, task := range taskActions {
		required, fields := task.parameters()
		out = append(out, tool{task.name(), task.description, properties(required, fields)})
	}
	return append(out, tool{"prompt_list", "Read current-instance pending native prompts.", properties(nil, paging)})
}

var roleCLI = map[string]any{"type": "string", "enum": []string{"claude", "codex", "agy"}}
var rolePolicyFiles = map[string]any{"type": "array", "items": map[string]any{"type": "string"}}

// Handoff properties guide object-shaped contracts without restricting legacy
// scalar/array JSON or unknown object fields. The backend keeps it as RawMessage.
var taskHandoffSchema = map[string]any{
	"additionalProperties": true,
	"properties": map[string]any{
		"discussion_id": map[string]any{"type": "integer", "minimum": 1, "description": "Advisory discussion reference for claim context."},
		"title":         map[string]any{"type": "string"},
		"goal":          map[string]any{"type": "string"},
		"acceptance":    map[string]any{"type": "string"},
		"context_refs":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Background or contract path references; pointers only."},
		"owned_paths":   map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Exclusively assigned modification paths; coordination guidance, not a lock."},
	},
}

var taskReviewRole = map[string]any{"type": "string", "description": "常驻直派单仅本合同版本有效：省略继承角色审单者，指定其他角色名可覆写；仅纯只读取证可用 none，改代码或契约须升版恢复审单。临时角色沿用角色配置，不支持池任务。"}

var commanderTools = []tool{
	{"discussion_create", "Create a bounded discussion as host and notify participants.", properties([]string{"topic", "participants"}, map[string]any{
		"topic": text, "participants": map[string]any{"type": "array", "minItems": 1, "items": integer}, "max_rounds": map[string]any{"type": "integer", "minimum": 1, "maximum": 5, "default": 2}, "context_refs": map[string]any{"type": "array", "items": map[string]any{"type": "string"}}, "prompt": map[string]any{"type": "string"},
	})},
	{"discussion_close", "Close an open discussion with a resolution and optional artifact path; does not write a file.", properties([]string{"discussion_id", "resolution"}, map[string]any{"discussion_id": integer, "resolution": text, "artifact_ref": map[string]any{"type": "string"}})},

	{"task_cancel", "Cancel an unclaimed task, request claimed work to stop, or finalize a prior request with stop evidence.", properties([]string{"task_id", "contract_version"}, map[string]any{"task_id": integer, "contract_version": integer, "evidence": map[string]any{"type": "string"}})},
	{"role_spawn", "Start or reuse a workspace role through the native lifecycle controller.", properties([]string{"role_id"}, map[string]any{"role_id": integer})},
	{"role_recycle", "Recycle another workspace role without bypassing native lifecycle checks.", properties([]string{"role_id"}, map[string]any{"role_id": integer, "resume": map[string]any{"type": "boolean"}})},
	{"role_retire", "Retire another workspace role without bypassing native lifecycle checks.", properties([]string{"role_id"}, map[string]any{"role_id": integer})},
	{"role_create", "Create a role with allowed coordination and launch metadata.", properties([]string{"name", "cli"}, map[string]any{
		"name": text, "cli": roleCLI, "model": map[string]any{"type": "string", "description": "Native model; empty uses the CLI default. Apply changes to a running role with role_recycle."}, "pools": rolePolicyFiles, "duties": map[string]any{"type": "string"}, "mode": map[string]any{"type": "string", "enum": []string{"", "persistent", "on_demand"}}, "review_role": map[string]any{"type": "string"}, "subscriptions": map[string]any{}, "policy_files": rolePolicyFiles, "worktree_repo": map[string]any{"type": "string"},
	})},
	{"role_delete", "Delete another offline role without unfinished owner or reviewer tasks.", properties([]string{"role_id"}, map[string]any{"role_id": integer})},
	{"feishu_create_group", "Create and bind a workspace topic group using the configured global Bot.", properties(nil, map[string]any{"name": map[string]any{"type": "string"}})},
	{"role_list", "List safe workspace role metadata as the bound commander.", properties(nil, map[string]any{})},
	{"role_update", "Update allowed role configuration without changing privileged launch settings or commander authority.", properties([]string{"role_id"}, map[string]any{
		"cli": roleCLI, "model": map[string]any{"type": "string", "description": "Native model; empty uses the CLI default. Apply changes to a running role with role_recycle."}, "pools": rolePolicyFiles, "policy_files": rolePolicyFiles,
		"role_id": integer, "duties": map[string]any{"type": "string"}, "review_role": map[string]any{"type": "string"}, "mode": map[string]any{"type": "string", "enum": []string{"", "persistent", "on_demand"}}, "subscriptions": map[string]any{},
	})},
	{"task_create", "Create a task as the bound commander. 派单前若有未决分歧、未验证的共享假设或改错代价高，先用 discussion_create(max_rounds=1) 找反例，将 resolution 的条件和验证写入 goal/acceptance。", taskCreationSchema(nil, map[string]any{
		"ephemeral_cli": roleCLI, "ephemeral_model": map[string]any{"type": "string", "description": "Native model for the temporary role; requires ephemeral_cli."}, "review_role": taskReviewRole, "owner_role_id": integer, "pool": text, "allow_subtasks": map[string]any{"type": "boolean"}, "parent_task_id": integer, "handoff": taskHandoffSchema, "prerequisites": map[string]any{"type": "array", "items": integer}, "deadline": map[string]any{"type": "string", "format": "date-time"},
	})},
	{"task_amend", "Revise a task contract at its current version as the bound commander.", properties([]string{"task_id", "contract_version"}, map[string]any{
		"task_id": integer, "contract_version": integer, "review_role": taskReviewRole, "handoff": taskHandoffSchema, "owner_role_id": integer,
	})},
}

type toolText struct {
	Type string `json:"type"`
	Text string `json:"text"`
}
type toolResult struct {
	Content []toolText `json:"content"`
	IsError bool       `json:"isError,omitempty"`
}

func result(raw []byte, isError bool) toolResult {
	return toolResult{Content: []toolText{{Type: "text", Text: string(bytes.TrimSpace(raw))}}, IsError: isError}
}
func callError(status int, msg string) toolResult {
	raw, _ := json.Marshal(map[string]any{"status": status, "error": msg})
	return result(raw, true)
}

type pageArgs struct {
	After int64 `json:"after"`
	Limit int   `json:"limit"`
}

func args(raw json.RawMessage, value any) error {
	if len(raw) == 0 {
		raw = json.RawMessage("{}")
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	return d.Decode(value)
}

func (t taskAction) decode(raw json.RawMessage, body map[string]any) (int64, error) {
	var input map[string]json.RawMessage
	if err := args(raw, &input); err != nil {
		return 0, err
	}
	required, fields := t.parameters()
	for _, name := range required {
		if _, ok := input[name]; !ok {
			return 0, fmt.Errorf("%s is required", name)
		}
	}
	var taskID int64
	if err := json.Unmarshal(input[taskIDField], &taskID); err != nil || taskID < 1 {
		return 0, fmt.Errorf("%s must be a positive integer", taskIDField)
	}
	delete(input, taskIDField)
	for name, value := range input {
		if _, ok := fields[name]; !ok {
			return 0, fmt.Errorf("unknown field %q", name)
		}
		body[name] = value
	}
	return taskID, nil
}

type mcpCatalog struct {
	Version string `json:"version"`
	Tools   []tool `json:"tools"`
}

func (h *Hub) mcpTools(ctx context.Context, actor Actor) (mcpCatalog, error) {
	var catalog mcpCatalog
	err := h.store.View(ctx, func(r store.Reader) error {
		current, err := roleGeneration(ctx, r, actor.WorkspaceID, actor.RoleID)
		if err != nil {
			return err
		}
		if actor.Generation < 1 || actor.Generation != current && actor.Generation != current+1 {
			return fmt.Errorf("%w: catalog generation %d is not current or next (current %d)", ErrConflict, actor.Generation, current)
		}
		var raw string
		if err := r.QueryRowContext(ctx, "SELECT policy_json FROM roles WHERE workspace_id=? AND id=?", actor.WorkspaceID, actor.RoleID).Scan(&raw); err != nil {
			return err
		}
		var role policy.Role
		if err := json.Unmarshal([]byte(raw), &role); err != nil {
			return err
		}
		catalog.Tools = append([]tool(nil), tools...)
		if role.Commander {
			catalog.Tools = append(catalog.Tools, commanderTools...)
		}
		encoded, err := json.Marshal(catalog.Tools)
		if err != nil {
			return err
		}
		catalog.Version = fmt.Sprintf("%x", sha256.Sum256(encoded))
		return nil
	})
	return catalog, err
}

func toolValue(value any, err error) toolResult {
	if err != nil {
		status, _, text := apiError(err)
		return callError(status, text)
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return callError(500, err.Error())
	}
	return result(raw, false)
}

func toolSuccess(err error) toolResult { return toolValue(map[string]bool{"ok": true}, err) }

func businessArgs(raw json.RawMessage, value any) error {
	if err := args(raw, value); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	return nil
}

func (h *Hub) mcpCall(ctx context.Context, actor Actor, name string, raw json.RawMessage) toolResult {
	switch name {
	case "discussion_create", "discussion_read", "discussion_post", "discussion_close":
		return h.mcpDiscussionCall(ctx, actor, name, raw)
	}
	for _, tool := range commanderTools {
		if tool.Name == name {
			return h.mcpCommanderCall(ctx, actor, tool, raw)
		}
	}
	switch name {
	case "task_list":
		var input taskListInput
		if err := businessArgs(raw, &input); err != nil {
			return toolValue(nil, err)
		}
		value, err := h.listTasksFor(ctx, actor, input)
		return toolValue(value, err)
	case "subtask_create":
		var input struct {
			TaskSpec
			Pool    string `json:"pool,omitempty"`
			Parent  int64  `json:"parent_task_id"`
			Version int64  `json:"contract_version"`
		}
		if err := businessArgs(raw, &input); err != nil {
			return toolValue(nil, err)
		}
		if err := taskDestination(raw, input.OwnerRoleID, input.Pool); err != nil {
			return toolValue(nil, err)
		}
		if input.Parent < 1 || input.Version < 1 {
			return toolValue(nil, fmt.Errorf("%w: positive parent_task_id, contract_version and owner_role_id required", ErrInvalid))
		}
		id, err := h.createTaskTree(ctx, actor.WorkspaceID, input.TaskSpec, nil, taskTreeOptions{ParentTaskID: input.Parent, Pool: input.Pool}, &subtaskRequest{Actor: actor, Version: input.Version})
		return toolValue(map[string]int64{"id": id}, err)
	case "message_send":
		var input struct {
			ToRoleID int64           `json:"to_role_id"`
			Body     string          `json:"body"`
			TaskID   json.RawMessage `json:"task_id"`
			Subject  string          `json:"subject"`
			Key      string          `json:"idempotency_key"`
		}
		if err := args(raw, &input); err != nil {
			return callError(400, err.Error())
		}
		if input.ToRoleID < 1 || input.Body == "" {
			return callError(400, "to_role_id and body are required")
		}
		var taskID int64
		if len(input.TaskID) > 0 {
			if err := json.Unmarshal(input.TaskID, &taskID); err != nil || taskID < 1 {
				return callError(400, "task_id must be a positive integer")
			}
		}
		key := input.Key
		if key == "" {
			var random [16]byte
			if _, err := rand.Read(random[:]); err != nil {
				return callError(502, err.Error())
			}
			key = hex.EncodeToString(random[:])
		}
		payload, _ := json.Marshal(map[string]string{"subject": input.Subject, "body": input.Body})
		id, err := h.Send(ctx, actor, MessageSpec{RecipientRoleID: input.ToRoleID, TaskID: taskID, Key: key, Payload: payload})
		return toolValue(map[string]any{"id": id, "key": key}, err)
	case "inbox_list", "prompt_list":
		var page pageArgs
		if err := args(raw, &page); err != nil {
			return callError(400, err.Error())
		}
		if page.After < 0 || page.Limit < 0 || page.Limit > 100 {
			return callError(400, "invalid cursor or limit")
		}
		if page.Limit == 0 {
			page.Limit = 50
		}
		if name == "inbox_list" {
			messages, roster, err := h.instanceInbox(ctx, actor, page.After, page.Limit, true)
			if len(messages) > 0 {
				page.After = messages[len(messages)-1].ID
			}
			return toolValue(struct {
				Items  []messageView     `json:"items"`
				Cursor int64             `json:"cursor"`
				Roster []inboxRosterRole `json:"roster,omitempty"`
			}{messagesView(messages), page.After, roster}, err)
		}
		prompts, err := h.PromptList(ctx, actor, page.After, page.Limit)
		if len(prompts) > 0 {
			page.After = prompts[len(prompts)-1].ID
		}
		return toolValue(struct {
			Items  []Prompt `json:"items"`
			Cursor int64    `json:"cursor"`
		}{prompts, page.After}, err)
	case "inbox_ack", "inbox_act":
		var input struct {
			IDs []int64 `json:"ids"`
		}
		if err := args(raw, &input); err != nil {
			return callError(400, err.Error())
		}
		if name == "inbox_ack" {
			return toolSuccess(h.AcknowledgeMany(ctx, actor, input.IDs))
		}
		return toolSuccess(h.ActMany(ctx, actor, input.IDs))
	default:
		for _, action := range taskActions {
			if action.name() != name {
				continue
			}
			fields := make(map[string]any)
			id, err := action.decode(raw, fields)
			if err != nil {
				return callError(400, err.Error())
			}
			encoded, _ := json.Marshal(fields)
			var input struct {
				Version   int64  `json:"contract_version"`
				MessageID int64  `json:"message_id"`
				Evidence  string `json:"evidence"`
			}
			if err := businessArgs(encoded, &input); err != nil {
				return callError(400, err.Error())
			}
			switch action.action {
			case "claim":
				if err := h.Claim(ctx, actor, id, input.Version); err != nil {
					return toolSuccess(err)
				}
				value, err := h.mcpClaimContext(ctx, actor.WorkspaceID, id)
				return toolValue(value, err)
			case "deliver":
				err = h.DeliverWithMessage(ctx, actor, id, input.Version, input.MessageID, input.Evidence)
			case "close":
				err = h.CloseWithMessage(ctx, actor, id, input.Version, input.MessageID)
			case "return":
				err = h.ReturnTask(ctx, actor, id, input.Version, input.MessageID, input.Evidence)
			case "block":
				err = h.BlockWithMessage(ctx, actor, id, input.Version, input.MessageID, input.Evidence)
			case "unblock":
				err = h.Unblock(ctx, actor, id, input.Version)
			}
			return toolSuccess(err)
		}
		return callError(404, "unknown tool")
	}
}

func (h *Hub) mcpCommanderCall(ctx context.Context, actor Actor, definition tool, raw json.RawMessage) toolResult {
	var input map[string]json.RawMessage
	if err := args(raw, &input); err != nil {
		return callError(400, err.Error())
	}
	fields := definition.Schema["properties"].(map[string]any)
	for name := range input {
		if _, ok := fields[name]; !ok {
			return callError(400, fmt.Sprintf("unknown field %q", name))
		}
	}
	if required, ok := definition.Schema["required"].([]string); ok {
		for _, field := range required {
			if _, ok := input[field]; !ok {
				return callError(400, field+" is required")
			}
		}
	}
	name := definition.Name
	var target int64
	switch name {
	case "role_update", "role_delete", "role_spawn", "role_recycle", "role_retire", "task_amend", "task_cancel":
		field := "role_id"
		if name == "task_amend" || name == "task_cancel" {
			field = "task_id"
		}
		if err := json.Unmarshal(input[field], &target); err != nil || target < 1 {
			return callError(400, field+" must be a positive integer")
		}
	}
	switch name {
	case "role_list":
		value, err := h.CommanderRoles(ctx, actor)
		return toolValue(value, err)
	case "role_create":
		var spec RoleCreate
		if err := businessArgs(raw, &spec); err != nil {
			return callError(400, err.Error())
		}
		value, err := h.CommanderCreateRole(ctx, actor, spec)
		return toolValue(value, err)
	case "role_update":
		var spec struct {
			RoleID int64 `json:"role_id"`
			RoleUpdate
		}
		if err := businessArgs(raw, &spec); err != nil {
			return callError(400, err.Error())
		}
		value, err := h.CommanderUpdateRole(ctx, actor, target, spec.RoleUpdate)
		return toolValue(value, err)
	case "role_delete":
		value, err := h.CommanderDeleteRole(ctx, actor, target)
		return toolValue(value, err)
	case "role_spawn", "role_recycle", "role_retire":
		var options RoleLifecycleOptions
		if raw, ok := input["resume"]; ok {
			if err := json.Unmarshal(raw, &options.Resume); err != nil {
				return callError(400, "resume must be a boolean")
			}
		}
		value, err := h.CommanderRoleLifecycle(ctx, actor, target, name[len("role_"):], options)
		if err != nil && value != nil {
			data, _ := json.Marshal(map[string]any{"ok": false, "output": value.Output, "error": err.Error()})
			return result(data, true)
		}
		if err != nil {
			_, code, text := apiError(err)
			data, _ := json.Marshal(map[string]string{"code": code, "error": text})
			return result(data, true)
		}
		return toolValue(value, err)
	case "feishu_create_group":
		var spec struct {
			Name string `json:"name"`
		}
		if err := businessArgs(raw, &spec); err != nil {
			return callError(400, err.Error())
		}
		value, err := h.CommanderCreateFeishuGroup(ctx, actor, spec.Name)
		if err != nil && value.ChatID != "" {
			return callError(500, err.Error())
		}
		return toolValue(value, err)
	case "task_create":
		var input struct {
			TaskSpec
			EphemeralCLI   *string `json:"ephemeral_cli,omitempty"`
			EphemeralModel *string `json:"ephemeral_model,omitempty"`
			ReviewRole     *string `json:"review_role,omitempty"`
			Pool           string  `json:"pool,omitempty"`
			Parent         *int64  `json:"parent_task_id,omitempty"`
			Allow          bool    `json:"allow_subtasks,omitempty"`
		}
		if err := businessArgs(raw, &input); err != nil {
			return callError(400, err.Error())
		}
		if err := ephemeralTaskDestination(raw, input.OwnerRoleID, input.Pool, input.EphemeralCLI, input.ReviewRole, input.EphemeralModel); err != nil {
			return toolValue(nil, err)
		}
		tree := taskTreeOptions{AllowSubtasks: input.Allow, Pool: input.Pool}
		if input.Parent != nil {
			if *input.Parent < 1 {
				return callError(400, "parent_task_id must be positive")
			}
			tree.ParentTaskID = *input.Parent
		}
		var temporary *ephemeralTaskSpec
		if input.EphemeralCLI != nil {
			temporary = &ephemeralTaskSpec{CLI: *input.EphemeralCLI}
			if input.EphemeralModel != nil {
				temporary.Model = *input.EphemeralModel
			}
			if input.ReviewRole != nil {
				temporary.ReviewRole = *input.ReviewRole
			}
		} else {
			input.TaskSpec.reviewRole = input.ReviewRole
		}
		id, err := h.createTaskTree(ctx, actor.WorkspaceID, input.TaskSpec, &actor, tree, nil, temporary)
		return toolValue(map[string]int64{"id": id}, err)
	case "task_amend":
		var spec struct {
			TaskID  int64 `json:"task_id"`
			Version int64 `json:"contract_version"`
			TaskAmendment
			ReviewRole *string `json:"review_role,omitempty"`
		}
		if err := businessArgs(raw, &spec); err != nil {
			return callError(400, err.Error())
		}
		if _, ok := input["review_role"]; ok && spec.ReviewRole == nil {
			return callError(400, "review_role must be a string")
		}
		spec.TaskAmendment.reviewRole = spec.ReviewRole
		return toolSuccess(h.CommanderAmend(ctx, actor, target, spec.Version, spec.TaskAmendment))
	case "task_cancel":
		var spec struct {
			TaskID   int64  `json:"task_id"`
			Version  int64  `json:"contract_version"`
			Evidence string `json:"evidence"`
		}
		if err := businessArgs(raw, &spec); err != nil {
			return callError(400, err.Error())
		}
		return toolSuccess(h.CommanderCancelTask(ctx, actor, target, spec.Version, spec.Evidence))
	}
	return callError(404, "unknown tool")
}
