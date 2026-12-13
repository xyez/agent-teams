package hub

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"agent-teams/internal/policy"
	"agent-teams/internal/store"
)

type discussionCreateSpec struct {
	Topic        string   `json:"topic"`
	Participants []int64  `json:"participants"`
	MaxRounds    *int     `json:"max_rounds,omitempty"`
	ContextRefs  []string `json:"context_refs,omitempty"`
	Prompt       string   `json:"prompt,omitempty"`
}
type discussionParticipant struct {
	RoleID       int64 `json:"role_id"`
	RoundsPosted int   `json:"rounds_posted"`
}
type discussion struct {
	ID           int64                   `json:"id"`
	HostRoleID   int64                   `json:"host_role_id"`
	Topic        string                  `json:"topic"`
	State        string                  `json:"state"`
	MaxRounds    int                     `json:"max_rounds"`
	ContextRefs  []string                `json:"context_refs,omitempty"`
	Resolution   string                  `json:"resolution,omitempty"`
	ArtifactRef  string                  `json:"artifact_ref,omitempty"`
	CreatedAt    string                  `json:"created_at"`
	ClosedAt     string                  `json:"closed_at,omitempty"`
	Participants []discussionParticipant `json:"participants"`
}
type discussionPost struct {
	ID        int64  `json:"id"`
	RoleID    int64  `json:"role_id"`
	Round     int    `json:"round"`
	Body      string `json:"body"`
	CreatedAt string `json:"created_at"`
}

func readDiscussion(ctx context.Context, r store.Reader, workspace, id int64) (discussion, error) {
	var d discussion
	var refs string
	err := r.QueryRowContext(ctx, `SELECT id,host_role_id,topic,state,max_rounds,context_refs_json,resolution,artifact_ref,created_at,closed_at FROM discussions WHERE workspace_id=? AND id=?`, workspace, id).Scan(&d.ID, &d.HostRoleID, &d.Topic, &d.State, &d.MaxRounds, &refs, &d.Resolution, &d.ArtifactRef, &d.CreatedAt, &d.ClosedAt)
	if err != nil {
		return d, notFound(err)
	}
	if err = json.Unmarshal([]byte(refs), &d.ContextRefs); err != nil {
		return d, err
	}
	rows, err := r.QueryContext(ctx, `SELECT p.role_id,(SELECT count(*) FROM discussion_posts n WHERE n.discussion_id=p.discussion_id AND n.role_id=p.role_id AND n.round>0)
 FROM discussion_participants p WHERE p.discussion_id=? ORDER BY p.role_id`, id)
	if err != nil {
		return d, err
	}
	defer rows.Close()
	for rows.Next() {
		var p discussionParticipant
		if err := rows.Scan(&p.RoleID, &p.RoundsPosted); err != nil {
			return d, err
		}
		d.Participants = append(d.Participants, p)
	}
	return d, rows.Err()
}
func (d discussion) member(role int64) bool {
	if role == d.HostRoleID {
		return true
	}
	for _, p := range d.Participants {
		if p.RoleID == role {
			return true
		}
	}
	return false
}
func discussionNotice(ctx context.Context, tx *sql.Tx, actor Actor, id, recipient int64, kind, key, body string, post int64) error {
	// Membership and budgets remain historical; only delivery skips soft-deleted recipients.
	if kind != "discussion.created" {
		var live bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM roles WHERE workspace_id=? AND id=? AND deleted_at IS NULL)", actor.WorkspaceID, recipient).Scan(&live); err != nil {
			return err
		}
		if !live {
			return nil
		}
	}
	payload := map[string]any{"type": kind, "discussion_id": id, "subject": fmt.Sprintf("讨论 #%d · %s", id, kind), "body": body + "；请使用 discussion_read 查看。"}
	if post != 0 {
		payload["post_id"] = post
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	canonical, err := canonicalJSON(raw)
	if err != nil {
		return err
	}
	var message int64
	return sendMessage(ctx, tx, actor, MessageSpec{RecipientRoleID: recipient, Key: key, Payload: raw}, canonical, "instance", &message)
}
func (h *Hub) createDiscussion(ctx context.Context, actor Actor, spec discussionCreateSpec) (int64, error) {
	rounds := 2
	if spec.MaxRounds != nil {
		rounds = *spec.MaxRounds
	}
	if strings.TrimSpace(spec.Topic) == "" || len(spec.Participants) == 0 || rounds < 1 || rounds > 5 {
		return 0, fmt.Errorf("%w: topic, participants and max_rounds (1..5) required", ErrInvalid)
	}
	members := map[int64]bool{}
	var participants []int64
	for _, role := range spec.Participants {
		if role < 1 {
			return 0, fmt.Errorf("%w: participants must be positive role IDs", ErrInvalid)
		}
		if !members[role] {
			members[role] = true
			participants = append(participants, role)
		}
	}
	sort.Slice(participants, func(i, j int) bool { return participants[i] < participants[j] })
	refs, _ := json.Marshal(spec.ContextRefs)
	var id int64
	err := h.store.Write(ctx, func(tx *sql.Tx) error {
		if err := commanderFence(ctx, tx, actor); err != nil {
			return err
		}
		for _, role := range participants {
			if _, err := roleGeneration(ctx, tx, actor.WorkspaceID, role); err != nil {
				return err
			}
		}
		at := currentTime()
		if err := tx.QueryRowContext(ctx, `INSERT INTO discussions(workspace_id,host_role_id,topic,max_rounds,context_refs_json,created_at) VALUES(?,?,?,?,?,?) RETURNING id`, actor.WorkspaceID, actor.RoleID, spec.Topic, rounds, string(refs), at).Scan(&id); err != nil {
			return err
		}
		for _, role := range participants {
			if _, err := tx.ExecContext(ctx, "INSERT INTO discussion_participants(workspace_id,discussion_id,role_id) VALUES(?,?,?)", actor.WorkspaceID, id, role); err != nil {
				return err
			}
		}
		if strings.TrimSpace(spec.Prompt) != "" {
			if _, err := tx.ExecContext(ctx, `INSERT INTO discussion_posts(workspace_id,discussion_id,role_id,round,body,created_at) VALUES(?,?,?,0,?,?)`, actor.WorkspaceID, id, actor.RoleID, spec.Prompt, at); err != nil {
				return err
			}
		}
		if err := event(ctx, tx, actor, "instance", "discussion.created", id, "", at, map[string]any{"participants": participants, "max_rounds": rounds}); err != nil {
			return err
		}
		for _, role := range participants {
			if role != actor.RoleID {
				if err := discussionNotice(ctx, tx, actor, id, role, "discussion.created", fmt.Sprintf("discussion:%d:created:to:%d", id, role), "您已加入讨论", 0); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return id, nil
}
func (h *Hub) readDiscussion(ctx context.Context, actor Actor, id, after int64, limit int) (any, error) {
	if id < 1 || after < 0 || limit < 0 || limit > 100 {
		return nil, fmt.Errorf("%w: positive discussion_id, after>=0 and limit<=100 required", ErrInvalid)
	}
	if limit == 0 {
		limit = 50
	}
	var out struct {
		Discussion discussion       `json:"discussion"`
		Posts      []discussionPost `json:"posts"`
		Cursor     int64            `json:"cursor"`
	}
	out.Cursor = after
	out.Posts = []discussionPost{}
	err := h.store.View(ctx, func(r store.Reader) error {
		if err := fence(ctx, r, actor); err != nil {
			return err
		}
		d, err := readDiscussion(ctx, r, actor.WorkspaceID, id)
		if err != nil {
			return err
		}
		if !d.member(actor.RoleID) {
			var raw string
			if err := r.QueryRowContext(ctx, "SELECT policy_json FROM roles WHERE workspace_id=? AND id=?", actor.WorkspaceID, actor.RoleID).Scan(&raw); err != nil {
				return err
			}
			var metadata policy.Role
			if err := json.Unmarshal([]byte(raw), &metadata); err != nil {
				return err
			}
			if !metadata.Commander {
				return fmt.Errorf("%w: discussion membership required", ErrConflict)
			}
		}
		out.Discussion = d
		rows, err := r.QueryContext(ctx, "SELECT id,role_id,round,body,created_at FROM discussion_posts WHERE discussion_id=? AND id>? ORDER BY id LIMIT ?", id, after, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var p discussionPost
			if err := rows.Scan(&p.ID, &p.RoleID, &p.Round, &p.Body, &p.CreatedAt); err != nil {
				return err
			}
			out.Posts = append(out.Posts, p)
			out.Cursor = p.ID
		}
		return rows.Err()
	})
	return out, err
}
func (h *Hub) postDiscussion(ctx context.Context, actor Actor, id int64, body string) (int64, int, error) {
	if id < 1 || strings.TrimSpace(body) == "" {
		return 0, 0, fmt.Errorf("%w: discussion_id and body required", ErrInvalid)
	}
	var post int64
	round := 0
	err := h.store.Write(ctx, func(tx *sql.Tx) error {
		if err := fence(ctx, tx, actor); err != nil {
			return err
		}
		d, err := readDiscussion(ctx, tx, actor.WorkspaceID, id)
		if err != nil {
			return err
		}
		if d.State != "open" || !d.member(actor.RoleID) {
			return fmt.Errorf("%w: open discussion membership required", ErrConflict)
		}
		if actor.RoleID != d.HostRoleID {
			for _, p := range d.Participants {
				if p.RoleID == actor.RoleID {
					round = p.RoundsPosted + 1
				}
			}
			if round > d.MaxRounds {
				return fmt.Errorf("%w: discussion round budget exhausted", ErrConflict)
			}
		}
		at := currentTime()
		if err := tx.QueryRowContext(ctx, "INSERT INTO discussion_posts(workspace_id,discussion_id,role_id,round,body,created_at) VALUES(?,?,?,?,?,?) RETURNING id", actor.WorkspaceID, id, actor.RoleID, round, body, at).Scan(&post); err != nil {
			return err
		}
		if err := event(ctx, tx, actor, "instance", "discussion.posted", id, "", at, map[string]any{"post_id": post, "round": round}); err != nil {
			return err
		}
		members := map[int64]bool{d.HostRoleID: true}
		for _, p := range d.Participants {
			members[p.RoleID] = true
		}
		var recipients []int64
		for role := range members {
			if role != actor.RoleID {
				recipients = append(recipients, role)
			}
		}
		sort.Slice(recipients, func(i, j int) bool { return recipients[i] < recipients[j] })
		for _, role := range recipients {
			if err := discussionNotice(ctx, tx, actor, id, role, "discussion.posted", fmt.Sprintf("discussion:%d:post:%d:to:%d", id, post, role), "讨论有新发言", post); err != nil {
				return err
			}
		}
		if actor.RoleID != d.HostRoleID && round == d.MaxRounds {
			ready := true
			for _, p := range d.Participants {
				if p.RoleID != d.HostRoleID && p.RoleID != actor.RoleID && p.RoundsPosted < d.MaxRounds {
					ready = false
				}
			}
			if ready {
				if err := discussionNotice(ctx, tx, actor, id, d.HostRoleID, "discussion.ready_close", fmt.Sprintf("discussion:%d:ready-close", id), "所有参与者已完成讨论轮次，请使用 discussion_close 收口", post); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return 0, 0, err
	}
	return post, round, nil
}
func (h *Hub) closeDiscussion(ctx context.Context, actor Actor, id int64, resolution, artifact string) error {
	if id < 1 || strings.TrimSpace(resolution) == "" {
		return fmt.Errorf("%w: discussion_id and resolution required", ErrInvalid)
	}
	return h.store.Write(ctx, func(tx *sql.Tx) error {
		if err := commanderFence(ctx, tx, actor); err != nil {
			return err
		}
		d, err := readDiscussion(ctx, tx, actor.WorkspaceID, id)
		if err != nil {
			return err
		}
		if d.State != "open" {
			return fmt.Errorf("%w: discussion is already closed", ErrConflict)
		}
		at := currentTime()
		if _, err := tx.ExecContext(ctx, "UPDATE discussions SET state='closed',resolution=?,artifact_ref=?,closed_at=? WHERE id=?", resolution, artifact, at, id); err != nil {
			return err
		}
		if err := event(ctx, tx, actor, "instance", "discussion.closed", id, "", at, map[string]any{"resolution": resolution, "artifact_ref": artifact}); err != nil {
			return err
		}
		for _, p := range d.Participants {
			if err := discussionNotice(ctx, tx, actor, id, p.RoleID, "discussion.closed", fmt.Sprintf("discussion:%d:closed:to:%d", id, p.RoleID), "讨论已关闭", 0); err != nil {
				return err
			}
		}
		return nil
	})
}
