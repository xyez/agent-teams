package hub

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
)

type subscriptions struct {
	Events []string `json:"events"`
}

func routeSubscriptions(ctx context.Context, tx *sql.Tx, actor Actor, seq int64, kind string, entityID int64, happenedAt string, data json.RawMessage) error {
	rows, err := tx.QueryContext(ctx, `SELECT id, subscriptions_json FROM roles
		WHERE workspace_id=? AND deleted_at IS NULL AND subscriptions_json<>'{}' ORDER BY id`, actor.WorkspaceID)
	if err != nil {
		return err
	}
	var recipients []int64
	for rows.Next() {
		var id int64
		var raw string
		if err := rows.Scan(&id, &raw); err != nil {
			rows.Close()
			return err
		}
		var config subscriptions
		// Preexisting role configuration is free-form JSON. Only the event list is used.
		if json.Unmarshal([]byte(raw), &config) == nil && slices.Contains(config.Events, kind) {
			recipients = append(recipients, id)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil || len(recipients) == 0 {
		return err
	}

	payload, err := json.Marshal(struct {
		EventSeq   int64           `json:"event_seq"`
		Type       string          `json:"type"`
		EntityID   int64           `json:"entity_id"`
		HappenedAt string          `json:"happened_at"`
		Data       json.RawMessage `json:"data"`
	}{seq, kind, entityID, happenedAt, data})
	if err != nil {
		return err
	}
	for _, recipient := range recipients {
		key := fmt.Sprintf("%s%d:%d", subscriptionKeyPrefix, seq, recipient)
		result, err := tx.ExecContext(ctx, `INSERT INTO messages
			(workspace_id,sender_role_id,recipient_role_id,task_id,payload_json,state,idempotency_key)
			VALUES(?,NULLIF(?,0),?,CASE WHEN ? LIKE 'task.%' THEN NULLIF(?,0) END,?,'queued',?)
			ON CONFLICT(workspace_id,idempotency_key) DO NOTHING`,
			actor.WorkspaceID, actor.RoleID, recipient, kind, entityID, string(payload), key)
		if err != nil {
			return err
		}
		inserted, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if inserted == 0 {
			continue
		}
		id, err := result.LastInsertId()
		if err != nil {
			return err
		}
		if err := event(ctx, tx, actor, "subscription", "message.queued", id, "", happenedAt,
			map[string]int64{"recipient_role_id": recipient}); err != nil {
			return err
		}
	}
	return nil
}

// PublishEvent records an explicit decision, release, incident, or user message
// from an authorized operator; message senders are not inferred to be human.
// The caller supplies a stable key to retry publication without duplicate inbox entries.
func (h *Hub) PublishEvent(ctx context.Context, workspaceID int64, kind, key string, data json.RawMessage) error {
	if !slices.Contains([]string{"decision", "release", "incident", "user.message"}, kind) || key == "" {
		return fmt.Errorf("%w: event kind and idempotency key required", ErrInvalid)
	}
	payload, err := canonicalJSON(data)
	if err != nil {
		return err
	}
	return h.store.Write(ctx, func(tx *sql.Tx) error {
		if err := requireWorkspace(ctx, tx, workspaceID); err != nil {
			return err
		}
		var priorKind, priorPayload string
		eventKey := "publication:" + key
		err := tx.QueryRowContext(ctx, "SELECT type,data_json FROM events WHERE workspace_id=? AND dedupe_key=?",
			workspaceID, eventKey).Scan(&priorKind, &priorPayload)
		switch err {
		case nil:
			if priorKind != kind || priorPayload != payload {
				return fmt.Errorf("%w: publication key already used", ErrConflict)
			}
			return nil
		case sql.ErrNoRows:
			return event(ctx, tx, Actor{WorkspaceID: workspaceID}, "operator", kind, 0, eventKey, currentTime(), json.RawMessage(payload))
		default:
			return err
		}
	})
}

const subscriptionKeyPrefix = "subscription:"

func isSubscriptionKey(key string) bool { return strings.HasPrefix(key, subscriptionKeyPrefix) }

func (a api) publishEvent(w http.ResponseWriter, r *http.Request) {
	if err := routeIDs(r, "workspace"); err != nil {
		reply(w, http.StatusOK, nil, err)
		return
	}
	var req struct {
		Type string          `json:"type"`
		Key  string          `json:"key"`
		Data json.RawMessage `json:"data"`
	}
	err := decode(w, r, &req)
	if err == nil {
		err = a.h.PublishEvent(r.Context(), workspaceID(r), req.Type, req.Key, req.Data)
	}
	reply(w, http.StatusOK, map[string]bool{"ok": true}, err)
}
