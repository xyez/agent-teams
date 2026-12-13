package hub

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"agent-teams/internal/adapter"
)

type FeishuGroup struct {
	ChatID string
	Seq    int64
}

type FeishuTopic struct {
	RootID, ThreadID string
}

type FeishuCard struct {
	MessageID, Fingerprint string
}

func (h *Hub) Changed() <-chan struct{} { return h.store.Changed() }

func (h *Hub) FeishuGroup(ctx context.Context, workspace int64) (FeishuGroup, error) {
	var group FeishuGroup
	err := h.store.Reader().QueryRowContext(ctx,
		"SELECT chat_id,last_seq FROM feishu_bindings WHERE workspace_id=?", workspace).Scan(&group.ChatID, &group.Seq)
	return group, notFound(err)
}

func (h *Hub) BindFeishuGroup(ctx context.Context, workspace int64, chat string) error {
	if chat == "" {
		return fmt.Errorf("%w: Feishu chat required", ErrInvalid)
	}
	return h.store.Write(ctx, func(tx *sql.Tx) error { return bindFeishuGroup(ctx, tx, workspace, chat) })
}

func bindFeishuGroup(ctx context.Context, tx *sql.Tx, workspace int64, chat string) error {
	if err := requireWorkspace(ctx, tx, workspace); err != nil {
		return err
	}
	var boundWorkspace int64
	var boundChat string
	err := tx.QueryRowContext(ctx, "SELECT workspace_id,chat_id FROM feishu_bindings WHERE workspace_id=? OR chat_id=?", workspace, chat).
		Scan(&boundWorkspace, &boundChat)
	switch {
	case err == nil && boundWorkspace == workspace && boundChat == chat:
		return nil
	case err == nil:
		return fmt.Errorf("%w: Feishu chat or workspace already bound", ErrConflict)
	case err != sql.ErrNoRows:
		return err
	default:
		_, err := tx.ExecContext(ctx, "INSERT INTO feishu_bindings(workspace_id,chat_id) VALUES(?,?)", workspace, chat)
		return err
	}
}

func (h *Hub) FeishuTopics(ctx context.Context, workspace int64) (map[int64]FeishuTopic, error) {
	rows, err := h.store.Reader().QueryContext(ctx, "SELECT role_id,root_message_id,topic_id FROM feishu_role_topics WHERE workspace_id=?", workspace)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[int64]FeishuTopic)
	for rows.Next() {
		var role int64
		var topic FeishuTopic
		if err := rows.Scan(&role, &topic.RootID, &topic.ThreadID); err != nil {
			return nil, err
		}
		out[role] = topic
	}
	return out, rows.Err()
}

func (h *Hub) BindFeishuTopic(ctx context.Context, workspace, role int64, root, thread string) error {
	if root == "" || thread == "" {
		return fmt.Errorf("%w: Feishu root and thread required", ErrInvalid)
	}
	return h.store.WriteProjection(ctx, func(tx *sql.Tx) error {
		if _, err := roleGeneration(ctx, tx, workspace, role); err != nil {
			return err
		}
		var boundRole int64
		var old FeishuTopic
		err := tx.QueryRowContext(ctx, "SELECT role_id,root_message_id,topic_id FROM feishu_role_topics "+
			"WHERE workspace_id=? AND (role_id=? OR root_message_id=? OR topic_id=?)", workspace, role, root, thread).
			Scan(&boundRole, &old.RootID, &old.ThreadID)
		switch {
		case err == nil && boundRole == role && old.ThreadID == thread && old.RootID == root:
			return nil
		case err == nil && boundRole == role && old.ThreadID == thread && old.RootID == "":
			_, err := tx.ExecContext(ctx, "UPDATE feishu_role_topics SET root_message_id=? WHERE workspace_id=? AND role_id=?", root, workspace, role)
			return err
		case err == nil:
			return fmt.Errorf("%w: Feishu role, root or thread already bound", ErrConflict)
		case err != sql.ErrNoRows:
			return err
		default:
			_, err := tx.ExecContext(ctx, "INSERT INTO feishu_role_topics(workspace_id,role_id,root_message_id,topic_id) VALUES(?,?,?,?)", workspace, role, root, thread)
			return err
		}
	})
}

func (h *Hub) FeishuCards(ctx context.Context, workspace int64) (map[string]FeishuCard, error) {
	return h.feishuCards(ctx, workspace, false)
}

// FeishuProjectionCards omits prompt cards already rendered in a terminal state.
func (h *Hub) FeishuProjectionCards(ctx context.Context, workspace int64) (map[string]FeishuCard, error) {
	return h.feishuCards(ctx, workspace, true)
}

func (h *Hub) feishuCards(ctx context.Context, workspace int64, projection bool) (map[string]FeishuCard, error) {
	rows, err := h.store.Reader().QueryContext(ctx, "SELECT 'overview',overview_message_id,overview_fingerprint FROM feishu_bindings "+
		"WHERE workspace_id=? AND overview_message_id IS NOT NULL "+
		"UNION ALL SELECT 'role:' || role_id,card_message_id,card_fingerprint FROM feishu_role_topics "+
		"WHERE workspace_id=? AND card_message_id IS NOT NULL "+
		"UNION ALL SELECT 'prompt:' || prompt_id,message_id,fingerprint FROM feishu_prompt_cards WHERE workspace_id=? "+
		"AND (NOT ? OR fingerprint NOT LIKE 'terminal:%')", workspace, workspace, workspace, projection)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]FeishuCard)
	for rows.Next() {
		var key string
		var card FeishuCard
		if err := rows.Scan(&key, &card.MessageID, &card.Fingerprint); err != nil {
			return nil, err
		}
		out[key] = card
	}
	return out, rows.Err()
}

func (h *Hub) SaveFeishuCard(ctx context.Context, workspace int64, key, message, fingerprint string) error {
	kind, suffix, _ := strings.Cut(key, ":")
	id, parseErr := strconv.ParseInt(suffix, 10, 64)
	if message == "" || (key != "overview" && (parseErr != nil || id < 1 || key != kind+":"+strconv.FormatInt(id, 10))) {
		return fmt.Errorf("%w: invalid Feishu card binding", ErrInvalid)
	}
	return h.store.WriteProjection(ctx, func(tx *sql.Tx) error {
		switch kind {
		case "overview":
			return changedRow(tx.ExecContext(ctx, "UPDATE feishu_bindings SET overview_message_id=?,overview_fingerprint=? WHERE workspace_id=?", message, fingerprint, workspace))
		case "role":
			return changedRow(tx.ExecContext(ctx, "UPDATE feishu_role_topics SET card_message_id=?,card_fingerprint=? WHERE workspace_id=? AND role_id=?", message, fingerprint, workspace, id))
		case "prompt":
			return changedRow(tx.ExecContext(ctx, "INSERT INTO feishu_prompt_cards(workspace_id,prompt_id,message_id,fingerprint) "+
				"SELECT workspace_id,id,?,? FROM pending_prompts WHERE workspace_id=? AND id=? "+
				"ON CONFLICT(workspace_id,prompt_id) DO UPDATE SET message_id=excluded.message_id,fingerprint=excluded.fingerprint",
				message, fingerprint, workspace, id))
		default:
			return fmt.Errorf("%w: unknown Feishu card purpose", ErrInvalid)
		}
	})
}

func (h *Hub) SetFeishuSeq(ctx context.Context, workspace, seq int64) error {
	return h.store.WriteProjection(ctx, func(tx *sql.Tx) error {
		return changedRow(tx.ExecContext(ctx, "UPDATE feishu_bindings SET last_seq=max(last_seq,?) WHERE workspace_id=?", seq, workspace))
	})
}

func (h *Hub) FeishuPromptState(ctx context.Context, workspace, prompt int64) (string, error) {
	var state string
	err := h.store.Reader().QueryRowContext(ctx, "SELECT CASE WHEN p.state IN ('open','responding') "+
		"AND (r.current_generation<>p.generation OR r.deleted_at IS NOT NULL) THEN 'stale' ELSE p.state END "+
		"FROM pending_prompts p JOIN roles r ON r.id=p.role_id WHERE p.workspace_id=? AND p.id=?", workspace, prompt).Scan(&state)
	return state, notFound(err)
}

func (h *Hub) FeishuMessage(ctx context.Context, chat, root, thread, eventID, messageID, sender, body string) (int64, error) {
	if chat == "" || eventID == "" || strings.TrimSpace(body) == "" {
		return 0, fmt.Errorf("%w: Feishu chat, event and message required", ErrInvalid)
	}
	request, _ := json.Marshal([]string{"message", chat, root, thread, messageID, sender, body})
	var message int64
	err := h.store.Write(ctx, func(tx *sql.Tx) error {
		receipt, err := feishuReceipt(ctx, tx, eventID, request)
		if err != nil || receipt.Valid {
			message = receipt.Int64
			return err
		}
		var workspace int64
		var main sql.NullString
		if err := tx.QueryRowContext(ctx, "SELECT b.workspace_id,b.overview_message_id FROM feishu_bindings b "+
			"JOIN workspaces w ON w.id=b.workspace_id WHERE b.chat_id=? AND w.deleted_at IS NULL", chat).Scan(&workspace, &main); err != nil {
			return notFound(err)
		}
		role, text, err := feishuRecipient(ctx, tx, workspace, main.String, root, thread, body)
		if err != nil {
			return err
		}
		payload, _ := json.Marshal(map[string]string{"body": text, "sender": sender, "source": "feishu"})
		key := "feishu:event:" + eventID
		if messageID != "" {
			// Feishu can redeliver one message under a different event ID.
			key = "feishu:message:" + chat + ":" + messageID
		}
		spec := MessageSpec{RecipientRoleID: role, Key: key}
		if err := sendMessage(ctx, tx, Actor{WorkspaceID: workspace}, spec, string(payload), "feishu", &message); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO feishu_receipts(event_id,request_json,message_id) VALUES(?,?,?)", eventID, string(request), message)
		return err
	})
	if err != nil {
		return 0, err
	}
	return message, nil
}

func feishuRecipient(ctx context.Context, tx *sql.Tx, workspace int64, main, root, thread, body string) (int64, string, error) {
	var role int64
	if root != "" || thread != "" {
		err := tx.QueryRowContext(ctx, "SELECT role_id FROM feishu_role_topics WHERE workspace_id=? "+
			"AND (?='' OR root_message_id=?) AND (?='' OR topic_id=?)", workspace, root, root, thread, thread).Scan(&role)
		if err == nil {
			return role, body, nil
		}
		if err != sql.ErrNoRows {
			return 0, "", err
		}
		if main == "" || root != main {
			return 0, "", ErrNotFound
		}
	}
	name, text, found := strings.Cut(strings.TrimSpace(body), " ")
	if !found || !strings.HasPrefix(name, "@") || strings.TrimSpace(text) == "" {
		return 0, "", ErrNotFound
	}
	name = strings.TrimSuffix(strings.TrimPrefix(name, "@"), ":")
	err := tx.QueryRowContext(ctx, "SELECT id FROM roles WHERE workspace_id=? AND name=? AND deleted_at IS NULL", workspace, name).Scan(&role)
	return role, strings.TrimSpace(text), notFound(err)
}

func feishuReceipt(ctx context.Context, tx *sql.Tx, id string, request []byte) (sql.NullInt64, error) {
	var original string
	var entity sql.NullInt64
	err := tx.QueryRowContext(ctx, "SELECT request_json,coalesce(message_id,prompt_id) FROM feishu_receipts WHERE event_id=?", id).Scan(&original, &entity)
	if err == sql.ErrNoRows {
		return sql.NullInt64{}, nil
	}
	if err != nil {
		return sql.NullInt64{}, err
	}
	if original != string(request) {
		return sql.NullInt64{}, fmt.Errorf("%w: Feishu event ID already used for another request", ErrConflict)
	}
	return entity, nil
}

func (h *Hub) FeishuAnswer(ctx context.Context, chat, message, eventID, sender string, prompt, generation int64, answer json.RawMessage) (Prompt, error) {
	if chat == "" || message == "" || eventID == "" || prompt < 1 || generation < 1 || len(answer) == 0 {
		return Prompt{}, fmt.Errorf("%w: Feishu card, generation, event and answer required", ErrInvalid)
	}
	value, err := canonicalJSON(answer)
	if err != nil {
		return Prompt{}, err
	}
	request, _ := json.Marshal([]any{"action", chat, message, sender, prompt, generation, value})
	var result Prompt
	err = h.store.Write(ctx, func(tx *sql.Tx) error {
		receipt, err := feishuReceipt(ctx, tx, eventID, request)
		if err != nil {
			return err
		}
		if receipt.Valid {
			result, err = promptRow(tx.QueryRowContext(ctx, "SELECT "+promptFields+" FROM pending_prompts WHERE id=?", receipt.Int64))
			return err
		}
		var actor Actor
		var vendor, caps string
		err = tx.QueryRowContext(ctx, "SELECT p.workspace_id,p.role_id,i.adapter,i.capabilities_json FROM pending_prompts p "+
			"JOIN feishu_prompt_cards c ON c.workspace_id=p.workspace_id AND c.prompt_id=p.id "+
			"JOIN feishu_bindings b ON b.workspace_id=p.workspace_id JOIN instances i ON i.id=p.instance_id "+
			"WHERE p.id=? AND c.message_id=? AND b.chat_id=?", prompt, message, chat).
			Scan(&actor.WorkspaceID, &actor.RoleID, &vendor, &caps)
		if err != nil {
			return notFound(err)
		}
		actor.Generation = generation
		p, err := scopedPrompt(ctx, tx, actor, prompt)
		if err != nil {
			return err
		}
		questions, answerable := feishuAnswerQuestions(p, vendor, json.RawMessage(caps))
		if !answerable {
			return fmt.Errorf("%w: answer this prompt in the native terminal", ErrConflict)
		}
		if err := validateFeishuAnswer(p.Kind, questions, []byte(value)); err != nil {
			return err
		}
		if err := answerPrompt(ctx, tx, actor, p, value, "feishu:"+eventID, &result); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO feishu_receipts(event_id,request_json,prompt_id) VALUES(?,?,?)", eventID, string(request), prompt)
		return err
	})
	return result, err
}

func canAnswerInFeishu(p Prompt, vendor string, caps json.RawMessage) bool {
	_, answerable := feishuAnswerQuestions(p, vendor, caps)
	return answerable
}

func feishuAnswerQuestions(p Prompt, vendor string, caps json.RawMessage) (map[string]struct{}, bool) {
	if p.ManualOnly || vendor != "codex" {
		return nil, false
	}
	var questions map[string]struct{}
	switch p.Kind {
	case "command", "file":
	case "input":
		questions = nativeQuestionIDs(p.Display)
		if len(questions) == 0 {
			return nil, false
		}
	default:
		return nil, false
	}
	var entries []adapter.Capability
	if json.Unmarshal(caps, &entries) != nil {
		return nil, false
	}
	for _, capability := range entries {
		if capability.Name == "prompt_response" && capability.Status == "supported" {
			return questions, true
		}
	}
	return nil, false
}

func nativeQuestionIDs(display json.RawMessage) map[string]struct{} {
	var params struct {
		Questions []struct{ ID string }
	}
	if json.Unmarshal(display, &params) != nil {
		return nil
	}
	ids := make(map[string]struct{}, len(params.Questions))
	for _, q := range params.Questions {
		if q.ID == "" {
			return nil
		}
		ids[q.ID] = struct{}{}
	}
	return ids
}

func validateFeishuAnswer(kind string, ids map[string]struct{}, answer []byte) error {
	var decoded struct {
		Decision string
		Answers  map[string][]string
	}
	decoder := json.NewDecoder(bytes.NewReader(answer))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&decoded); err != nil {
		return fmt.Errorf("%w: invalid Feishu answer", ErrInvalid)
	}
	if kind != "input" {
		switch decoded.Decision {
		case "accept", "decline", "cancel":
			if len(decoded.Answers) == 0 {
				return nil
			}
		}
		return fmt.Errorf("%w: native approval requires one decision", ErrInvalid)
	}
	if decoded.Decision != "" || len(ids) != len(decoded.Answers) {
		return fmt.Errorf("%w: supply each native question's answer", ErrInvalid)
	}
	for id := range ids {
		answers := decoded.Answers[id]
		if len(answers) == 0 {
			return fmt.Errorf("%w: native question requires an answer", ErrInvalid)
		}
		for _, value := range answers {
			if strings.TrimSpace(value) == "" {
				return fmt.Errorf("%w: native answers cannot be blank", ErrInvalid)
			}
		}
	}
	return nil
}
