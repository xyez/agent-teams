package hub

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
)

type Workspace struct {
	ID      int64           `json:"id"`
	Key     string          `json:"key"`
	Root    string          `json:"root_path"`
	Config  json.RawMessage `json:"config"`
	Created string          `json:"created_at"`
}

type Role struct {
	ID                int64           `json:"id"`
	WorkspaceID       int64           `json:"workspace_id"`
	Name              string          `json:"name"`
	CLI               string          `json:"cli"`
	Duties            string          `json:"duties"`
	Subscriptions     json.RawMessage `json:"subscriptions"`
	Policy            json.RawMessage `json:"policy"`
	CurrentGeneration int64           `json:"current_generation"`
}

func requireWorkspace(ctx context.Context, tx *sql.Tx, id int64) error {
	var found int64
	return notFound(tx.QueryRowContext(ctx, "SELECT id FROM workspaces WHERE id=? AND deleted_at IS NULL", id).Scan(&found))
}

type scanner interface{ Scan(...any) error }

func workspaceRow(row scanner) (Workspace, error) {
	var value Workspace
	var config string
	err := row.Scan(&value.ID, &value.Key, &value.Root, &config, &value.Created)
	value.Config = json.RawMessage(config)
	return value, notFound(err)
}

func roleRow(row scanner) (Role, error) {
	var value Role
	var subscriptions, policy string
	err := row.Scan(&value.ID, &value.WorkspaceID, &value.Name, &value.CLI, &value.Duties,
		&subscriptions, &policy, &value.CurrentGeneration)
	value.Subscriptions, value.Policy = json.RawMessage(subscriptions), json.RawMessage(policy)
	return value, notFound(err)
}

const workspaceFields = "id,key,root_path,config_json,created_at"
const roleFields = "id,workspace_id,name,cli,duties,subscriptions_json,policy_json,current_generation"

func (h *Hub) Workspaces(ctx context.Context) ([]Workspace, error) {
	rows, err := h.store.Reader().QueryContext(ctx, "SELECT "+workspaceFields+" FROM workspaces WHERE deleted_at IS NULL ORDER BY id")
	if err != nil {
		return nil, err
	}
	return readRows(rows, func(r scanner) (Workspace, error) { return workspaceRow(r) })
}

func (h *Hub) Workspace(ctx context.Context, id int64) (Workspace, error) {
	return workspaceRow(h.store.Reader().QueryRowContext(ctx, "SELECT "+workspaceFields+" FROM workspaces WHERE id=? AND deleted_at IS NULL", id))
}

func readRows[T any](rows *sql.Rows, scan func(scanner) (T, error)) ([]T, error) {
	defer rows.Close()
	out := make([]T, 0)
	for rows.Next() {
		item, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (h *Hub) PutWorkspace(ctx context.Context, w Workspace) (int64, error) {
	if w.ID == 0 {
		return h.CreateWorkspace(ctx, w.Key, w.Root, w.Config)
	}
	if w.Key == "" || w.Root == "" {
		return 0, fmt.Errorf("%w: workspace key and root required", ErrInvalid)
	}
	payload, err := canonicalJSON(w.Config)
	if err != nil {
		return 0, err
	}
	err = h.store.Write(ctx, func(tx *sql.Tx) error {
		at := currentTime()
		res, err := tx.ExecContext(ctx, "UPDATE workspaces SET key=?,root_path=?,config_json=? WHERE id=? AND deleted_at IS NULL",
			w.Key, w.Root, payload, w.ID)
		if err := changedRow(res, err); err != nil {
			return err
		}
		return event(ctx, tx, Actor{WorkspaceID: w.ID}, "operator", "workspace.updated", w.ID, "", at, nil)
	})
	return w.ID, err
}

func (h *Hub) DeleteWorkspace(ctx context.Context, id int64) error {
	return h.store.Write(ctx, func(tx *sql.Tx) error {
		if err := requireWorkspace(ctx, tx, id); err != nil {
			return err
		}
		var used bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM roles WHERE workspace_id=? AND deleted_at IS NULL)
			OR EXISTS(SELECT 1 FROM messages WHERE workspace_id=?) OR EXISTS(SELECT 1 FROM tasks WHERE workspace_id=?)
			OR EXISTS(SELECT 1 FROM feishu_bindings WHERE workspace_id=?) OR EXISTS(SELECT 1 FROM subscription_cursors WHERE workspace_id=?)`,
			id, id, id, id, id).Scan(&used); err != nil {
			return err
		}
		if used {
			return fmt.Errorf("%w: workspace has dependent state", ErrConflict)
		}
		at := currentTime()
		if _, err := tx.ExecContext(ctx, "UPDATE workspaces SET deleted_at=? WHERE id=?", at, id); err != nil {
			return err
		}
		return event(ctx, tx, Actor{WorkspaceID: id}, "operator", "workspace.deleted", id, "", at, nil)
	})
}

func (h *Hub) Roles(ctx context.Context, workspaceID int64) ([]Role, error) {
	rows, err := h.store.Reader().QueryContext(ctx, "SELECT "+roleFields+" FROM roles WHERE workspace_id=? AND deleted_at IS NULL ORDER BY id", workspaceID)
	if err != nil {
		return nil, err
	}
	return readRows(rows, func(r scanner) (Role, error) { return roleRow(r) })
}

func (h *Hub) Role(ctx context.Context, workspaceID, id int64) (Role, error) {
	return roleRow(h.store.Reader().QueryRowContext(ctx, "SELECT "+roleFields+" FROM roles WHERE workspace_id=? AND id=? AND deleted_at IS NULL", workspaceID, id))
}

func (h *Hub) PutRole(ctx context.Context, role Role) (int64, error) {
	if role.Name == "" || role.CLI == "" {
		return 0, fmt.Errorf("%w: role name and CLI required", ErrInvalid)
	}
	subscriptions, err := canonicalJSON(role.Subscriptions)
	if err != nil {
		return 0, err
	}
	policy, err := canonicalJSON(role.Policy)
	if err != nil {
		return 0, err
	}
	err = h.store.Write(ctx, func(tx *sql.Tx) error {
		if err := requireWorkspace(ctx, tx, role.WorkspaceID); err != nil {
			return err
		}
		kind := "role.updated"
		if role.ID == 0 {
			kind = "role.created"
			if err := tx.QueryRowContext(ctx, `INSERT INTO roles(workspace_id,name,cli,duties,subscriptions_json,policy_json)
				VALUES(?,?,?,?,?,?) RETURNING id`, role.WorkspaceID, role.Name, role.CLI, role.Duties, subscriptions, policy).Scan(&role.ID); err != nil {
				return err
			}
		} else {
			res, err := tx.ExecContext(ctx, `UPDATE roles SET name=?,cli=?,duties=?,subscriptions_json=?,policy_json=?
				WHERE workspace_id=? AND id=? AND deleted_at IS NULL`, role.Name, role.CLI, role.Duties, subscriptions, policy, role.WorkspaceID, role.ID)
			if err := changedRow(res, err); err != nil {
				return err
			}
		}
		return event(ctx, tx, Actor{WorkspaceID: role.WorkspaceID, RoleID: role.ID}, "operator", kind, role.ID, "", currentTime(), nil)
	})
	return role.ID, err
}

func (h *Hub) DeleteRole(ctx context.Context, workspaceID, id int64) error {
	return h.store.Write(ctx, func(tx *sql.Tx) error {
		gen, err := roleGeneration(ctx, tx, workspaceID, id)
		if err != nil {
			return err
		}
		var used bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM messages WHERE sender_role_id=? OR recipient_role_id=?)
			OR EXISTS(SELECT 1 FROM tasks WHERE owner_role_id=?) OR EXISTS(SELECT 1 FROM feishu_role_topics WHERE role_id=?)`, id, id, id, id).Scan(&used); err != nil {
			return err
		}
		if gen != 0 || used {
			return fmt.Errorf("%w: role has dependent state", ErrConflict)
		}
		at := currentTime()
		if _, err := tx.ExecContext(ctx, "UPDATE roles SET deleted_at=? WHERE id=?", at, id); err != nil {
			return err
		}
		return event(ctx, tx, Actor{WorkspaceID: workspaceID, RoleID: id}, "operator", "role.deleted", id, "", at, nil)
	})
}

func changedRow(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err == nil && count == 0 {
		return ErrNotFound
	}
	return err
}
