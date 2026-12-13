package hub

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"agent-teams/internal/policy"
	"agent-teams/internal/store"
)

const MaxEphemeralRoles = 4

type ephemeralTaskSpec struct {
	Model      string
	CLI        string
	ReviewRole string
}

func ephemeralTaskDestination(raw json.RawMessage, owner int64, pool string, cli, review, model *string) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	_, hasCLI := fields["ephemeral_cli"]
	_, hasReview := fields["review_role"]
	if hasReview && review == nil {
		return fmt.Errorf("%w: review_role must be a string", ErrInvalid)
	}
	if !hasCLI {
		if _, ok := fields["ephemeral_model"]; ok {
			return fmt.Errorf("%w: ephemeral_model requires ephemeral_cli", ErrInvalid)
		}
		if hasReview && pool != "" {
			return fmt.Errorf("%w: review_role requires a dedicated owner", ErrInvalid)
		}
		return taskDestination(raw, owner, pool)
	}
	if _, ok := fields["owner_role_id"]; ok {
		return fmt.Errorf("%w: ephemeral_cli excludes owner_role_id", ErrInvalid)
	}
	if _, ok := fields["pool"]; ok {
		return fmt.Errorf("%w: ephemeral_cli excludes pool", ErrInvalid)
	}
	if cli == nil {
		return fmt.Errorf("%w: ephemeral_cli required", ErrInvalid)
	}
	if model != nil {
		if err := (policy.Role{Model: *model}).ValidateModel(); err != nil {
			return fmt.Errorf("%w: %v", ErrInvalid, err)
		}
	}
	return validateRoleCLI(*cli)
}

func (h *Hub) prepareEphemeralPolicy(ctx context.Context, workspace int64, spec *ephemeralTaskSpec) (taskPolicySelection, error) {
	var out taskPolicySelection
	var err error
	out.loaded, err = workspaceRow(h.store.Reader().QueryRowContext(ctx, "SELECT "+workspaceFields+" FROM workspaces WHERE id=? AND deleted_at IS NULL", workspace))
	if err != nil {
		return out, err
	}
	raw, err := json.Marshal(policy.Role{Model: spec.Model, Ephemeral: true, Mode: "on_demand", ReviewRole: spec.ReviewRole})
	if err != nil {
		return out, err
	}
	out.rolePolicy = string(raw)
	out.fallback, _, err = policy.LoadForRole(out.loaded.Root, out.loaded.Config, raw)
	return out, err
}

func createEphemeralRole(ctx context.Context, tx *sql.Tx, workspace int64, spec *ephemeralTaskSpec, metadata string) (int64, error) {
	if spec.ReviewRole != "" {
		var found bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM roles WHERE workspace_id=? AND name=? AND deleted_at IS NULL)", workspace, spec.ReviewRole).Scan(&found); err != nil {
			return 0, err
		}
		if !found {
			return 0, fmt.Errorf("%w: review_role must name a workspace role", ErrInvalid)
		}
	}
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM roles WHERE workspace_id=? AND deleted_at IS NULL AND json_extract(policy_json,'$.ephemeral')=1`, workspace).Scan(&count); err != nil {
		return 0, err
	}
	if count >= MaxEphemeralRoles {
		return 0, fmt.Errorf("%w: ephemeral role limit reached", ErrConflict)
	}
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return 0, err
	}
	name := "tmp-" + spec.CLI + "-" + hex.EncodeToString(suffix[:])
	var id int64
	if err := tx.QueryRowContext(ctx, `INSERT INTO roles(workspace_id,name,cli,policy_json) VALUES(?,?,?,?) RETURNING id`, workspace, name, spec.CLI, metadata).Scan(&id); err != nil {
		return 0, err
	}
	err := event(ctx, tx, Actor{WorkspaceID: workspace, RoleID: id}, "operator", "role.created", id, "", currentTime(), nil)
	return id, err
}

// Eligibility is read again inside the deletion transaction after retirement.
func ephemeralRoleStatus(ctx context.Context, r store.Reader, workspace, role int64) (string, error) {
	var status string
	err := r.QueryRowContext(ctx, `SELECT CASE WHEN r.current_generation=0 THEN 'offline' ELSE coalesce(i.status,'unknown') END
 FROM roles r LEFT JOIN instances i ON i.workspace_id=r.workspace_id AND i.role_id=r.id AND i.generation=r.current_generation
 WHERE r.workspace_id=? AND r.id=? AND r.deleted_at IS NULL AND json_extract(r.policy_json,'$.ephemeral')=1
 AND NOT EXISTS(SELECT 1 FROM tasks t WHERE t.workspace_id=r.workspace_id AND (t.owner_role_id=r.id OR t.reviewer_role_id=r.id) AND t.state NOT IN ('closed','cancelled'))
 AND NOT EXISTS(SELECT 1 FROM pending_prompts p WHERE p.workspace_id=r.workspace_id AND p.role_id=r.id AND p.state IN ('open','responding'))`, workspace, role).Scan(&status)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return status, err
}

func (h *Hub) deleteEphemeralRole(ctx context.Context, workspace, role int64) error {
	return h.store.Write(ctx, func(tx *sql.Tx) error {
		status, err := ephemeralRoleStatus(ctx, tx, workspace, role)
		if err != nil || status != "offline" {
			return err
		}
		at := currentTime()
		if _, err := tx.ExecContext(ctx, "UPDATE roles SET deleted_at=? WHERE workspace_id=? AND id=?", at, workspace, role); err != nil {
			return err
		}
		return event(ctx, tx, Actor{WorkspaceID: workspace, RoleID: role}, "operator", "role.deleted", role, "", at, nil)
	})
}

func (h *Hub) ephemeralRecycleTargets(ctx context.Context, workspace, entity, role, seq int64, kind string) ([]int64, error) {
	var candidates []int64
	if kind == "instance.callback" {
		var idle bool
		if err := h.store.Reader().QueryRowContext(ctx, `SELECT coalesce(json_extract(data_json,'$.status')='idle' AND json_extract(data_json,'$.status_changed')=1,0) FROM events WHERE seq=?`, seq).Scan(&idle); err != nil {
			return nil, err
		}
		if !idle {
			return nil, nil
		}
		candidates = []int64{role}
	} else {
		rows, err := h.store.Reader().QueryContext(ctx, `SELECT owner_role_id FROM tasks WHERE workspace_id=? AND id=? UNION SELECT reviewer_role_id FROM tasks WHERE workspace_id=? AND id=? AND reviewer_role_id IS NOT NULL`, workspace, entity, workspace, entity)
		if err != nil {
			return nil, err
		}
		candidates, err = readRows(rows, func(row scanner) (int64, error) { var id int64; err := row.Scan(&id); return id, err })
		if err != nil {
			return nil, err
		}
	}
	var out []int64
	for _, id := range candidates {
		status, err := ephemeralRoleStatus(ctx, h.store.Reader(), workspace, id)
		if err != nil {
			return nil, err
		}
		if status == "idle" || status == "offline" {
			out = append(out, id)
		}
	}
	return out, nil
}

func (h *Hub) recycleEphemeralRole(ctx context.Context, workspace, role int64) error {
	var status string
	var ws Workspace
	err := h.store.View(ctx, func(r store.Reader) error {
		var err error
		status, err = ephemeralRoleStatus(ctx, r, workspace, role)
		if err != nil || status != "idle" {
			return err
		}
		ws, err = workspaceRow(r.QueryRowContext(ctx, "SELECT "+workspaceFields+" FROM workspaces WHERE id=? AND deleted_at IS NULL", workspace))
		return err
	})
	if err != nil {
		return err
	}
	if status == "offline" {
		return h.deleteEphemeralRole(ctx, workspace, role)
	}
	if status != "idle" {
		return nil
	}
	if h.roleLifecycle == nil {
		return fmt.Errorf("%w: role lifecycle controller is not configured", ErrConflict)
	}
	if _, err := h.roleLifecycle(ctx, ws, role, "retire", RoleLifecycleOptions{}); err != nil {
		return err
	}
	return h.deleteEphemeralRole(ctx, workspace, role)
}
