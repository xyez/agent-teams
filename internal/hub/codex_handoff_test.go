package hub

import (
	"context"
	"errors"
	"testing"
)

func TestCodexConfirmedUnknownHandoff(t *testing.T) {
	ctx := context.Background()
	h, ws, _, id := roleLifecycleFixture(t)
	spec := InstanceSpec{Adapter: "codex", Pane: "%1"}
	actor, err := h.Activate(ctx, Actor{WorkspaceID: ws.ID, RoleID: id}, spec, nil)
	mustAuto(t, err)
	handoff := func(confirmed bool) error {
		_, err := h.activate(ctx, actor, InstanceSpec{Adapter: "codex", Pane: "%2"}, []byte("{}"), InstanceActivation{Role: &Role{CLI: "codex"}, PreviousPane: spec.Pane, ConfirmedStopped: confirmed})
		return err
	}
	if err := handoff(false); !errors.Is(err, ErrConflict) {
		t.Fatalf("unconfirmed: %v", err)
	}
	mustAuto(t, h.SetInstanceStatus(ctx, actor, "busy"))
	if err := handoff(true); !errors.Is(err, ErrConflict) {
		t.Fatalf("busy: %v", err)
	}
	mustAuto(t, h.SetInstanceStatus(ctx, actor, "unknown"))
	mustAuto(t, handoff(true))
	actor.Generation++
	spec.Pane = "%2"
	_, err = h.OpenPrompt(ctx, actor, PromptSpec{NativeScope: "turn", NativeID: "approval", Kind: "permission"})
	mustAuto(t, err)
	if err := handoff(true); !errors.Is(err, ErrConflict) {
		t.Fatalf("pending prompt: %v", err)
	}
}
