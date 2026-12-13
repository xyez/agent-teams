package feishu

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"agent-teams/internal/hub"
)

var cardTextEscaper = strings.NewReplacer("&", "&amp;", "\\", "\\\\", "<", "&lt;", ">", "&gt;", "[", "\\[", "]", "\\]", "*", "\\*", "_", "\\_", "`", "\\`", "~", "\\~")

func cardText(value string) string {
	return cardTextEscaper.Replace(strings.Join(strings.Fields(value), " "))
}

func roleStatus(role hub.DashboardRole) string {
	if role.Instance == nil {
		return "离线"
	}
	switch role.Instance.Status {
	case "idle":
		return "空闲"
	case "starting":
		return "启动中"
	case "busy":
		return "处理中"
	case "waiting":
		return "待答"
	case "draining":
		return "正在换代"
	case "offline":
		return "离线"
	default:
		return "未知"
	}
}

func contextInfo(role hub.DashboardRole, show bool) string {
	if !show {
		return ""
	}
	context := "未知"
	if role.Context != nil && role.Context.Percent != nil {
		context = fmt.Sprintf("%.1f%%", *role.Context.Percent)
	}
	updated := "未知"
	if stamp, err := time.Parse(time.RFC3339Nano, role.UpdatedAt); err == nil {
		updated = stamp.In(time.FixedZone("UTC+8", 8*60*60)).Format("01-02 15:04:05")
	}
	return fmt.Sprintf(" · 上下文 %s · 更新 %s", context, updated)
}

func overviewCard(view hub.Dashboard, now time.Time, showContext bool) Card {
	body := &strings.Builder{}
	body.WriteString("**待您处理**\n")
	names := make(map[int64]string, len(view.Roles))
	for _, role := range view.Roles {
		names[role.Role.ID] = cardText(role.Role.Name)
	}
	pending := 0
	for _, p := range view.Prompts {
		fmt.Fprintf(body, "• %s · #%d %s\n", names[p.RoleID], p.ID, promptState(p.State))
		pending++
	}
	for _, t := range view.Tasks {
		deadline, _ := time.Parse(time.RFC3339Nano, t.DeadlineAt.String)
		var needs []string
		switch {
		case t.CancellationRequested:
			needs = append(needs, "待停止确认")
		case t.State == "blocked":
			needs = append(needs, "受阻")
		}
		if !deadline.IsZero() && !deadline.After(now) && (t.State == "open" || t.State == "claimed" || t.State == "blocked") {
			needs = append(needs, "逾期")
		}
		if len(needs) != 0 {
			fmt.Fprintf(body, "• %s · 任务 #%d %s\n", names[t.OwnerRoleID], t.ID, strings.Join(needs, "、"))
			pending++
		}
	}
	if pending == 0 {
		body.WriteString("暂无待处理事项\n")
	}
	body.WriteString("\n**角色**\n")
	for _, role := range view.Roles {
		fmt.Fprintf(body, "• **%s** · %s · %s%s\n", names[role.Role.ID], roleStatus(role),
			currentTask(view.Tasks, role.Role.ID), contextInfo(role, showContext))
	}
	body.WriteString("\n在角色话题中直接发指令，或在主线使用 @角色名 指令。")
	return Card{Title: "工作区 · " + view.Workspace.Key, Markdown: body.String()}
}

func currentTask(tasks []hub.Task, role int64) string {
	var current *hub.Task
	for i := range tasks {
		task := &tasks[i]
		if task.OwnerRoleID != role {
			continue
		}
		if current == nil || task.State == "claimed" || task.UpdatedAt > current.UpdatedAt && current.State != "claimed" {
			current = task
		}
	}
	if current == nil {
		return "无当前任务"
	}
	return taskSummary(*current)
}

func taskState(state string) string {
	switch state {
	case "open":
		return "待领取"
	case "claimed":
		return "已领取"
	case "blocked":
		return "受阻"
	case "delivered":
		return "已交付"
	case "closed":
		return "已关闭"
	case "cancelled":
		return "已取消"
	default:
		return "未知"
	}
}

func taskSummary(task hub.Task) string {
	var contract struct {
		Title string `json:"title"`
	}
	_ = json.Unmarshal(task.Handoff, &contract)
	if title := cardText(contract.Title); title != "" {
		return fmt.Sprintf("任务 #%d %s（%s）", task.ID, title, taskState(task.State))
	}
	return fmt.Sprintf("任务 #%d（%s）", task.ID, taskState(task.State))
}

func roleCard(view hub.Dashboard, role hub.DashboardRole, showContext bool) Card {
	body := &strings.Builder{}
	fmt.Fprintf(body, "**%s** · 代次 %d%s\n\n", roleStatus(role), role.Role.CurrentGeneration, contextInfo(role, showContext))
	wroteTask := false
	for _, task := range view.Tasks {
		if task.OwnerRoleID != role.Role.ID {
			continue
		}
		fmt.Fprintf(body, "• %s", taskSummary(task))
		if task.BlockReason.Valid {
			fmt.Fprintf(body, " · %s", cardText(task.BlockReason.String))
		}
		if task.DeliveryRef.Valid {
			fmt.Fprintf(body, " · 交付 %s", cardText(task.DeliveryRef.String))
		}
		body.WriteByte('\n')
		wroteTask = true
	}
	if role.LatestTask != nil {
		last := *role.LatestTask
		fmt.Fprintf(body, "• 最近结果 %s", taskSummary(last))
		if last.DeliveryRef.Valid {
			fmt.Fprintf(body, " · %s", cardText(last.DeliveryRef.String))
		}
		body.WriteByte('\n')
	} else if !wroteTask {
		body.WriteString("无当前任务\n")
	}
	return Card{Title: role.Role.Name, Markdown: body.String()}
}

func terminalPromptCard(id int64, state string) Card {
	return Card{Title: fmt.Sprintf("待答 #%d", id), Markdown: promptState(state)}
}

func promptState(state string) string {
	switch state {
	case "open":
		return "等待处理"
	case "responding":
		return "已收到回应，等待原生确认"
	case "resolved":
		return "原生已确认"
	default:
		return "已失效"
	}
}

func promptCard(prompt hub.DashboardPrompt, hasOperators bool) Card {
	body := &strings.Builder{}
	body.WriteString(promptState(prompt.State))
	var details struct {
		Command   string `json:"command"`
		Reason    string `json:"reason"`
		Tool      string `json:"tool"`
		Cwd       string `json:"cwd"`
		GrantRoot string `json:"grantRoot"`
		Questions []struct {
			ID       string `json:"id"`
			Header   string `json:"header"`
			Question string `json:"question"`
			Options  []struct {
				Label       string `json:"label"`
				Description string `json:"description"`
			} `json:"options"`
		} `json:"questions"`
	}
	_ = json.Unmarshal(prompt.Display, &details)
	for _, line := range []string{details.Tool, details.Command, details.Cwd, details.GrantRoot, details.Reason} {
		if line != "" {
			fmt.Fprintf(body, "\n%s", cardText(line))
		}
	}
	for _, question := range details.Questions {
		fmt.Fprintf(body, "\n• %s · %s", cardText(question.Header), cardText(question.Question))
		for _, option := range question.Options {
			fmt.Fprintf(body, "\n  - %s", cardText(option.Label))
			if option.Description != "" {
				fmt.Fprintf(body, " · %s", cardText(option.Description))
			}
		}
	}
	var controls []Control
	if prompt.State == "open" {
		switch {
		case !hasOperators || !prompt.FeishuAnswerable:
			body.WriteString("\n请在角色原生终端处理。")
		case prompt.Kind == "input" && len(details.Questions) > 0:
			fields := make([]FormField, 0, len(details.Questions))
			for _, question := range details.Questions {
				fields = append(fields, FormField{QuestionID: question.ID, Label: question.Question})
			}
			controls = []Control{{Label: "提交回答", Value: promptAction(prompt, "input"), Fields: fields}}
		case prompt.Kind == "command" || prompt.Kind == "file":
			controls = []Control{
				{Label: "允许本次", Value: promptAction(prompt, "accept")},
				{Label: "拒绝", Value: promptAction(prompt, "decline")},
				{Label: "取消", Value: promptAction(prompt, "cancel")},
			}
		default:
			body.WriteString("\n请在角色原生终端处理。")
		}
	}
	return Card{Title: fmt.Sprintf("待答 #%d", prompt.ID), Markdown: body.String(), Controls: controls}
}

func promptAction(prompt hub.DashboardPrompt, decision string) map[string]any {
	return map[string]any{
		"prompt_id": strconv.FormatInt(prompt.ID, 10), "generation": strconv.FormatInt(prompt.Generation, 10), "decision": decision,
	}
}
