package hub

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	"agent-teams/internal/policy"
	"agent-teams/internal/worktree"
)

type LaunchContext struct {
	ResumeSession string           `json:"resume_session,omitempty"`
	CWD           string           `json:"cwd,omitempty"`
	Policy        *policy.Snapshot `json:"policy,omitempty"`
	Worktree      *worktree.Entry  `json:"worktree,omitempty"`
}

type InstanceSpec struct {
	Launch       LaunchContext   `json:"launch,omitempty"`
	Adapter      string          `json:"adapter"`
	Pane         string          `json:"pane"`
	CLISession   string          `json:"cli_session"`
	Capabilities json.RawMessage `json:"capabilities"`
	Process      json.RawMessage `json:"process"`
	Status       string          `json:"status"`
}

type Handoff struct {
	FromGeneration int64
	ToGeneration   int64
	Payload        json.RawMessage
}

type InstanceActivation struct {
	Role             *Role  `json:"role,omitempty"`
	PreviousPane     string `json:"previous_pane,omitempty"`
	PreviousGone     bool   `json:"previous_gone,omitempty"`
	ConfirmedStopped bool   `json:"confirmed_stopped,omitempty"`
	adopted          bool
}

// Activate installs a registered instance after the caller has verified the native
// session and the handoff boundary. It fences the previous generation atomically.
func (h *Hub) Activate(ctx context.Context, previous Actor, spec InstanceSpec, handoff json.RawMessage) (Actor, error) {
	return h.activate(ctx, previous, spec, handoff, InstanceActivation{})
}

func (h *Hub) activate(ctx context.Context, previous Actor, spec InstanceSpec, handoff json.RawMessage, activation InstanceActivation) (Actor, error) {
	if spec.Adapter == "" || (previous.Generation == 0 && len(handoff) != 0) ||
		(previous.Generation != 0 && len(handoff) == 0) {
		return Actor{}, fmt.Errorf("%w: adapter and generation-appropriate handoff required", ErrInvalid)
	}
	payload, err := canonicalJSON(handoff)
	if err != nil {
		return Actor{}, err
	}
	capabilities, err := canonicalJSON(spec.Capabilities)
	if err != nil {
		return Actor{}, err
	}
	process, err := canonicalJSON(spec.Process)
	if err != nil {
		return Actor{}, err
	}
	if spec.Status == "" {
		spec.Status = "unknown"
	}
	launch, err := json.Marshal(spec.Launch)
	if err != nil {
		return Actor{}, err
	}
	var nextPolicy, nextSubscriptions string
	if activation.Role != nil {
		if activation.Role.CLI != spec.Adapter || spec.Pane == "" {
			return Actor{}, fmt.Errorf("%w: staged adapter and pane must match", ErrInvalid)
		}
		nextPolicy, err = canonicalJSON(activation.Role.Policy)
		if err != nil {
			return Actor{}, err
		}
		if activation.Role.Subscriptions != nil {
			nextSubscriptions, err = canonicalJSON(activation.Role.Subscriptions)
			if err != nil {
				return Actor{}, err
			}
		}
	}
	next := previous
	next.Generation++
	err = h.store.Write(ctx, func(tx *sql.Tx) error {
		generation, err := roleGeneration(ctx, tx, previous.WorkspaceID, previous.RoleID)
		if err != nil {
			return err
		}
		if generation != previous.Generation {
			return fmt.Errorf("%w: role generation changed to %d", ErrConflict, generation)
		}
		at := currentTime()
		if activation.adopted {
			var cli string
			if err := tx.QueryRowContext(ctx, "SELECT cli FROM roles WHERE workspace_id=? AND id=?",
				previous.WorkspaceID, previous.RoleID).Scan(&cli); err != nil {
				return notFound(err)
			}
			if cli != spec.Adapter {
				return fmt.Errorf("%w: role adapter changed to %s", ErrConflict, cli)
			}
			var owner int64
			err := tx.QueryRowContext(ctx, `SELECT i.role_id FROM instances i JOIN roles r
				ON r.id=i.role_id AND r.current_generation=i.generation AND r.deleted_at IS NULL
				WHERE i.tmux_pane=? LIMIT 1`, spec.Pane).Scan(&owner)
			if err == nil {
				return fmt.Errorf("%w: pane %s is already registered to role %d", ErrConflict, spec.Pane, owner)
			}
			if err != sql.ErrNoRows {
				return err
			}
		}
		if generation > 0 && (activation.Role != nil || activation.adopted) {
			var priorID int64
			var pane, status, vendor string
			if err := tx.QueryRowContext(ctx, `SELECT id,coalesce(tmux_pane,''),status,adapter FROM instances WHERE workspace_id=? AND role_id=? AND generation=?`,
				previous.WorkspaceID, previous.RoleID, previous.Generation).Scan(&priorID, &pane, &status, &vendor); err != nil {
				return notFound(err)
			}
			if pane != activation.PreviousPane {
				return fmt.Errorf("%w: previous pane changed during warm handoff", ErrConflict)
			}
			if activation.adopted && !activation.PreviousGone {
				return fmt.Errorf("%w: existing role owner must be absent before adoption", ErrConflict)
			}
			if activation.PreviousGone {
				if err := stalePrompts(ctx, tx, previous, priorID, true, "verified prior native instance lost during handoff", at); err != nil {
					return err
				}
			} else {
				waiting, err := promptWaiting(ctx, tx, priorID)
				if err != nil {
					return err
				}
				if waiting {
					return fmt.Errorf("%w: previous instance still has a native prompt", ErrConflict)
				}
				confirmed := activation.ConfirmedStopped && status == "unknown" && (vendor == "claude" || vendor == "agy" || vendor == "codex")
				if status != "idle" && status != "offline" && !confirmed {
					return fmt.Errorf("%w: previous instance is %s", ErrConflict, status)
				}
				if confirmed {
					if err := event(ctx, tx, previous, "operator", "instance.stopped_confirmed", priorID, "", at, nil); err != nil {
						return err
					}
				}
			}
		}
		var id int64
		if err := tx.QueryRowContext(ctx, `INSERT INTO instances(workspace_id,role_id,generation,tmux_pane,cli_session_id,adapter,status,
		    capabilities_json,process_json,started_at,launch_json)
		    VALUES(?,?,?,NULLIF(?,''),NULLIF(?,''),?,?,?,?,?,?) RETURNING id`,
			next.WorkspaceID, next.RoleID, next.Generation, spec.Pane, spec.CLISession, spec.Adapter, spec.Status,
			capabilities, process, at, string(launch)).Scan(&id); err != nil {
			return err
		}
		if generation > 0 {
			if _, err := tx.ExecContext(ctx, "UPDATE instances SET status='offline',ended_at=? WHERE role_id=? AND generation=?",
				at, next.RoleID, generation); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO instance_handoffs VALUES(?,?,?,?,?,?)",
				next.WorkspaceID, next.RoleID, generation, next.Generation, payload, at); err != nil {
				return err
			}
		}
		if activation.Role != nil {
			if _, err := tx.ExecContext(ctx, "UPDATE roles SET cli=?,duties=?,policy_json=?,subscriptions_json=coalesce(NULLIF(?,''),subscriptions_json) WHERE workspace_id=? AND id=?",
				activation.Role.CLI, activation.Role.Duties, nextPolicy, nextSubscriptions, next.WorkspaceID, next.RoleID); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, "UPDATE roles SET current_generation=? WHERE workspace_id=? AND id=?",
			next.Generation, next.WorkspaceID, next.RoleID); err != nil {
			return err
		}
		data := map[string]any{"previous_generation": generation}
		if activation.adopted {
			data["adopted"] = true
		}
		return event(ctx, tx, next, "operator", "instance.activated", id, "", at, data)
	})
	if err != nil {
		return Actor{}, err
	}
	return next, nil
}

func loadHandoff(ctx context.Context, reader storeReader, actor Actor) (*Handoff, error) {
	var handoff Handoff
	var payload string
	err := reader.QueryRowContext(ctx, `SELECT from_generation,to_generation,payload_json FROM instance_handoffs
	WHERE workspace_id=? AND role_id=? AND to_generation=?`, actor.WorkspaceID, actor.RoleID, actor.Generation).
		Scan(&handoff.FromGeneration, &handoff.ToGeneration, &payload)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	handoff.Payload = json.RawMessage(payload)
	return &handoff, nil
}

type storeReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}
