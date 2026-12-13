package hub

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"agent-teams/internal/adapter"
	"agent-teams/internal/store"
)

func TestAGYIdleRecoveryFencesNativeChangesAndPendingPrompts(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "agt.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h := New(db)
	require := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	workspace, err := h.CreateWorkspace(ctx, "test", t.TempDir(), nil)
	require(err)
	role, err := h.CreateRole(ctx, workspace, "lead", "agy", "")
	require(err)
	owner, err := h.Activate(ctx, Actor{WorkspaceID: workspace, RoleID: role}, InstanceSpec{Adapter: "agy", Pane: "%9", Status: "busy"}, nil)
	require(err)
	_, err = h.Send(ctx, Actor{WorkspaceID: workspace}, MessageSpec{RecipientRoleID: role, Key: "wake", Payload: []byte(`{"body":"wake"}`)})
	require(err)
	pending := func() []agyPendingInstance {
		t.Helper()
		candidates, err := h.agyPending(ctx)
		require(err)
		return candidates
	}
	initial := pending()
	if len(initial) != 1 {
		t.Fatalf("pending candidates: %+v", initial)
	}
	_, err = h.ApplyCallback(ctx, owner, adapter.Callback{Adapter: "agy", Event: "PreInvocation", Status: "busy"})
	require(err)
	require(h.recoverAGYIdle(ctx, initial[0]))
	recent := pending()
	if len(recent) != 1 || recent[0].LatestEvent <= initial[0].LatestEvent {
		t.Fatalf("fence did not preserve fresh busy observation: %+v", recent)
	}
	require(h.recoverAGYIdle(ctx, recent[0]))
	if got := pending(); len(got) != 0 {
		t.Fatalf("expected recovered idle state: %+v", got)
	}
	events, err := h.Events(ctx, workspace, 0, 50)
	require(err)
	latest := events[len(events)-1]
	if latest.Type != "instance.callback" || latest.Generation.Int64 != owner.Generation ||
		string(latest.Data) != `{"adapter":"agy","event":"NativeIdleComposer","status":"idle","status_changed":true}` {
		t.Fatalf("existing residents cannot consume idle event: %+v", latest)
	}
	_, err = h.ApplyCallback(ctx, owner, adapter.Callback{Adapter: "agy", Event: "PreInvocation", Status: "busy"})
	require(err)
	beforePrompt := pending()
	if len(beforePrompt) != 1 {
		t.Fatalf("expected busy role before prompt: %+v", beforePrompt)
	}
	_, err = h.ApplyCallback(ctx, owner, adapter.Callback{Adapter: "agy", Event: "PermissionRequest",
		Prompt: &adapter.Prompt{NativeScope: "scope", NativeID: "native", Kind: "permission", Display: []byte(`{}`)}})
	require(err)
	require(h.recoverAGYIdle(ctx, beforePrompt[0]))
	if candidates := pending(); len(candidates) != 0 {
		t.Fatalf("AGY prompt entered automatic recovery: %+v", candidates)
	}
	current, _, err := currentInstance(ctx, db.Reader(), workspace, role)
	require(err)
	if current.Status != "waiting" {
		t.Fatalf("prompt status=%s", current.Status)
	}
}

func TestAGYIdleProbeReceivesPersistedWorkspaceConfig(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "agt.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h := New(db)
	root := t.TempDir()
	config := json.RawMessage(`{"tmux_session":"agy-team"}`)
	workspace, err := h.CreateWorkspace(ctx, "custom", root, config)
	if err != nil {
		t.Fatal(err)
	}
	role, err := h.CreateRole(ctx, workspace, "worker", "agy", "")
	if err != nil {
		t.Fatal(err)
	}
	actor, err := h.Activate(ctx, Actor{WorkspaceID: workspace, RoleID: role}, InstanceSpec{Adapter: "agy", Pane: "%9", Status: "busy"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = h.Send(ctx, Actor{WorkspaceID: workspace}, MessageSpec{RecipientRoleID: role, Key: "wake", Payload: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	called := false
	err = h.runAGYIdleRecovery(ctx, func(_ context.Context, ws Workspace, owner Actor, pane, client string) AGYIdleScreen {
		called = true
		if ws.ID != workspace || ws.Root != root || string(ws.Config) != string(config) || owner != actor || pane != "%9" || client != "agy" {
			t.Errorf("probe workspace %+v actor %+v pane %s", ws, owner, pane)
		}
		cancel()
		return AGYIdleScreen{}
	})
	if !called || err != context.Canceled {
		t.Fatalf("probe called=%v err=%v", called, err)
	}
}

func TestClaudeUnknownRecoveryFencesNativeChangesAndPendingPrompts(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "agt.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h := New(db)
	require := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	workspace, err := h.CreateWorkspace(ctx, "test", t.TempDir(), nil)
	require(err)
	role, err := h.CreateRole(ctx, workspace, "lead", "claude", "")
	require(err)
	owner, err := h.Activate(ctx, Actor{WorkspaceID: workspace, RoleID: role}, InstanceSpec{Adapter: "claude", Pane: "%9", Status: "unknown"}, nil)
	require(err)
	_, err = h.Send(ctx, Actor{WorkspaceID: workspace}, MessageSpec{RecipientRoleID: role, Key: "wake", Payload: []byte(`{"body":"wake"}`)})
	require(err)
	pending := func() []agyPendingInstance {
		t.Helper()
		candidates, err := h.agyPending(ctx)
		require(err)
		return candidates
	}
	_, err = h.ApplyCallback(ctx, owner, adapter.Callback{Adapter: "claude", Event: "UserPromptSubmit", Status: "busy"})
	require(err)
	if candidates := pending(); len(candidates) != 0 {
		t.Fatalf("busy Claude entered idle recovery: %+v", candidates)
	}
	_, err = h.ApplyCallback(ctx, owner, adapter.Callback{Adapter: "claude", Event: "NativeObservation", Status: "unknown"})
	require(err)
	initial := pending()
	if len(initial) != 1 {
		t.Fatalf("pending candidates: %+v", initial)
	}
	_, err = h.ApplyCallback(ctx, owner, adapter.Callback{Adapter: "claude", Event: "NativeObservation", Status: "unknown"})
	require(err)
	require(h.recoverAGYIdle(ctx, initial[0]))
	recent := pending()
	if len(recent) != 1 || recent[0].LatestEvent <= initial[0].LatestEvent {
		t.Fatalf("fence did not preserve fresh unknown observation: %+v", recent)
	}
	require(h.recoverAGYIdle(ctx, recent[0]))
	if got := pending(); len(got) != 0 {
		t.Fatalf("expected recovered idle state: %+v", got)
	}
	events, err := h.Events(ctx, workspace, 0, 50)
	require(err)
	latest := events[len(events)-1]
	if latest.Type != "instance.callback" || latest.Generation.Int64 != owner.Generation ||
		string(latest.Data) != `{"adapter":"claude","event":"NativeIdleComposer","status":"idle","status_changed":true}` {
		t.Fatalf("existing residents cannot consume idle event: %+v", latest)
	}
	_, err = h.ApplyCallback(ctx, owner, adapter.Callback{Adapter: "claude", Event: "NativeObservation", Status: "unknown"})
	require(err)
	beforePrompt := pending()
	if len(beforePrompt) != 1 {
		t.Fatalf("expected unknown role before prompt: %+v", beforePrompt)
	}
	_, err = h.ApplyCallback(ctx, owner, adapter.Callback{Adapter: "claude", Event: "PermissionRequest",
		Prompt: &adapter.Prompt{NativeScope: "scope", NativeID: "native", Kind: "permission", Display: []byte(`{}`)}})
	require(err)
	require(h.recoverAGYIdle(ctx, beforePrompt[0]))
	if candidates := pending(); len(candidates) != 0 {
		t.Fatalf("Claude prompt entered automatic recovery: %+v", candidates)
	}
	current, _, err := currentInstance(ctx, db.Reader(), workspace, role)
	require(err)
	if current.Status != "waiting" {
		t.Fatalf("prompt status=%s", current.Status)
	}
}
