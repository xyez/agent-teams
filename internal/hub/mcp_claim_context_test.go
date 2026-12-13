package hub

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestMCPClaimContextOrdinaryAndConflict(t *testing.T) {
	h, ws, actor, _ := roleLifecycleFixture(t)
	id, err := h.CreateTask(context.Background(), ws.ID, TaskSpec{OwnerRoleID: actor.RoleID, Handoff: json.RawMessage(`{"goal":"work"}`)})
	mustAuto(t, err)
	raw := discussionCall(t, h, actor, "task_claim", map[string]any{"task_id": id, "contract_version": 1}, 200)
	var got struct {
		OK   bool
		Task struct {
			ID      int64
			State   string
			Version int64 `json:"contract_version"`
			Owner   int64 `json:"owner_role_id"`
			Handoff map[string]string
		}
		Upstream   json.RawMessage `json:"upstream_deliveries"`
		Discussion json.RawMessage
	}
	mustAuto(t, json.Unmarshal(raw, &got))
	if !got.OK || got.Task.ID != id || got.Task.State != "claimed" || got.Task.Version != 1 || got.Task.Owner != actor.RoleID || got.Task.Handoff["goal"] != "work" || got.Upstream != nil || got.Discussion != nil {
		t.Fatal(string(raw))
	}
	discussionCall(t, h, actor, "task_claim", map[string]any{"task_id": id, "contract_version": 1}, 409)
}

func TestMCPClaimContextUpstreamDeliveries(t *testing.T) {
	h, ws, actor, _ := roleLifecycleFixture(t)
	ctx := context.Background()
	var deps []int64
	for _, evidence := range []string{strings.Repeat("结", 1100), "short", ""} {
		id, err := h.CreateTask(ctx, ws.ID, TaskSpec{OwnerRoleID: actor.RoleID})
		mustAuto(t, err)
		mustAuto(t, h.store.Write(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, "UPDATE tasks SET state='closed',delivery_ref=? WHERE id=?", evidence, id)
			return err
		}))
		deps = append(deps, id)
	}
	id, err := h.CreateTask(ctx, ws.ID, TaskSpec{OwnerRoleID: actor.RoleID, Prerequisites: []int64{deps[2], deps[1], deps[0]}})
	mustAuto(t, err)
	raw := discussionCall(t, h, actor, "task_claim", map[string]any{"task_id": id, "contract_version": 1}, 200)
	var got struct {
		Upstream []struct {
			ID       int64 `json:"task_id"`
			State    string
			Delivery string `json:"delivery_ref"`
		} `json:"upstream_deliveries"`
	}
	mustAuto(t, json.Unmarshal(raw, &got))
	if len(got.Upstream) != 2 || got.Upstream[0].ID != deps[0] || got.Upstream[1].ID != deps[1] || got.Upstream[0].State != "closed" || got.Upstream[1].Delivery != "short" || utf8.RuneCountInString(got.Upstream[0].Delivery) != 1000 || !strings.HasSuffix(got.Upstream[0].Delivery, "…") {
		t.Fatal(string(raw))
	}
}

func TestMCPClaimContextDiscussionScopeAndAdvisory(t *testing.T) {
	h, ws, actor, _ := roleLifecycleFixture(t)
	ctx := context.Background()
	other, err := h.CreateWorkspace(ctx, "other", t.TempDir(), nil)
	mustAuto(t, err)
	role, err := h.CreateRole(ctx, other, "outside", "codex", "")
	mustAuto(t, err)
	var own, foreign int64
	mustAuto(t, h.store.Write(ctx, func(tx *sql.Tx) error {
		for _, v := range []struct {
			ws, role int64
			id       *int64
		}{{ws.ID, actor.RoleID, &own}, {other, role, &foreign}} {
			if err := tx.QueryRowContext(ctx, "INSERT INTO discussions(workspace_id,host_role_id,topic,state,max_rounds,resolution,artifact_ref,created_at) VALUES(?,?,'decision','closed',1,?,'result.md','now') RETURNING id", v.ws, v.role, strings.Repeat("议", 1100)).Scan(v.id); err != nil {
				return err
			}
		}
		return nil
	}))
	for _, tc := range []struct {
		handoff string
		present bool
	}{{fmt.Sprintf(`{"discussion_id":%d}`, own), true}, {fmt.Sprintf(`{"discussion_id":%d}`, foreign), false}, {`{"discussion_id":99999}`, false}, {`{"discussion_id":"1"}`, false}, {`{"discussion_id":1.5}`, false}, {`[]`, false}} {
		id, err := h.CreateTask(ctx, ws.ID, TaskSpec{OwnerRoleID: actor.RoleID, Handoff: json.RawMessage(tc.handoff)})
		mustAuto(t, err)
		raw := discussionCall(t, h, actor, "task_claim", map[string]any{"task_id": id, "contract_version": 1}, 200)
		var got struct {
			Discussion *struct {
				ID                       int64
				Topic, State, Resolution string
				Artifact                 string `json:"artifact_ref"`
			}
		}
		mustAuto(t, json.Unmarshal(raw, &got))
		if (got.Discussion != nil) != tc.present {
			t.Fatal(string(raw))
		}
		if tc.present && (got.Discussion.ID != own || got.Discussion.Topic != "decision" || got.Discussion.State != "closed" || got.Discussion.Artifact != "result.md" || utf8.RuneCountInString(got.Discussion.Resolution) != 1000 || !strings.HasSuffix(got.Discussion.Resolution, "…")) {
			t.Fatal(string(raw))
		}
	}
	schema := taskHandoffSchema["properties"].(map[string]any)
	field, ok := schema["discussion_id"].(map[string]any)
	if !ok || field["type"] != "integer" || field["minimum"] != 1 || taskHandoffSchema["additionalProperties"] != true {
		t.Fatal(taskHandoffSchema)
	}
}
