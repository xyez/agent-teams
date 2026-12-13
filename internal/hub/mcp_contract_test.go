package hub

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func TestTaskParametersRejectFieldsOutsideToolContract(t *testing.T) {
	cases := []struct {
		tool, arguments, detail string
	}{
		{"task_claim", `{"task_id":1,"contract_version":1,"message_id":1}`, "message_id"},
		{"task_close", `{"task_id":1,"contract_version":1,"evidence":"artifact"}`, "evidence"},
		{"task_unblock", `{"task_id":7,"contract_version":1,"evidence":"not allowed"}`, "evidence"},
		{"task_deliver", `{"task_id":1,"contract_version":1}`, "evidence"},
		{"task_block", `{"task_id":0,"contract_version":1,"evidence":"artifact"}`, "task_id"},
	}
	for _, test := range cases {
		t.Run(test.tool, func(t *testing.T) {
			// A forbidden, missing, or invalid field must stop before any hub request.
			result := (&Hub{}).mcpCall(context.Background(), Actor{WorkspaceID: 1, RoleID: 1, Generation: 1}, test.tool, json.RawMessage(test.arguments))
			if !result.IsError || !strings.Contains(result.Content[0].Text, `"status":400`) ||
				!strings.Contains(result.Content[0].Text, test.detail) {
				t.Fatalf("unexpected tool response: %+v", result)
			}
		})
	}
}

func TestTaskParametersPreserveExplicitZeroMessage(t *testing.T) {
	for _, task := range taskActions {
		if task.name() != "task_deliver" {
			continue
		}
		body := make(map[string]any)
		id, err := task.decode(json.RawMessage(`{"task_id":1,"contract_version":1,"evidence":"artifact","message_id":0}`), body)
		value, _ := body["message_id"].(json.RawMessage)
		if err != nil || id != 1 || string(value) != "0" {
			t.Fatalf("task ID %d, body %v, error %v", id, body, err)
		}
		return
	}
	t.Fatal("missing task_deliver")
}

func TestMessageSendIsListedWithBoundedSchema(t *testing.T) {
	for _, tool := range listTools() {
		if tool.Name != "message_send" {
			continue
		}
		if !reflect.DeepEqual(tool.Schema["required"], []string{"to_role_id", "body"}) {
			t.Fatal(tool.Schema)
		}
		fields := tool.Schema["properties"].(map[string]any)
		if !reflect.DeepEqual(fields["to_role_id"], integer) || !reflect.DeepEqual(fields["task_id"], integer) || !reflect.DeepEqual(fields["body"], text) {
			t.Fatal(fields)
		}
		encoded, err := json.Marshal(tool.Schema)
		if err != nil {
			t.Fatal(err)
		}
		for _, field := range []string{`"to_role_id"`, `"body"`, `"task_id"`, `"subject"`, `"idempotency_key"`, `"additionalProperties":false`} {
			if !strings.Contains(string(encoded), field) {
				t.Errorf("schema missing %s: %s", field, encoded)
			}
		}
		return
	}
	t.Fatal("message_send missing from tools/list")
}

func TestMessageSendRejectsInvalidOrOverriddenArguments(t *testing.T) {
	for _, arguments := range []string{
		`{}`, `{"to_role_id":1}`, `{"body":"message"}`, `{"to_role_id":0,"body":"message"}`, `{"to_role_id":1.5,"body":"message"}`, `{"to_role_id":1,"body":""}`, `{"to_role_id":1,"body":3}`,
		`{"to_role_id":1,"body":"message","task_id":0}`, `{"to_role_id":1,"body":"message","task_id":null}`, `{"to_role_id":1,"body":"message","task_id":1.5}`,
		`{"to_role_id":1,"body":"message","role_id":99}`, `{"to_role_id":1,"body":"message","generation":99}`, `{"to_role_id":1,"body":"message","workspace_id":99}`, `{"to_role_id":1,"body":"message","recipient_role_id":99}`, `{"to_role_id":1,"body":"message","payload":{}}`,
	} {
		t.Run(arguments, func(t *testing.T) {
			result := (&Hub{}).mcpCall(context.Background(), Actor{WorkspaceID: 1, RoleID: 1, Generation: 1}, "message_send", json.RawMessage(arguments))
			if !result.IsError || !strings.Contains(result.Content[0].Text, `"status":400`) {
				t.Fatalf("invalid args accepted: %+v", result)
			}
		})
	}
}

func TestInboxActIsListed(t *testing.T) {
	for _, tool := range listTools() {
		if tool.Name != "inbox_act" {
			continue
		}
		if !reflect.DeepEqual(tool.Schema["required"], []string{"ids"}) || tool.Schema["additionalProperties"] != false {
			t.Fatal(tool.Schema)
		}
		fields := tool.Schema["properties"].(map[string]any)
		want := map[string]any{"type": "array", "minItems": 1, "maxItems": 100, "items": integer}
		if len(fields) != 1 || !reflect.DeepEqual(fields["ids"], want) {
			t.Fatal(fields)
		}
		return
	}
	t.Fatal("inbox_act missing from tools/list")
}

func TestMessageSendMapsBoundIdentityAndReturnsRetryKey(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	h, workspace, actor, target := roleLifecycleFixture(t)
	ctx := context.Background()
	task, err := h.CreateTask(ctx, workspace.ID, TaskSpec{OwnerRoleID: target})
	if err != nil {
		t.Fatal(err)
	}
	seen := make(map[string]bool)
	for _, provided := range []string{"explicit-key", "", ""} {
		raw, _ := json.Marshal(map[string]any{"to_role_id": target, "body": "message", "subject": "subject", "task_id": task, "idempotency_key": provided})
		got := h.mcpCall(ctx, actor, "message_send", raw)
		var receipt struct {
			ID  int64
			Key string
		}
		if got.IsError || json.Unmarshal([]byte(got.Content[0].Text), &receipt) != nil {
			t.Fatal(got)
		}
		message, err := h.Message(ctx, workspace.ID, receipt.ID)
		if err != nil {
			t.Fatal(err)
		}
		var payload map[string]string
		if err := json.Unmarshal(message.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		if message.SenderRoleID.Int64 != actor.RoleID || message.RecipientRoleID != target || message.TaskID.Int64 != task || message.Key != receipt.Key || payload["subject"] != "subject" || payload["body"] != "message" {
			t.Fatalf("bound message %+v", message)
		}
		if provided != "" && receipt.Key != provided {
			t.Fatal(receipt)
		}
		if provided == "" {
			if key, err := hex.DecodeString(receipt.Key); err != nil || len(key) != 16 {
				t.Fatal(receipt)
			}
		}
		if seen[receipt.Key] {
			t.Fatal("generated duplicate key")
		}
		seen[receipt.Key] = true
		if provided != "" {
			retry := h.mcpCall(ctx, actor, "message_send", raw)
			if retry.IsError || retry.Content[0].Text != got.Content[0].Text {
				t.Fatal("explicit retry changed receipt")
			}
		}
	}
}

func TestInboxActMapsBoundIdentityAndPreservesConflict(t *testing.T) {
	for _, linked := range []bool{false, true} {
		t.Run(fmt.Sprintf("active task=%t", linked), func(t *testing.T) {
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			h, workspace, actor, _ := roleLifecycleFixture(t)
			ctx := context.Background()
			var task int64
			if linked {
				var err error
				task, err = h.CreateTask(ctx, workspace.ID, TaskSpec{OwnerRoleID: actor.RoleID})
				if err != nil {
					t.Fatal(err)
				}
			}
			ids := make([]int64, 0, 2)
			for _, key := range []string{"one", "two"} {
				id, err := h.Send(ctx, Actor{WorkspaceID: workspace.ID}, MessageSpec{RecipientRoleID: actor.RoleID, TaskID: task, Key: key})
				if err != nil {
					t.Fatal(err)
				}
				ids = append(ids, id)
			}
			if err := h.AcknowledgeMany(ctx, actor, ids); err != nil {
				t.Fatal(err)
			}
			raw, _ := json.Marshal(map[string]any{"ids": ids})
			got := h.mcpCall(ctx, actor, "inbox_act", raw)
			if got.IsError != linked || linked && !strings.Contains(got.Content[0].Text, `"status":409`) {
				t.Fatal(got)
			}
			for _, id := range ids {
				message, err := h.Message(ctx, workspace.ID, id)
				if err != nil {
					t.Fatal(err)
				}
				want := "acted"
				if linked {
					want = "pulled"
				}
				if message.State != want {
					t.Fatalf("receipt state %s want %s", message.State, want)
				}
			}
		})
	}
	for _, raw := range []string{`{"ids":[1],"role_id":99}`, `{"ids":[1],"generation":99}`, `{"ids":[1],"workspace_id":99}`, `{"ids":[1.5]}`} {
		got := (&Hub{}).mcpCall(context.Background(), Actor{WorkspaceID: 1, RoleID: 1, Generation: 1}, "inbox_act", json.RawMessage(raw))
		if !got.IsError || !strings.Contains(got.Content[0].Text, `"status":400`) {
			t.Fatal(got)
		}
	}
}

func TestTaskUnblockHasBaseSchemaAndBoundMapping(t *testing.T) {
	found := false
	for _, tool := range listTools() {
		if tool.Name != "task_unblock" {
			continue
		}
		found = true
		fields := tool.Schema["properties"].(map[string]any)
		if !reflect.DeepEqual(tool.Schema["required"], []string{"task_id", "contract_version"}) || len(fields) != 2 || tool.Schema["additionalProperties"] != false {
			t.Fatal(tool)
		}
	}
	if !found {
		t.Fatal("task_unblock not listed")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	h, workspace, actor, _ := roleLifecycleFixture(t)
	ctx := context.Background()
	id, err := h.CreateTask(ctx, workspace.ID, TaskSpec{OwnerRoleID: actor.RoleID})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Claim(ctx, actor, id, 1); err != nil {
		t.Fatal(err)
	}
	if err := h.Block(ctx, actor, id, 1, "fixture"); err != nil {
		t.Fatal(err)
	}
	got := h.mcpCall(ctx, actor, "task_unblock", json.RawMessage(fmt.Sprintf(`{"task_id":%d,"contract_version":1}`, id)))
	if got.IsError {
		t.Fatal(got)
	}
	task, err := h.Task(ctx, workspace.ID, id)
	if err != nil || task.State != "claimed" {
		t.Fatalf("task=%+v err=%v", task, err)
	}
}

func TestMCPRegistryInboxRosterCursorAndPromptEnvelope(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	h, workspace, actor, _ := roleLifecycleFixture(t)
	ctx := context.Background()
	id, err := h.Send(ctx, Actor{WorkspaceID: workspace.ID}, MessageSpec{RecipientRoleID: actor.RoleID, Key: "roster", Payload: json.RawMessage(`{"body":"keep"}`)})
	if err != nil {
		t.Fatal(err)
	}
	for _, commander := range []bool{true, false} {
		role, err := h.Role(ctx, workspace.ID, actor.RoleID)
		if err != nil {
			t.Fatal(err)
		}
		role.Policy = json.RawMessage(fmt.Sprintf(`{"commander":%t}`, commander))
		if _, err := h.PutRole(ctx, role); err != nil {
			t.Fatal(err)
		}
		got := h.mcpCall(ctx, actor, "inbox_list", json.RawMessage(`{}`))
		var envelope struct {
			Items  []json.RawMessage
			Cursor int64
			Roster json.RawMessage
		}
		if got.IsError || json.Unmarshal([]byte(got.Content[0].Text), &envelope) != nil {
			t.Fatal(got)
		}
		if len(envelope.Items) != 1 || envelope.Cursor != id || (len(envelope.Roster) > 0) != commander || !strings.Contains(string(envelope.Items[0]), "keep") {
			t.Fatal(envelope)
		}
	}
	for _, tool := range []string{"inbox_list", "prompt_list"} {
		got := h.mcpCall(ctx, actor, tool, json.RawMessage(`{"after":999}`))
		var envelope struct {
			Cursor int64
			Roster json.RawMessage
		}
		if got.IsError || json.Unmarshal([]byte(got.Content[0].Text), &envelope) != nil || envelope.Cursor != 999 || len(envelope.Roster) != 0 {
			t.Fatal(got)
		}
	}
}
