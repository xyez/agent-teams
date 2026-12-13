package hub

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"agent-teams/internal/store"
)

type Message struct {
	ID                 int64
	SenderRoleID       sql.NullInt64
	RecipientRoleID    int64
	TaskID             sql.NullInt64
	Payload            json.RawMessage
	TaskPolicy         json.RawMessage
	State              string
	Key                string
	NotifiedGeneration sql.NullInt64
	NotifiedAt         sql.NullString
	PulledAt           sql.NullString
	ActedAt            sql.NullString
	LastError          sql.NullString
	RetryAt            sql.NullString
}

type MessageSpec struct {
	RecipientRoleID int64           `json:"recipient_role_id"`
	TaskID          int64           `json:"task_id"`
	Key             string          `json:"-"`
	Payload         json.RawMessage `json:"payload"`
}

const messageFields = `id,sender_role_id,recipient_role_id,task_id,payload_json,state,idempotency_key,
	notified_generation,notified_at,pulled_at,acted_at,last_error,retry_at,
	(SELECT policy_snapshot_json FROM tasks WHERE tasks.workspace_id=messages.workspace_id AND tasks.id=messages.task_id)`

func readMessage(row interface{ Scan(...any) error }) (Message, error) {
	var m Message
	var payload string
	var taskPolicy sql.NullString
	err := row.Scan(&m.ID, &m.SenderRoleID, &m.RecipientRoleID, &m.TaskID, &payload, &m.State, &m.Key,
		&m.NotifiedGeneration, &m.NotifiedAt, &m.PulledAt, &m.ActedAt, &m.LastError, &m.RetryAt, &taskPolicy)
	if taskPolicy.Valid && taskPolicy.String != "null" {
		m.TaskPolicy = json.RawMessage(taskPolicy.String)
	}
	m.Payload = json.RawMessage(payload)
	return m, notFound(err)
}

// Send returns the original receipt ID for an identical retry. A zero sender
// role represents an operator request that has already been authorized by the caller.
func (h *Hub) Send(ctx context.Context, actor Actor, spec MessageSpec) (int64, error) {
	if spec.Key == "" || isSubscriptionKey(spec.Key) || (actor.RoleID == 0 && actor.Generation != 0) {
		return 0, fmt.Errorf("%w: idempotency key and valid actor required", ErrInvalid)
	}
	payload, err := canonicalJSON(spec.Payload)
	if err != nil {
		return 0, err
	}
	var id int64
	err = h.store.Write(ctx, func(tx *sql.Tx) error {
		source := "operator"
		if actor.RoleID != 0 {
			source = "instance"
		}
		return sendMessage(ctx, tx, actor, spec, payload, source, &id)
	})
	if err != nil {
		return 0, err
	}
	return id, nil
}

// sendMessage keeps authorization, idempotency, queueing and auditing in one transaction.
func sendMessage(ctx context.Context, tx *sql.Tx, actor Actor, spec MessageSpec, payload, source string, id *int64) error {
	if actor.RoleID != 0 {
		if err := fence(ctx, tx, actor); err != nil {
			return err
		}
	}
	if _, err := roleGeneration(ctx, tx, actor.WorkspaceID, spec.RecipientRoleID); err != nil {
		return err
	}
	var previousPayload string
	var sender, recipient, task int64
	err := tx.QueryRowContext(ctx, `SELECT id,coalesce(sender_role_id,0),recipient_role_id,coalesce(task_id,0),payload_json
			FROM messages WHERE workspace_id=? AND idempotency_key=?`, actor.WorkspaceID, spec.Key).
		Scan(id, &sender, &recipient, &task, &previousPayload)
	if err == nil {
		if sender != actor.RoleID || recipient != spec.RecipientRoleID || task != spec.TaskID || previousPayload != payload {
			return fmt.Errorf("%w: idempotency key already used for a different request", ErrConflict)
		}
		return nil
	}
	if err != sql.ErrNoRows {
		return err
	}
	if err := tx.QueryRowContext(ctx, `INSERT INTO messages(workspace_id,sender_role_id,recipient_role_id,task_id,payload_json,state,idempotency_key)
			VALUES(?,NULLIF(?,0),?,NULLIF(?,0),?,'queued',?) RETURNING id`,
		actor.WorkspaceID, actor.RoleID, spec.RecipientRoleID, spec.TaskID, payload, spec.Key).Scan(id); err != nil {
		return err
	}
	return event(ctx, tx, actor, source, "message.queued", *id, "", currentTime(),
		map[string]int64{"recipient_role_id": spec.RecipientRoleID})
}

func (h *Hub) Message(ctx context.Context, workspaceID, id int64) (Message, error) {
	return readMessage(h.store.Reader().QueryRowContext(ctx,
		"SELECT "+messageFields+" FROM messages WHERE workspace_id=? AND id=?", workspaceID, id))
}

// Inbox lists pending messages without recording a pull. The recipient must ACK explicitly.
func (h *Hub) Inbox(ctx context.Context, workspaceID, roleID, after int64, limit int) ([]Message, error) {
	if limit < 1 {
		return nil, fmt.Errorf("%w: limit must be positive", ErrInvalid)
	}
	return inbox(ctx, h.store.Reader(), workspaceID, roleID, after, limit)
}

func (h *Hub) InstanceInbox(ctx context.Context, actor Actor, after int64, limit int) ([]Message, error) {
	messages, _, err := h.instanceInbox(ctx, actor, after, limit, false)
	return messages, err
}

func inbox(ctx context.Context, r store.Reader, workspaceID, roleID, after int64, limit int) ([]Message, error) {
	rows, err := r.QueryContext(ctx, "SELECT "+messageFields+
		" FROM messages WHERE workspace_id=? AND recipient_role_id=? AND state<>'acted' AND id>? ORDER BY id LIMIT ?",
		workspaceID, roleID, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var messages []Message
	for rows.Next() {
		m, err := readMessage(rows)
		if err != nil {
			return nil, err
		}
		messages = append(messages, m)
	}
	return messages, rows.Err()
}

// Activation records the adapter's attempted nudge. A nil RetryAt together
// with an empty Error denotes confirmation. No native work runs in this transaction.
type Activation struct {
	Attempt int        `json:"attempt"`
	Error   string     `json:"error"`
	RetryAt *time.Time `json:"retry_at"`
}

func (h *Hub) RecordActivation(ctx context.Context, actor Actor, id int64, activation Activation) error {
	if activation.Attempt < 1 || (activation.Error == "") != (activation.RetryAt == nil) {
		return fmt.Errorf("%w: positive attempt and paired error/retry time required", ErrInvalid)
	}
	var retry string
	if activation.RetryAt != nil {
		retry = timestamp(*activation.RetryAt)
	}
	return h.store.Write(ctx, func(tx *sql.Tx) error {
		m, err := recipientMessage(ctx, tx, actor, id)
		if err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO message_activations(message_id,generation,attempt,last_error,retry_at)
			VALUES(?,?,?,NULLIF(?,''),NULLIF(?,'')) ON CONFLICT DO NOTHING`,
			id, actor.Generation, activation.Attempt, activation.Error, retry)
		if err != nil {
			return err
		}
		count, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if count == 0 {
			var priorError, priorRetry string
			if err := tx.QueryRowContext(ctx, `SELECT coalesce(last_error,''),coalesce(retry_at,'') FROM message_activations
				WHERE message_id=? AND generation=? AND attempt=?`, id, actor.Generation, activation.Attempt).
				Scan(&priorError, &priorRetry); err != nil {
				return err
			}
			if priorError != activation.Error || priorRetry != retry {
				return fmt.Errorf("%w: activation attempt already recorded", ErrConflict)
			}
			return nil
		}
		at := currentTime()
		kind := "message.activation_confirmed"
		switch {
		case activation.Error != "":
			kind = "message.activation_failed"
			_, err = tx.ExecContext(ctx, `UPDATE messages SET last_error=?,retry_at=?
				WHERE id=? AND (state='queued' OR (state='notified' AND coalesce(notified_generation,0)<>?)) AND NOT EXISTS(
				  SELECT 1 FROM message_activations WHERE message_id=? AND generation=? AND attempt>?)`,
				activation.Error, retry, id, actor.Generation, id, actor.Generation, activation.Attempt)
		case m.State == "queued" || m.State == "notified":
			if m.State == "queued" {
				kind = "message.notified"
			}
			_, err = tx.ExecContext(ctx, `UPDATE messages SET state='notified',notified_generation=?,notified_at=?,
				last_error=NULL,retry_at=NULL WHERE id=?`, actor.Generation, at, id)
		}
		if err != nil {
			return err
		}
		return event(ctx, tx, actor, "adapter", kind, id, "", at,
			map[string]any{"attempt": activation.Attempt, "error": activation.Error, "retry_at": retry})
	})
}

func recipientMessage(ctx context.Context, tx *sql.Tx, actor Actor, id int64) (Message, error) {
	if err := fence(ctx, tx, actor); err != nil {
		return Message{}, err
	}
	return readMessage(tx.QueryRowContext(ctx, "SELECT "+messageFields+
		" FROM messages WHERE workspace_id=? AND recipient_role_id=? AND id=?", actor.WorkspaceID, actor.RoleID, id))
}

func (h *Hub) Acknowledge(ctx context.Context, actor Actor, id int64) error {
	return h.AcknowledgeMany(ctx, actor, []int64{id})
}

func (h *Hub) AcknowledgeMany(ctx context.Context, actor Actor, ids []int64) error {
	if len(ids) == 0 || len(ids) > 100 {
		return fmt.Errorf("%w: supply 1 to 100 message IDs", ErrInvalid)
	}
	return h.store.Write(ctx, func(tx *sql.Tx) error {
		for _, id := range ids {
			m, err := recipientMessage(ctx, tx, actor, id)
			if err != nil {
				return err
			}
			if m.State == "pulled" || m.State == "acted" {
				continue
			}
			at := currentTime()
			if _, err := tx.ExecContext(ctx, "UPDATE messages SET state='pulled',pulled_at=?,last_error=NULL,retry_at=NULL WHERE id=?", at, id); err != nil {
				return err
			}
			if err := event(ctx, tx, actor, "instance", "message.pulled", id, "", at, nil); err != nil {
				return err
			}
		}
		return nil
	})
}

func (h *Hub) Act(ctx context.Context, actor Actor, id int64) error {
	return h.ActMany(ctx, actor, []int64{id})
}

// ActMany settles pulled inbox notices, never an active ordinary task dispatch.
func (h *Hub) ActMany(ctx context.Context, actor Actor, ids []int64) error {
	if len(ids) == 0 || len(ids) > 100 {
		return fmt.Errorf("%w: supply 1 to 100 message IDs", ErrInvalid)
	}
	return h.store.Write(ctx, func(tx *sql.Tx) error {
		for _, id := range ids {
			if id < 1 {
				return fmt.Errorf("%w: message IDs must be positive", ErrInvalid)
			}
			message, err := recipientMessage(ctx, tx, actor, id)
			if err != nil {
				return err
			}
			if message.State == "acted" {
				continue
			}
			if message.State != "pulled" {
				return fmt.Errorf("%w: message must be pulled before acting", ErrConflict)
			}
			if message.TaskID.Valid && !subscriptionNotice(message, actor.RoleID) {
				var state string
				if err := tx.QueryRowContext(ctx, "SELECT state FROM tasks WHERE workspace_id=? AND id=?", actor.WorkspaceID, message.TaskID.Int64).Scan(&state); err != nil {
					return notFound(err)
				}
				if state != "closed" && state != "cancelled" {
					return fmt.Errorf("%w: active task messages require a task action", ErrConflict)
				}
			}
			if err := writeMessageActed(ctx, tx, actor, id); err != nil {
				return err
			}
		}
		return nil
	})
}

func subscriptionNotice(message Message, recipient int64) bool {
	if !isSubscriptionKey(message.Key) {
		return false
	}
	var payload struct {
		EventSeq int64  `json:"event_seq"`
		Type     string `json:"type"`
	}
	return json.Unmarshal(message.Payload, &payload) == nil && payload.EventSeq > 0 && payload.Type != "" && message.Key == fmt.Sprintf("%s%d:%d", subscriptionKeyPrefix, payload.EventSeq, recipient)
}

func actMessage(ctx context.Context, tx *sql.Tx, actor Actor, id, taskID int64) error {
	m, err := recipientMessage(ctx, tx, actor, id)
	if err != nil {
		return err
	}
	if taskID != 0 && (!m.TaskID.Valid || m.TaskID.Int64 != taskID) {
		return fmt.Errorf("%w: message is not linked to this task", ErrConflict)
	}
	if m.State == "acted" {
		return nil
	}
	if m.State != "pulled" {
		return fmt.Errorf("%w: message must be pulled before acting", ErrConflict)
	}
	return writeMessageActed(ctx, tx, actor, id)
}

func writeMessageActed(ctx context.Context, tx *sql.Tx, actor Actor, id int64) error {
	at := currentTime()
	if _, err := tx.ExecContext(ctx, "UPDATE messages SET state='acted',acted_at=? WHERE id=?", at, id); err != nil {
		return err
	}
	return event(ctx, tx, actor, "instance", "message.acted", id, "", at, nil)
}
