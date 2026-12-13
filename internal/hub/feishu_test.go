package hub_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"agent-teams/internal/adapter"
	"agent-teams/internal/hub"
	"agent-teams/internal/store"
)

func TestFeishuTopicsAndIngressSurviveGenerationAndRestart(t *testing.T) {
	f := setup(t)
	ctx, workspace, role := f.ctx, f.actor.WorkspaceID, f.actor.RoleID
	ok(t, f.hub.BindFeishuGroup(ctx, workspace, "oc_test"))
	ok(t, f.hub.BindFeishuGroup(ctx, workspace, "oc_test"))
	conflict(t, f.hub.BindFeishuGroup(ctx, workspace, "oc_other"))
	other, err := f.hub.CreateWorkspace(ctx, "other", t.TempDir(), nil)
	ok(t, err)
	conflict(t, f.hub.BindFeishuGroup(ctx, other, "oc_test"))
	ok(t, f.hub.BindFeishuGroup(ctx, other, "oc_other"))
	ok(t, f.hub.BindFeishuTopic(ctx, workspace, role, "om_root", "omt_thread"))
	ok(t, f.hub.BindFeishuTopic(ctx, workspace, role, "om_root", "omt_thread"))
	conflict(t, f.hub.BindFeishuTopic(ctx, workspace, role, "om_changed", "omt_thread"))
	ok(t, f.hub.SaveFeishuCard(ctx, workspace, "overview", "om_main", "main-sha"))
	ok(t, f.hub.SaveFeishuCard(ctx, workspace, fmt.Sprintf("role:%d", role), "om_status", "role-sha"))
	id, err := f.hub.FeishuMessage(ctx, "oc_test", "om_root", "omt_thread", "msg-event-1", "om_delivery_1", "ou_operator", "inspect")
	ok(t, err)
	before, err := f.hub.Message(ctx, workspace, id)
	ok(t, err)
	if before.State != "queued" || before.RecipientRoleID != role {
		t.Fatalf("inbound message not queued for the mapped role: %+v", before)
	}
	replay, err := f.hub.FeishuMessage(ctx, "oc_test", "om_root", "omt_thread", "msg-event-1", "om_delivery_1", "ou_operator", "inspect")
	ok(t, err)
	if replay != id || countEvents(t, f, "message.queued", id) != 1 {
		t.Fatalf("message replay created a second side effect: %d, %d", id, replay)
	}
	_, err = f.hub.FeishuMessage(ctx, "oc_other", "om_root", "omt_thread", "msg-event-1", "om_delivery_1", "ou_operator", "inspect")
	conflict(t, err)
	_, err = f.hub.FeishuMessage(ctx, "oc_test", "om_foreign", "omt_thread", "msg-event-2", "om_delivery_2", "ou_operator", "inspect")
	if !errors.Is(err, hub.ErrNotFound) {
		t.Fatalf("mismatched root was routed: %v", err)
	}
	mainID, err := f.hub.FeishuMessage(ctx, "oc_test", "om_main", "omt_main", "msg-event-3", "om_delivery_3", "ou_operator", "@developer follow up")
	ok(t, err)
	main, err := f.hub.Message(ctx, workspace, mainID)
	ok(t, err)
	var payload map[string]string
	ok(t, json.Unmarshal(main.Payload, &payload))
	if main.RecipientRoleID != role || payload["body"] != "follow up" {
		t.Fatalf("main topic targeting did not strip the role address: %+v %v", main, payload)
	}
	_, err = f.hub.Activate(ctx, f.actor, hub.InstanceSpec{Adapter: "codex"}, json.RawMessage("{}"))
	ok(t, err)
	ok(t, f.hub.SetFeishuSeq(ctx, workspace, 15))
	ok(t, f.hub.SetFeishuSeq(ctx, workspace, 13))
	reopened, err := store.Open(ctx, f.path)
	ok(t, err)
	defer reopened.Close()
	restored := hub.New(reopened)
	group, err := restored.FeishuGroup(ctx, workspace)
	ok(t, err)
	topics, err := restored.FeishuTopics(ctx, workspace)
	ok(t, err)
	cards, err := restored.FeishuCards(ctx, workspace)
	ok(t, err)
	if group.ChatID != "oc_test" || group.Seq != 15 || topics[role] != (hub.FeishuTopic{RootID: "om_root", ThreadID: "omt_thread"}) ||
		cards["overview"] != (hub.FeishuCard{MessageID: "om_main", Fingerprint: "main-sha"}) || cards[fmt.Sprintf("role:%d", role)].MessageID != "om_status" {
		t.Fatalf("projection bindings changed across reopen: %+v %v %v", group, topics, cards)
	}
	replay, err = restored.FeishuMessage(ctx, "oc_test", "om_root", "", "msg-event-4", "om_delivery_4", "ou_operator", "resume")
	ok(t, err)
	if replay == id {
		t.Fatal("distinct new event reused an earlier receipt")
	}
}

func TestFeishuPromptCompetitionAndReplay(t *testing.T) {
	f := setup(t)
	ctx := f.ctx
	caps, err := json.Marshal([]adapter.Capability{{Name: "prompt_response", Status: "supported"}})
	ok(t, err)
	actor, err := f.hub.Activate(ctx, f.actor, hub.InstanceSpec{Adapter: "codex", Capabilities: caps}, json.RawMessage("{}"))
	ok(t, err)
	ok(t, f.hub.BindFeishuGroup(ctx, actor.WorkspaceID, "oc_test"))
	id, err := f.hub.OpenPrompt(ctx, actor, hub.PromptSpec{Kind: "command", NativeScope: "connection", NativeID: "request-1"})
	ok(t, err)
	ok(t, f.hub.SaveFeishuCard(ctx, actor.WorkspaceID, fmt.Sprintf("prompt:%d", id), "om_approval", "sha"))
	snapshot, err := f.hub.Dashboard(ctx, actor.WorkspaceID)
	ok(t, err)
	if len(snapshot.Prompts) != 1 || !snapshot.Prompts[0].FeishuAnswerable || snapshot.Roles[0].UpdatedAt == "" {
		t.Fatalf("dashboard omitted native capability: %+v", snapshot)
	}
	_, err = f.hub.FeishuAnswer(ctx, "oc_test", "om_wrong", "bad-card", "ou_operator", id, actor.Generation, json.RawMessage("{\"decision\":\"accept\"}"))
	if !errors.Is(err, hub.ErrNotFound) {
		t.Fatalf("foreign card supplied answer: %v", err)
	}
	_, err = f.hub.FeishuAnswer(ctx, "oc_test", "om_approval", "bad-gen", "ou_operator", id, actor.Generation-1, json.RawMessage("{\"decision\":\"accept\"}"))
	conflict(t, err)
	var start = make(chan struct{})
	var done = make(chan struct {
		remote bool
		err    error
	}, 2)
	go func() {
		<-start
		_, err := f.hub.FeishuAnswer(ctx, "oc_test", "om_approval", "action-1", "ou_operator", id, actor.Generation, json.RawMessage("{\"decision\":\"accept\"}"))
		done <- struct {
			remote bool
			err    error
		}{true, err}
	}()
	go func() {
		<-start
		_, err := f.hub.AnswerPrompt(ctx, actor, id, json.RawMessage("{\"decision\":\"decline\"}"), "terminal")
		done <- struct {
			remote bool
			err    error
		}{false, err}
	}()
	close(start)
	winners := 0
	remoteWon := false
	for range 2 {
		result := <-done
		if result.err == nil {
			winners++
			remoteWon = result.remote
		} else {
			conflict(t, result.err)
		}
	}
	if winners != 1 || countEvents(t, f, "prompt.responding", id) != 1 {
		t.Fatalf("competing surfaces accepted %d answers", winners)
	}
	state, err := f.hub.FeishuPromptState(ctx, actor.WorkspaceID, id)
	ok(t, err)
	if state != "responding" {
		t.Fatalf("prompt advanced without native evidence: %s", state)
	}
	replayed, err := f.hub.FeishuAnswer(ctx, "oc_test", "om_approval", "action-1", "ou_operator", id, actor.Generation, json.RawMessage(" { \"decision\":\"accept\" } "))
	if remoteWon {
		ok(t, err)
		if replayed.ID != id || replayed.State != "responding" {
			t.Fatalf("remote retry did not recover the initial result: %+v", replayed)
		}
	} else {
		conflict(t, err)
	}
	_, err = f.hub.FeishuAnswer(ctx, "oc_test", "om_approval", "action-2", "ou_other", id, actor.Generation, json.RawMessage("{\"decision\":\"accept\"}"))
	conflict(t, err)
	_, err = f.hub.ApplyCallback(ctx, actor, adapter.Callback{Adapter: "codex", Event: "serverRequest/resolved", PromptResolved: &adapter.PromptResolution{NativeScope: "connection", NativeID: "request-1", Evidence: "native server observed resolve"}})
	ok(t, err)
	state, err = f.hub.FeishuPromptState(ctx, actor.WorkspaceID, id)
	ok(t, err)
	if state != "resolved" {
		t.Fatalf("native confirmation not projected: %s", state)
	}
}

func TestFeishuInputRequiresNativeQuestionIDsAndSupportedCapability(t *testing.T) {
	f := setup(t)
	ctx, workspace := f.ctx, f.actor.WorkspaceID
	caps, err := json.Marshal([]adapter.Capability{{Name: "prompt_response", Status: "supported"}})
	ok(t, err)
	actor, err := f.hub.Activate(ctx, f.actor, hub.InstanceSpec{Adapter: "codex", Capabilities: caps}, json.RawMessage("{}"))
	ok(t, err)
	ok(t, f.hub.BindFeishuGroup(ctx, workspace, "oc_test"))
	display := json.RawMessage("{\"questions\":[{\"id\":\"path\"}]}")
	id, err := f.hub.OpenPrompt(ctx, actor, hub.PromptSpec{Kind: "input", NativeScope: "connection", NativeID: "one", Display: display})
	ok(t, err)
	ok(t, f.hub.SaveFeishuCard(ctx, workspace, fmt.Sprintf("prompt:%d", id), "om_question", "sha"))
	_, err = f.hub.FeishuAnswer(ctx, "oc_test", "om_question", "bad", "ou_operator", id, actor.Generation, json.RawMessage("{\"answers\":{\"wrong\":[\"value\"]}}"))
	if !errors.Is(err, hub.ErrInvalid) {
		t.Fatalf("mismatched native question ID accepted: %v", err)
	}
	_, err = f.hub.FeishuAnswer(ctx, "oc_test", "om_question", "good", "ou_operator", id, actor.Generation, json.RawMessage("{\"answers\":{\"path\":[\"value\"]}}"))
	ok(t, err)
	_, err = f.hub.ApplyCallback(ctx, actor, adapter.Callback{Adapter: "codex", Event: "serverRequest/resolved", PromptResolved: &adapter.PromptResolution{NativeScope: "connection", NativeID: "one", Evidence: "native server observed resolve"}})
	ok(t, err)
	unverified, err := f.hub.Activate(ctx, actor, hub.InstanceSpec{Adapter: "codex", Capabilities: json.RawMessage("[{\"name\":\"prompt_response\",\"status\":\"unverified\"}]")}, json.RawMessage("{}"))
	ok(t, err)
	id, err = f.hub.OpenPrompt(ctx, unverified, hub.PromptSpec{Kind: "input", NativeScope: "connection2", NativeID: "two", Display: display})
	ok(t, err)
	ok(t, f.hub.SaveFeishuCard(ctx, workspace, fmt.Sprintf("prompt:%d", id), "om_unverified", "sha"))
	_, err = f.hub.FeishuAnswer(ctx, "oc_test", "om_unverified", "unauthorized", "ou_operator", id, unverified.Generation, json.RawMessage("{\"answers\":{\"path\":[\"value\"]}}"))
	conflict(t, err)
	snapshot, err := f.hub.Dashboard(ctx, workspace)
	ok(t, err)
	if len(snapshot.Prompts) != 1 || snapshot.Prompts[0].FeishuAnswerable {
		t.Fatalf("unverified prompt advertises a button: %+v", snapshot.Prompts)
	}
}
