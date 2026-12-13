package hub

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"agent-teams/internal/store"
)

type PromptSpec struct {
	NativeScope string          `json:"native_scope"`
	NativeID    string          `json:"native_id"`
	Kind        string          `json:"kind"`
	Display     json.RawMessage `json:"display"`
	ExpiresAt   *time.Time      `json:"expires_at"`
	ManualOnly  bool            `json:"manual_only"`
}

type Prompt struct {
	NativeScope string          `json:"native_scope"`
	NativeID    string          `json:"native_id"`
	ID          int64           `json:"id"`
	Generation  int64           `json:"generation"`
	Kind        string          `json:"kind"`
	State       string          `json:"state"`
	Display     json.RawMessage `json:"display"`
	Answer      json.RawMessage `json:"answer,omitempty"`
	Origin      *string         `json:"answer_origin,omitempty"`
	ExpiresAt   *string         `json:"expires_at,omitempty"`
	ManualOnly  bool            `json:"manual_only"`
}

const promptFields = "id,generation,kind,state,display_json,answer_json,answer_origin,expires_at,manual_only,native_scope,native_id"

func promptRow(row scanner) (Prompt, error) { return promptRowWithTail(row) }

func promptRowWithTail(row scanner, tail ...any) (Prompt, error) {
	var p Prompt
	var display string
	var answer *string
	err := row.Scan(append([]any{&p.ID, &p.Generation, &p.Kind, &p.State, &display, &answer, &p.Origin, &p.ExpiresAt, &p.ManualOnly, &p.NativeScope, &p.NativeID}, tail...)...)
	p.Display = json.RawMessage(display)
	if answer != nil {
		p.Answer = json.RawMessage(*answer)
	}
	return p, notFound(err)
}

func (h *Hub) OpenPrompt(ctx context.Context, actor Actor, spec PromptSpec) (int64, error) {
	var id int64
	err := h.store.Write(ctx, func(tx *sql.Tx) error {
		if err := fence(ctx, tx, actor); err != nil {
			return err
		}
		var err error
		id, err = openPrompt(ctx, tx, actor, spec)
		return err
	})
	return id, err
}

// openPrompt is also used by the callback transaction after its generation fence.
func openPrompt(ctx context.Context, tx *sql.Tx, actor Actor, spec PromptSpec) (int64, error) {
	if spec.NativeScope == "" || spec.NativeID == "" || spec.Kind == "" {
		return 0, fmt.Errorf("%w: prompt native scope, request ID and kind required", ErrInvalid)
	}
	display, err := canonicalJSON(spec.Display)
	if err != nil {
		return 0, err
	}
	var expiration string
	if spec.ExpiresAt != nil {
		expiration = timestamp(*spec.ExpiresAt)
	}
	var id int64
	var previousKind, previousDisplay, previousExpiry string
	var previousManualOnly bool
	err = tx.QueryRowContext(ctx, `SELECT id,kind,display_json,coalesce(expires_at,''),manual_only FROM pending_prompts
     WHERE workspace_id=? AND role_id=? AND generation=? AND native_scope=? AND native_id=?`,
		actor.WorkspaceID, actor.RoleID, actor.Generation, spec.NativeScope, spec.NativeID).
		Scan(&id, &previousKind, &previousDisplay, &previousExpiry, &previousManualOnly)
	if err == nil {
		if previousKind != spec.Kind || previousDisplay != display || previousExpiry != expiration || previousManualOnly != spec.ManualOnly {
			return 0, fmt.Errorf("%w: different payload for prompt correlation", ErrConflict)
		}
		return id, nil
	}
	if err != sql.ErrNoRows {
		return 0, err
	}
	at := currentTime()
	if err := tx.QueryRowContext(ctx, `INSERT INTO pending_prompts(workspace_id,instance_id,role_id,generation,native_scope,native_id,
     kind,state,display_json,requested_at,expires_at,manual_only) SELECT workspace_id,id,role_id,generation,?,?,?,
     'open',?,?,NULLIF(?,''),? FROM instances WHERE workspace_id=? AND role_id=? AND generation=? RETURNING id`,
		spec.NativeScope, spec.NativeID, spec.Kind, display, at, expiration, spec.ManualOnly, actor.WorkspaceID, actor.RoleID, actor.Generation).
		Scan(&id); err != nil {
		return 0, err
	}
	if err := event(ctx, tx, actor, "adapter", "prompt.opened", id, "", at, map[string]any{"kind": spec.Kind, "manual_only": spec.ManualOnly}); err != nil {
		return 0, err
	}
	return id, nil
}

func (h *Hub) PromptList(ctx context.Context, actor Actor, after int64, limit int) ([]Prompt, error) {
	if limit < 1 {
		return nil, fmt.Errorf("%w: limit must be positive", ErrInvalid)
	}
	var prompts []Prompt
	err := h.store.View(ctx, func(tx store.Reader) error {
		if err := fence(ctx, tx, actor); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, "SELECT "+promptFields+` FROM pending_prompts
		 WHERE workspace_id=? AND role_id=? AND generation=? AND state IN ('open','responding') AND id>? ORDER BY id LIMIT ?`,
			actor.WorkspaceID, actor.RoleID, actor.Generation, after, limit)
		if err != nil {
			return err
		}
		prompts, err = readRows(rows, promptRow)
		return err
	})
	return prompts, err
}

func (h *Hub) AnswerPrompt(ctx context.Context, actor Actor, id int64, answer json.RawMessage, origin string) (Prompt, error) {
	if len(answer) == 0 || origin == "" {
		return Prompt{}, fmt.Errorf("%w: answer and origin required", ErrInvalid)
	}
	value, err := canonicalJSON(answer)
	if err != nil {
		return Prompt{}, err
	}
	var result Prompt
	err = h.store.Write(ctx, func(tx *sql.Tx) error {
		p, err := scopedPrompt(ctx, tx, actor, id)
		if err != nil {
			return err
		}
		return answerPrompt(ctx, tx, actor, p, value, origin, &result)
	})
	return result, err
}

// answerPrompt is shared by terminal and mapped external actions.
func answerPrompt(ctx context.Context, tx *sql.Tx, actor Actor, p Prompt, value, origin string, result *Prompt) error {
	if p.ManualOnly {
		return fmt.Errorf("%w: answer this prompt in the native terminal", ErrConflict)
	}
	at := currentTime()
	if p.State == "responding" || p.State == "resolved" {
		if string(p.Answer) == value && p.Origin != nil && *p.Origin == origin {
			*result = p
			return nil
		}
		return fmt.Errorf("%w: prompt already has an answer", ErrConflict)
	}
	if p.State != "open" {
		return fmt.Errorf("%w: prompt is no longer open", ErrConflict)
	}
	if p.ExpiresAt != nil {
		expires, err := time.Parse(time.RFC3339Nano, *p.ExpiresAt)
		if err != nil {
			return err
		}
		if !time.Now().Before(expires) {
			return fmt.Errorf("%w: prompt expired", ErrConflict)
		}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE pending_prompts SET state='responding',answer_json=?,answer_origin=? WHERE id=? AND state='open'", value, origin, p.ID); err != nil {
		return err
	}
	*result = p
	result.State, result.Answer, result.Origin = "responding", json.RawMessage(value), &origin
	return event(ctx, tx, actor, "operator", "prompt.responding", p.ID, "", at, map[string]string{"origin": origin})
}

func scopedPrompt(ctx context.Context, tx *sql.Tx, actor Actor, id int64) (Prompt, error) {
	if err := fence(ctx, tx, actor); err != nil {
		return Prompt{}, err
	}
	return promptRow(tx.QueryRowContext(ctx, "SELECT "+promptFields+" FROM pending_prompts WHERE workspace_id=? AND role_id=? AND generation=? AND id=?",
		actor.WorkspaceID, actor.RoleID, actor.Generation, id))
}
