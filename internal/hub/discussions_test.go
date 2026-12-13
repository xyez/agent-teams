package hub

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
)

func discussionCall(t *testing.T, h *Hub, actor Actor, name string, input any, want int) json.RawMessage {
	t.Helper()
	raw, _ := json.Marshal(input)
	got := h.mcpCall(context.Background(), actor, name, raw)
	if want == 200 {
		if got.IsError {
			t.Fatalf("%s: %+v", name, got)
		}
	} else if !got.IsError || !strings.Contains(got.Content[0].Text, fmt.Sprintf(`"status":%d`, want)) {
		t.Fatalf("%s: %+v want %d", name, got, want)
	}
	return json.RawMessage(got.Content[0].Text)
}
func discussionMember(t *testing.T, h *Hub, ws Workspace, id int64) Actor {
	t.Helper()
	actor, err := h.Activate(context.Background(), Actor{WorkspaceID: ws.ID, RoleID: id}, InstanceSpec{Adapter: "fixture"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return actor
}
func TestDiscussionMCPWorkflowAndNotices(t *testing.T) {
	h, ws, host, target := roleLifecycleFixture(t)
	ctx := context.Background()
	member := discussionMember(t, h, ws, target)
	raw := discussionCall(t, h, host, "discussion_create", map[string]any{"topic": "design", "participants": []int64{target, host.RoleID, target}, "max_rounds": 1, "context_refs": []string{"docs/contract.md"}, "prompt": "opening"}, 200)
	var created struct{ ID int64 }
	if err := json.Unmarshal(raw, &created); err != nil {
		t.Fatal(err)
	}
	id := created.ID
	read := discussionCall(t, h, member, "discussion_read", map[string]any{"discussion_id": id, "limit": 1}, 200)
	var first struct {
		Discussion struct {
			State        string
			ContextRefs  []string `json:"context_refs"`
			Participants []struct {
				RoleID int64 `json:"role_id"`
				Rounds int   `json:"rounds_posted"`
			}
		}
		Posts []struct {
			ID    int64
			Round int
			Body  string
		}
		Cursor int64
	}
	if err := json.Unmarshal(read, &first); err != nil {
		t.Fatal(err)
	}
	if first.Discussion.State != "open" || len(first.Discussion.Participants) != 2 || len(first.Discussion.ContextRefs) != 1 || len(first.Posts) != 1 || first.Posts[0].Round != 0 || first.Posts[0].Body != "opening" {
		t.Fatal(string(read))
	}
	discussionCall(t, h, member, "discussion_post", map[string]any{"discussion_id": id, "body": "proposal"}, 200)
	discussionCall(t, h, member, "discussion_post", map[string]any{"discussion_id": id, "body": "excess"}, 409)
	for range 2 {
		discussionCall(t, h, host, "discussion_post", map[string]any{"discussion_id": id, "body": "host note"}, 200)
	}
	var ready int
	if err := h.store.Reader().QueryRowContext(ctx, "SELECT count(*) FROM messages WHERE idempotency_key=?", fmt.Sprintf("discussion:%d:ready-close", id)).Scan(&ready); err != nil || ready != 1 {
		t.Fatal(ready, err)
	}
	for _, actor := range []Actor{host, member} {
		messages, err := h.Inbox(ctx, ws.ID, actor.RoleID, 0, 100)
		if err != nil {
			t.Fatal(err)
		}
		if len(messages) == 0 {
			t.Fatal("no notices")
		}
		for _, message := range messages {
			if message.TaskID.Valid || !strings.HasPrefix(message.Key, fmt.Sprintf("discussion:%d:", id)) {
				t.Fatal(message)
			}
			if err := h.Acknowledge(ctx, actor, message.ID); err != nil {
				t.Fatal(err)
			}
			if err := h.ActMany(ctx, actor, []int64{message.ID}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := h.store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "UPDATE roles SET deleted_at=? WHERE id=?", currentTime(), target)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// A different commander may close; the creator need not cast a final vote.
	closer, err := h.CreateRole(ctx, ws.ID, "closer", "codex", "")
	if err != nil {
		t.Fatal(err)
	}
	role, err := h.Role(ctx, ws.ID, closer)
	if err != nil {
		t.Fatal(err)
	}
	role.Policy = json.RawMessage(`{"commander":true}`)
	if _, err = h.PutRole(ctx, role); err != nil {
		t.Fatal(err)
	}
	closing := discussionMember(t, h, ws, closer)
	discussionCall(t, h, closing, "discussion_read", map[string]any{"discussion_id": id}, 200)
	discussionCall(t, h, closing, "discussion_close", map[string]any{"discussion_id": id, "resolution": "accepted", "artifact_ref": "docs/decision.md"}, 200)
	discussionCall(t, h, host, "discussion_close", map[string]any{"discussion_id": id, "resolution": "again"}, 409)
	discussionCall(t, h, host, "discussion_post", map[string]any{"discussion_id": id, "body": "late"}, 409)
	read = discussionCall(t, h, host, "discussion_read", map[string]any{"discussion_id": id, "after": first.Cursor}, 200)
	if !strings.Contains(string(read), `"resolution":"accepted"`) || !strings.Contains(string(read), `"artifact_ref":"docs/decision.md"`) {
		t.Fatal(string(read))
	}
	var page struct {
		Cursor int64
		Posts  []discussionPost
	}
	if err := json.Unmarshal(read, &page); err != nil {
		t.Fatal(err)
	}
	empty := discussionCall(t, h, host, "discussion_read", map[string]any{"discussion_id": id, "after": page.Cursor}, 200)
	var last struct {
		Cursor int64
		Posts  []discussionPost
	}
	if err := json.Unmarshal(empty, &last); err != nil {
		t.Fatal(err)
	}
	if last.Cursor != page.Cursor || len(last.Posts) != 0 {
		t.Fatal(string(empty))
	}
	messages, err := h.Inbox(ctx, ws.ID, host.RoleID, 0, 100)
	if err != nil || len(messages) != 1 || messages[0].Key != fmt.Sprintf("discussion:%d:closed:to:%d", id, host.RoleID) {
		t.Fatal(messages, err)
	}
}

func TestDiscussionPermissionsAndConcurrentLastRound(t *testing.T) {
	h, ws, host, target := roleLifecycleFixture(t)
	ctx := context.Background()
	member := discussionMember(t, h, ws, target)
	raw := discussionCall(t, h, host, "discussion_create", map[string]any{"topic": "bounded", "participants": []int64{target}, "max_rounds": 1}, 200)
	var created struct{ ID int64 }
	if err := json.Unmarshal(raw, &created); err != nil {
		t.Fatal(err)
	}
	id := created.ID
	foreign, err := h.CreateRole(ctx, ws.ID, "outsider", "claude", "")
	if err != nil {
		t.Fatal(err)
	}
	outsider := discussionMember(t, h, ws, foreign)
	stale := member
	member, err = h.Activate(ctx, member, InstanceSpec{Adapter: "fixture"}, json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, actor := range []Actor{outsider, stale} {
		discussionCall(t, h, actor, "discussion_read", map[string]any{"discussion_id": id}, 409)
		discussionCall(t, h, actor, "discussion_post", map[string]any{"discussion_id": id, "body": "forbidden"}, 409)
		discussionCall(t, h, actor, "discussion_close", map[string]any{"discussion_id": id, "resolution": "forbidden"}, 409)
		discussionCall(t, h, actor, "discussion_create", map[string]any{"topic": "forbidden", "participants": []int64{target}}, 409)
	}
	var wg sync.WaitGroup
	results := make(chan toolResult, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results <- h.mcpCall(ctx, member, "discussion_post", json.RawMessage(fmt.Sprintf(`{"discussion_id":%d,"body":"last round"}`, id)))
		}()
	}
	wg.Wait()
	close(results)
	wins := 0
	for result := range results {
		if !result.IsError {
			wins++
		} else if !strings.Contains(result.Content[0].Text, `"status":409`) {
			t.Fatal(result)
		}
	}
	if wins != 1 {
		t.Fatal(wins)
	}
	for _, input := range []map[string]any{{"topic": "bad", "participants": []int64{}}, {"topic": "bad", "participants": []int64{target}, "max_rounds": 6}} {
		discussionCall(t, h, host, "discussion_create", input, 400)
	}
}
