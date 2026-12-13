package hub

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"agent-teams/internal/adapter"
)

type callbackInstance struct {
	id      int64
	adapter string
	session sql.NullString
	status  string
}

// ApplyCallback fences old generations and commits the observed state,
// capabilities, prompt, audit and continuation reservation together.
func (h *Hub) ApplyCallback(ctx context.Context, actor Actor, cb adapter.Callback) (adapter.Result, error) {
	var result adapter.Result
	if cb.Adapter == "" || cb.Event == "" || (cb.Context != nil && cb.Context.Percent != nil &&
		(*cb.Context.Percent < 0 || *cb.Context.Percent > 100)) {
		return result, fmt.Errorf("%w: invalid callback or context sample", ErrInvalid)
	}
	// A replay of the same native event can observe a later transcript.
	turn := cb.DiscussionTurn
	receipt := cb
	receipt.DiscussionTurn = nil
	if cb.Adapter == "agy" && cb.Event == "Stop" {
		receipt.Context = nil
	}
	var commander bool
	body, err := json.Marshal(receipt)
	if err != nil {
		return result, fmt.Errorf("%w: invalid callback: %v", ErrInvalid, err)
	}
	digest := sha256.Sum256(body)
	hash := hex.EncodeToString(digest[:])
	err = h.store.Write(ctx, func(tx *sql.Tx) error {
		if err := fence(ctx, tx, actor); err != nil {
			return err
		}
		var instance callbackInstance
		if err := tx.QueryRowContext(ctx, "SELECT id,adapter,cli_session_id,status FROM instances WHERE role_id=? AND generation=?",
			actor.RoleID, actor.Generation).Scan(&instance.id, &instance.adapter, &instance.session, &instance.status); err != nil {
			return notFound(err)
		}
		if instance.adapter != cb.Adapter || (instance.session.Valid && cb.SessionID != "" && instance.session.String != cb.SessionID) {
			return fmt.Errorf("%w: callback adapter or native session does not own instance", ErrConflict)
		}
		at := currentTime()
		result.Status = instance.status
		if cb.EventID != "" {
			duplicate, err := callbackReceipt(ctx, tx, instance.id, cb.EventID, hash, &result)
			if err != nil || duplicate {
				return err
			}
		}
		if instance.status == "offline" {
			return fmt.Errorf("%w: instance already ended", ErrConflict)
		}
		if turn != nil && cb.Adapter == "agy" && cb.Event == "Stop" && cb.SessionID != "" {
			if err := tx.QueryRowContext(ctx, "SELECT json_type(policy_json,'$.commander') IS 'true' FROM roles WHERE id=?", actor.RoleID).Scan(&commander); err != nil {
				return err
			}
		}
		if err := applyNativePrompt(ctx, tx, actor, instance.id, cb, &result, at); err != nil {
			return err
		}
		if cb.Status == "offline" {
			if err := stalePrompts(ctx, tx, actor, instance.id, true, "session ended", at); err != nil {
				return err
			}
		} else if cb.Adapter == "claude" && cb.Stop && cb.FullyIdle {
			if err := stalePrompts(ctx, tx, actor, instance.id, false, "final Stop without verified native answer", at); err != nil {
				return err
			}
		}
		status, err := callbackStatus(ctx, tx, actor, instance, cb, &result, at)
		if err != nil {
			return err
		}
		result.Status = status
		if err := persistCallbackInstance(ctx, tx, instance, cb, status, at); err != nil {
			return err
		}
		data := map[string]any{"adapter": cb.Adapter, "event": cb.Event, "status": status,
			"continue": result.Continue, "prompt_id": result.PromptID, "status_changed": status != instance.status}
		if cb.Adapter == "agy" && cb.EventID == "" {
			data["event_id_missing"] = true
		}
		if err := event(ctx, tx, actor, "adapter", "instance.callback", instance.id, "", at, data); err != nil {
			return err
		}
		if cb.EventID != "" {
			value, err := json.Marshal(result)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO native_callbacks VALUES(?,?,?,?,?)", instance.id, cb.EventID, hash, string(value), at); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return adapter.Result{}, err
	}
	if commander {
		h.queueDiscussion(actor, cb.SessionID, *turn)
	}
	return result, nil
}

func callbackReceipt(ctx context.Context, tx *sql.Tx, instanceID int64, key, hash string, result *adapter.Result) (bool, error) {
	var previous, raw string
	err := tx.QueryRowContext(ctx, "SELECT request_hash,result_json FROM native_callbacks WHERE instance_id=? AND event_key=?",
		instanceID, key).Scan(&previous, &raw)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if previous != hash {
		return false, fmt.Errorf("%w: callback ID reused with different data", ErrConflict)
	}
	if err := json.Unmarshal([]byte(raw), result); err != nil {
		return false, err
	}
	// Repeated native hooks must never trigger a second continuation.
	result.Duplicate, result.Continue = true, false
	return true, nil
}

func applyNativePrompt(ctx context.Context, tx *sql.Tx, actor Actor, instanceID int64, cb adapter.Callback, result *adapter.Result, at string) error {
	if cb.Prompt != nil {
		id, err := openPrompt(ctx, tx, actor, PromptSpec{NativeScope: cb.Prompt.NativeScope,
			NativeID: cb.Prompt.NativeID, Kind: cb.Prompt.Kind, Display: cb.Prompt.Display, ManualOnly: cb.Adapter != "codex" || !cb.PromptReplyEnabled || cb.Prompt.Inferred})
		if err != nil {
			return err
		}
		result.PromptID = id
	}
	if p := cb.PromptResolved; p != nil && p.NativeScope != "" && p.NativeID != "" && p.Evidence != "" {
		var id int64
		err := tx.QueryRowContext(ctx, `UPDATE pending_prompts SET state='resolved',resolved_at=? WHERE instance_id=? AND
			native_scope=? AND native_id=? AND state IN ('open','responding') RETURNING id`, at, instanceID, p.NativeScope, p.NativeID).Scan(&id)
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		if err == nil {
			if err := event(ctx, tx, actor, "adapter", "prompt.resolved", id, "", at, map[string]string{"native_evidence": p.Evidence}); err != nil {
				return err
			}
		}
	}
	return nil
}

func stalePrompts(ctx context.Context, tx *sql.Tx, actor Actor, instanceID int64, all bool, reason, at string) error {
	rows, err := tx.QueryContext(ctx, `UPDATE pending_prompts SET state='stale' WHERE instance_id=?
      AND state IN ('open','responding') AND (? OR manual_only=1) RETURNING id`, instanceID, all)
	if err != nil {
		return err
	}
	ids, err := readRows(rows, func(row scanner) (int64, error) { var id int64; err := row.Scan(&id); return id, err })
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := event(ctx, tx, actor, "adapter", "prompt.stale", id, "", at, map[string]string{"reason": reason}); err != nil {
			return err
		}
	}
	return nil
}

func promptWaiting(ctx context.Context, tx *sql.Tx, instanceID int64) (bool, error) {
	var waiting bool
	err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pending_prompts WHERE instance_id=? AND state IN ('open','responding'))",
		instanceID).Scan(&waiting)
	return waiting, err
}

func callbackStatus(ctx context.Context, tx *sql.Tx, actor Actor, instance callbackInstance, cb adapter.Callback, result *adapter.Result, at string) (string, error) {
	status := cb.Status
	if status != "" {
		if _, ok := instanceTransitions[status]; !ok {
			return "", fmt.Errorf("%w: unknown native instance status", ErrInvalid)
		}
	}
	if instance.status == "draining" && status != "offline" {
		return "draining", nil
	}
	if cb.Adapter == "codex" && cb.Event != "NativeIdle" && status == "idle" {
		status = ""
	}
	if status == "offline" {
		return status, nil
	}
	waiting, err := promptWaiting(ctx, tx, instance.id)
	if err != nil {
		return "", err
	}
	if waiting {
		return "waiting", nil
	}
	if cb.Adapter == "claude" && cb.Event == "SessionStart" {
		if cb.SessionID == "" || !cb.FullyIdle || (instance.status != "starting" && instance.status != "unknown") {
			return instance.status, nil
		}
		// StatusLine supplies usage only. An earlier lifecycle observation,
		// including one invalidated on Hub restart, rules out fresh startup.
		var alreadyObserved bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events
			WHERE workspace_id=? AND instance_id=? AND (type IN ('instance.status_changed','instance.observation_lost')
				OR (type='instance.callback' AND json_extract(data_json,'$.event') <> 'StatusLine')))`,
			actor.WorkspaceID, instance.id).Scan(&alreadyObserved)
		if err != nil || alreadyObserved {
			return instance.status, err
		}
		return "idle", nil
	}
	if !cb.Stop {
		if status == "" {
			return instance.status, nil
		}
		return status, nil
	}
	if !cb.ContinuationActive {
		var last sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT max(id) FROM messages WHERE workspace_id=? AND recipient_role_id=?
			AND state IN ('queued','notified')`, actor.WorkspaceID, actor.RoleID).Scan(&last); err != nil {
			return "", err
		}
		if last.Valid {
			written, err := tx.ExecContext(ctx, `INSERT INTO stop_continuations
                SELECT ?,?,? WHERE NOT EXISTS (SELECT 1 FROM stop_continuations WHERE instance_id=? AND batch_last_id>=?)`,
				instance.id, last.Int64, at, instance.id, last.Int64)
			if err != nil {
				return "", err
			}
			count, err := written.RowsAffected()
			if err != nil {
				return "", err
			}
			if count == 1 {
				result.Continue = true
				return "busy", nil
			}
		}
	}
	if cb.FullyIdle && cb.Adapter != "codex" {
		return "idle", nil
	}
	if instance.status == "idle" {
		return "unknown", nil
	}
	return instance.status, nil
}

func persistCallbackInstance(ctx context.Context, tx *sql.Tx, instance callbackInstance, cb adapter.Callback, status, at string) error {
	_, err := tx.ExecContext(ctx, `UPDATE instances SET status=?,cli_session_id=coalesce(cli_session_id,NULLIF(?,'')),
	 ended_at=CASE WHEN ?='offline' THEN ? ELSE ended_at END WHERE id=?`, status, cb.SessionID, status, at, instance.id)
	if err != nil {
		return err
	}
	if cb.Context != nil {
		value, err := json.Marshal(cb.Context)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE instances SET context_value=?,context_sample_at=?,context_sample_json=? WHERE id=?",
			cb.Context.Percent, at, string(value), instance.id); err != nil {
			return err
		}
	}
	if cb.Capabilities != nil {
		value, err := json.Marshal(cb.Capabilities)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE instances SET capabilities_json=? WHERE id=?", string(value), instance.id); err != nil {
			return err
		}
	}
	return nil
}
