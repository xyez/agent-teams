package hub_test

import (
	"encoding/json"
	"testing"

	"agent-teams/internal/hub"
)

func TestFeishuInboundFeedsSubscriptionOnce(t *testing.T) {
	f := setup(t)
	ctx, workspace, worker := f.ctx, f.actor.WorkspaceID, f.actor.RoleID
	docs, err := f.hub.PutRole(ctx, hub.Role{
		WorkspaceID:   workspace,
		Name:          "docs",
		CLI:           "codex",
		Subscriptions: json.RawMessage(`{"events":["message.queued"]}`),
	})
	ok(t, err)
	ok(t, f.hub.BindFeishuGroup(ctx, workspace, "oc_fixture"))
	ok(t, f.hub.BindFeishuTopic(ctx, workspace, worker, "om_fixture", "omt_fixture"))
	original, err := f.hub.FeishuMessage(ctx, "oc_fixture", "om_fixture", "omt_fixture", "event-1", "om_user", "ou_test", "follow up")
	ok(t, err)
	replayed, err := f.hub.FeishuMessage(ctx, "oc_fixture", "om_fixture", "omt_fixture", "event-2", "om_user", "ou_test", "follow up")
	ok(t, err)
	if replayed != original {
		t.Fatalf("same Feishu delivery assigned distinct inbox IDs: %d and %d", original, replayed)
	}
	notices, err := f.hub.Inbox(ctx, workspace, docs, 0, 10)
	ok(t, err)
	if len(notices) != 1 {
		t.Fatalf("documentation subscription got %d notifications, want one", len(notices))
	}
	var event struct {
		Seq    int64  `json:"event_seq"`
		Type   string `json:"type"`
		Entity int64  `json:"entity_id"`
	}
	ok(t, json.Unmarshal(notices[0].Payload, &event))
	if event.Seq == 0 || event.Type != "message.queued" || event.Entity != original {
		t.Fatalf("subscription lost the Feishu queue event: %+v", event)
	}
}
