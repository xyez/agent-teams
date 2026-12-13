package hub

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"

	"agent-teams/internal/adapter"
	"agent-teams/internal/policy"
	"agent-teams/internal/store"
)

type CurrentInstance struct {
	InstanceSpec
	Generation int64 `json:"generation"`
}

type Dashboard struct {
	Workspace      Workspace             `json:"workspace"`
	Seq            int64                 `json:"seq"`
	Roles          []DashboardRole       `json:"roles"`
	Prompts        []DashboardPrompt     `json:"prompts"`
	Tasks          []Task                `json:"tasks"`
	RecentTasks    []Task                `json:"recent_tasks,omitempty"`
	Discussions    []DashboardDiscussion `json:"discussions,omitempty"`
	RecentActivity []DashboardActivity   `json:"recent_activity,omitempty"`
}

type DashboardActivity struct {
	HappenedAt string `json:"happened_at"`
	RoleName   string `json:"role_name"`
	Summary    string `json:"summary"`
}

type DashboardDiscussion struct {
	ID                    int64  `json:"id"`
	Topic                 string `json:"topic"`
	HostRoleID            int64  `json:"host_role_id"`
	MaxRounds             int    `json:"max_rounds"`
	ParticipantCount      int    `json:"participant_count"`
	CompletedParticipants int    `json:"completed_participants"`
	PostCount             int    `json:"post_count"`
}

type DashboardRole struct {
	Model         string                 `json:"model,omitempty"`
	Role          Role                   `json:"role"`
	Instance      *CurrentInstance       `json:"instance"`
	Context       *adapter.ContextSample `json:"context"`
	PendingUnread int                    `json:"pending_unread"`
	LastActiveAt  string                 `json:"last_active_at,omitempty"`
	UpdatedAt     string                 `json:"updated_at"`
	LatestTask    *Task                  `json:"latest_task,omitempty"`
}

type DashboardPrompt struct {
	Prompt
	RoleID           int64 `json:"role_id"`
	FeishuAnswerable bool  `json:"feishu_answerable"`
}

func currentInstance(ctx context.Context, r store.Reader, workspace, role int64) (CurrentInstance, *adapter.ContextSample, error) {
	var instance CurrentInstance
	var capability, process, launch string
	var sample sql.NullString
	err := r.QueryRowContext(ctx, `SELECT i.generation,i.adapter,coalesce(i.tmux_pane,''),coalesce(i.cli_session_id,''),
  i.capabilities_json,i.process_json,i.status,i.context_sample_json,i.launch_json FROM instances i
  JOIN roles r ON r.workspace_id=i.workspace_id AND r.id=i.role_id AND r.current_generation=i.generation
  WHERE i.workspace_id=? AND i.role_id=?`, workspace, role).Scan(&instance.Generation, &instance.Adapter, &instance.Pane, &instance.CLISession, &capability, &process, &instance.Status, &sample, &launch)
	if err != nil {
		return instance, nil, notFound(err)
	}
	instance.Capabilities, instance.Process = json.RawMessage(capability), json.RawMessage(process)
	if err := json.Unmarshal([]byte(launch), &instance.Launch); err != nil {
		return instance, nil, err
	}
	var contextSample *adapter.ContextSample
	if sample.Valid {
		err = json.Unmarshal([]byte(sample.String), &contextSample)
	}
	return instance, contextSample, err
}

func tasksAt(ctx context.Context, r store.Reader, workspace, after int64, limit int) ([]Task, error) {
	rows, err := r.QueryContext(ctx, "SELECT "+taskFields+" FROM tasks WHERE workspace_id=? AND id>? ORDER BY id LIMIT ?", workspace, after, limit)
	if err != nil {
		return nil, err
	}
	return readRows(rows, func(row scanner) (Task, error) { return readTask(row) })
}

func (h *Hub) Dashboard(ctx context.Context, workspace int64) (Dashboard, error) {
	var out Dashboard
	err := h.store.View(ctx, func(r store.Reader) error {
		var err error
		out.Workspace, err = workspaceRow(r.QueryRowContext(ctx, `SELECT id,key,root_path,config_json,created_at FROM workspaces WHERE id=? AND deleted_at IS NULL`, workspace))
		if err != nil {
			return err
		}
		if err = r.QueryRowContext(ctx, "SELECT coalesce(max(seq),0) FROM events WHERE workspace_id=?", workspace).Scan(&out.Seq); err != nil {
			return err
		}
		rows, err := r.QueryContext(ctx, `SELECT id,workspace_id,name,cli,duties,subscriptions_json,policy_json,current_generation
    FROM roles WHERE workspace_id=? AND deleted_at IS NULL ORDER BY id`, workspace)
		if err != nil {
			return err
		}
		roles, err := readRows(rows, roleRow)
		if err != nil {
			return err
		}
		out.Roles = make([]DashboardRole, 0, len(roles))
		for _, role := range roles {
			var metadata policy.Role
			if err := json.Unmarshal(role.Policy, &metadata); err != nil {
				return err
			}
			view := DashboardRole{Role: role, Model: metadata.Model}
			if role.CurrentGeneration > 0 {
				instance, sample, err := currentInstance(ctx, r, workspace, role.ID)
				if err != nil {
					return err
				}
				view.Instance, view.Context = &instance, sample
			}
			err = r.QueryRowContext(ctx, `SELECT count(*) FROM messages WHERE workspace_id=? AND recipient_role_id=? AND state IN ('queued','notified')`, workspace, role.ID).Scan(&view.PendingUnread)
			if err != nil {
				return err
			}
			err = r.QueryRowContext(ctx, `SELECT coalesce(max(happened_at),?),
                coalesce(max(happened_at) FILTER (WHERE type='instance.callback' OR type GLOB 'task.*' OR type GLOB 'message.*' OR type GLOB 'discussion.*'),'')
                FROM events WHERE workspace_id=? AND role_id=?
                AND (type <> 'instance.callback' OR coalesce(json_extract(data_json,'$.event'),'') NOT IN ('StatusLine','thread/tokenUsage/updated'))`,
				out.Workspace.Created, workspace, role.ID).Scan(&view.UpdatedAt, &view.LastActiveAt)
			if err != nil {
				return err
			}
			latest, err := readTask(r.QueryRowContext(ctx, "SELECT "+taskFields+
				" FROM tasks WHERE workspace_id=? AND owner_role_id=? AND state IN ('closed','cancelled') ORDER BY updated_at DESC,id DESC LIMIT 1", workspace, role.ID))
			if err == nil {
				view.LatestTask = &latest
			} else if err != ErrNotFound {
				return err
			}
			out.Roles = append(out.Roles, view)
		}
		rows, err = r.QueryContext(ctx, "SELECT "+promptFields+`,role_id FROM pending_prompts
   WHERE workspace_id=? AND state IN ('open','responding')
    AND EXISTS (SELECT 1 FROM roles WHERE roles.id=pending_prompts.role_id AND roles.deleted_at IS NULL
     AND roles.current_generation=pending_prompts.generation) ORDER BY id`, workspace)
		if err != nil {
			return err
		}
		out.Prompts, err = readRows(rows, func(row scanner) (DashboardPrompt, error) {
			var view DashboardPrompt
			prompt, err := promptRowWithTail(row, &view.RoleID)
			view.Prompt = prompt
			return view, err
		})
		if err != nil {
			return err
		}
		for index := range out.Prompts {
			prompt := &out.Prompts[index]
			for _, role := range out.Roles {
				if role.Role.ID == prompt.RoleID && role.Instance != nil {
					prompt.FeishuAnswerable = canAnswerInFeishu(prompt.Prompt, role.Instance.Adapter, role.Instance.Capabilities)
					break
				}
			}
		}
		rows, err = r.QueryContext(ctx, "SELECT "+taskFields+` FROM tasks WHERE workspace_id=? AND state NOT IN ('closed','cancelled') ORDER BY id`, workspace)
		if err != nil {
			return err
		}
		out.Tasks, err = readRows(rows, func(row scanner) (Task, error) { return readTask(row) })
		if err != nil {
			return err
		}
		rows, err = r.QueryContext(ctx, "SELECT "+taskFields+` FROM tasks WHERE workspace_id=? AND state IN ('closed','cancelled') ORDER BY updated_at DESC,id DESC LIMIT 5`, workspace)
		if err != nil {
			return err
		}
		out.RecentTasks, err = readRows(rows, func(row scanner) (Task, error) { return readTask(row) })
		if err != nil {
			return err
		}
		rows, err = r.QueryContext(ctx, `SELECT d.id,d.topic,d.host_role_id,d.max_rounds,
   (SELECT count(*) FROM discussion_participants p WHERE p.discussion_id=d.id),
   (SELECT count(*) FROM discussion_participants p WHERE p.discussion_id=d.id AND
    (SELECT count(*) FROM discussion_posts n WHERE n.discussion_id=d.id AND n.role_id=p.role_id AND n.round>0)>=d.max_rounds),
   (SELECT count(*) FROM discussion_posts n WHERE n.discussion_id=d.id)
   FROM discussions d WHERE d.workspace_id=? AND d.state='open' ORDER BY d.id LIMIT 20`, workspace)
		if err != nil {
			return err
		}
		out.Discussions, err = readRows(rows, func(row scanner) (DashboardDiscussion, error) {
			var d DashboardDiscussion
			err := row.Scan(&d.ID, &d.Topic, &d.HostRoleID, &d.MaxRounds, &d.ParticipantCount, &d.CompletedParticipants, &d.PostCount)
			return d, err
		})
		if err != nil {
			return err
		}
		rows, err = r.QueryContext(ctx, `WITH activity AS (
   SELECT seq,happened_at,role_id,entity_id,CASE type
     WHEN 'task.created' THEN '建单' WHEN 'task.claimed' THEN '领取'
     WHEN 'task.delivered' THEN '交单' WHEN 'task.closed' THEN '结单'
     WHEN 'task.reopened' THEN '重开' WHEN 'task.blocked' THEN '阻塞'
     WHEN 'discussion.created' THEN '发起讨论' WHEN 'discussion.closed' THEN '结束讨论'
   END AS label FROM events WHERE workspace_id=?
 )
 SELECT a.happened_at,coalesce(r.name,'系统'),a.label || ' #' || a.entity_id
 FROM activity a LEFT JOIN roles r ON r.id=a.role_id
 WHERE a.label IS NOT NULL ORDER BY a.seq DESC LIMIT 5`, workspace)
		if err != nil {
			return err
		}
		out.RecentActivity, err = readRows(rows, func(row scanner) (DashboardActivity, error) {
			var a DashboardActivity
			err := row.Scan(&a.HappenedAt, &a.RoleName, &a.Summary)
			return a, err
		})
		if err != nil {
			return err
		}
		for i := range out.Tasks {
			task := &out.Tasks[i]
			if !task.ClaimGeneration.Valid || (task.State != "claimed" && task.State != "blocked") {
				continue
			}
			task.CancellationRequested, err = hasCancellationRequest(ctx, r, workspace, task.ID, task.ContractVersion)
			if err != nil {
				return err
			}
		}
		return nil
	})
	return out, err
}

func (a api) dashboard(w http.ResponseWriter, r *http.Request) {
	if err := routeIDs(r, "workspace"); err != nil {
		reply(w, 0, nil, err)
		return
	}
	out, err := a.h.Dashboard(r.Context(), workspaceID(r))
	reply(w, 200, out, err)
}

func (a api) listTasks(w http.ResponseWriter, r *http.Request) {
	if err := routeIDs(r, "workspace"); err != nil {
		reply(w, 0, nil, err)
		return
	}
	after, limit, err := page(r, false)
	if err != nil {
		reply(w, 0, nil, err)
		return
	}
	out, err := tasksAt(r.Context(), a.h.store.Reader(), workspaceID(r), after, limit)
	reply(w, 200, out, err)
}

func (a api) currentInstance(w http.ResponseWriter, r *http.Request) {
	if err := routeIDs(r, "workspace", "role"); err != nil {
		reply(w, 0, nil, err)
		return
	}
	out, _, err := currentInstance(r.Context(), a.h.store.Reader(), workspaceID(r), pathID(r, "role"))
	reply(w, 200, out, err)
}

func (h *Hub) bindPane(ctx context.Context, actor Actor, pane string) error {
	if pane == "" {
		return fmt.Errorf("%w: pane required", ErrInvalid)
	}
	return h.store.Write(ctx, func(tx *sql.Tx) error {
		if err := fence(ctx, tx, actor); err != nil {
			return err
		}
		var id int64
		err := tx.QueryRowContext(ctx, `UPDATE instances SET tmux_pane=? WHERE workspace_id=? AND role_id=? AND generation=?
   AND coalesce(tmux_pane,'')<>? RETURNING id`, pane, actor.WorkspaceID, actor.RoleID, actor.Generation, pane).Scan(&id)
		if err == sql.ErrNoRows {
			return nil
		}
		if err != nil {
			return err
		}
		return event(ctx, tx, actor, "operator", "instance.pane_bound", id, "", currentTime(), map[string]string{"pane": pane})
	})
}
