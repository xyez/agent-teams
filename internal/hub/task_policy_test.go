package hub

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"agent-teams/internal/policy"
	"agent-teams/internal/store"
)

func TestTaskPolicySelectionFencesFallbackConfigurationAndInstanceChanges(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ctx := context.Background()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h := New(db)
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "rules.md"), []byte("fixture policy"), 0600); err != nil {
		t.Fatal(err)
	}
	workspace, err := h.CreateWorkspace(ctx, "test", root, json.RawMessage(`{"policy_files":["rules.md"]}`))
	if err != nil {
		t.Fatal(err)
	}
	owner, err := h.CreateRole(ctx, workspace, "owner", "codex", "")
	if err != nil {
		t.Fatal(err)
	}
	actor, err := h.Activate(ctx, Actor{WorkspaceID: workspace, RoleID: owner}, InstanceSpec{Adapter: "fixture"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	rolePath := filepath.Join(root, "role.md")
	if err := os.WriteFile(rolePath, []byte("role policy"), 0600); err != nil {
		t.Fatal(err)
	}
	role, err := h.Role(ctx, workspace, owner)
	if err != nil {
		t.Fatal(err)
	}
	role.Policy = json.RawMessage(`{"policy_files":["role.md"]}`)
	if _, err := h.PutRole(ctx, role); err != nil {
		t.Fatal(err)
	}
	prepared, err := h.prepareTaskPolicy(ctx, workspace, owner)
	if err != nil {
		t.Fatal(err)
	}
	if prepared.fallback == nil || len(prepared.fallback.Sources) != 2 || prepared.fallback.Sources[0].Path != rolePath {
		t.Fatalf("role policy was not loaded: %+v", prepared.fallback)
	}
	role.Policy = json.RawMessage(`{"policy_files":["changed.md"]}`)
	if _, err := h.PutRole(ctx, role); err != nil {
		t.Fatal(err)
	}
	err = db.Write(ctx, func(tx *sql.Tx) error { _, err := prepared.selectPolicy(ctx, tx, workspace, owner); return err })
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("stale role policy selected: %v", err)
	}
	role.Policy = json.RawMessage(`{"policy_files":["role.md"]}`)
	if _, err := h.PutRole(ctx, role); err != nil {
		t.Fatal(err)
	}
	ws, err := h.Workspace(ctx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	ws.Config = json.RawMessage(`{"policy_files":["rules.md"],"tmux_session":"changed"}`)
	if _, err := h.PutWorkspace(ctx, ws); err != nil {
		t.Fatal(err)
	}
	err = db.Write(ctx, func(tx *sql.Tx) error { _, err := prepared.selectPolicy(ctx, tx, workspace, owner); return err })
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("stale workspace configuration selected: %v", err)
	}
	recorded, _, err := policy.LoadForRole(root, ws.Config, role.Policy)
	if err != nil {
		t.Fatal(err)
	}
	recorded.Entry = filepath.Join(root, "managed.md")
	actor, err = h.Activate(ctx, actor, InstanceSpec{Adapter: "fixture", Launch: LaunchContext{Policy: recorded}}, json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	prepared, err = h.prepareTaskPolicy(ctx, workspace, owner)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "rules.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(rolePath); err != nil {
		t.Fatal(err)
	}
	ws.Config = json.RawMessage(`{"policy_files":["missing.md"]}`)
	if _, err := h.PutWorkspace(ctx, ws); err != nil {
		t.Fatal(err)
	}
	err = db.Write(ctx, func(tx *sql.Tx) error {
		selected, err := prepared.selectPolicy(ctx, tx, workspace, owner)
		if err == nil && (selected == nil || selected.SHA256 != recorded.SHA256 || selected.Entry != "") {
			t.Errorf("recorded policy selected %+v", selected)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	// Preparation against an instance snapshot cannot silently fall back to files
	// if that instance loses its recorded policy before the writer transaction.
	actor, err = h.Activate(ctx, actor, InstanceSpec{Adapter: "fixture"}, json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	err = db.Write(ctx, func(tx *sql.Tx) error { _, err := prepared.selectPolicy(ctx, tx, workspace, owner); return err })
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("unprepared fallback was selected: %v", err)
	}
}
