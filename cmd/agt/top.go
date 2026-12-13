package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"agent-teams/internal/adapter"
	"agent-teams/internal/hub"
	"agent-teams/internal/tmux"
	"golang.org/x/sys/unix"
)

func (a *app) top(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("top", flag.ContinueOnError)
	once := flags.Bool("once", false, "print the current overview and exit")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("usage: agt top [--once]")
	}

	var dashboard hub.Dashboard
	read := func() error {
		var latest hub.Dashboard
		if err := a.client.call(ctx, http.MethodGet, a.base()+"/dashboard", nil, &latest); err != nil {
			return err
		}
		dashboard = latest
		return nil
	}
	offline := read()
	if *once {
		if offline != nil {
			return offline
		}
		a.showOverview(dashboard, a.overviewRoles(ctx, dashboard), 0, false)
		return nil
	}

	restore, interactive := topTerminal(a.in)
	if restore != nil {
		defer restore()
	}

	output, ok := a.out.(*os.File)
	interactive = interactive && ok
	var resize chan os.Signal
	if interactive {
		_, err := unix.IoctlGetTermios(int(output.Fd()), unix.TCGETS)
		interactive = err == nil
	}
	if interactive {
		resize = make(chan os.Signal, 1)
		signal.Notify(resize, unix.SIGWINCH)
		defer signal.Stop(resize)
	}

	ctx, stop := context.WithCancel(ctx)
	defer stop()
	keys := make(chan byte)
	go readKeys(ctx, a.in, keys)
	updates := make(chan overviewUpdate, 1)
	go a.followDashboard(ctx, dashboard.Seq, offline != nil, updates)
	state := overviewState{}
	var restarted chan string
	state.reconcile(dashboard)
	roles := a.overviewRoles(ctx, dashboard)
	// Candidate windows are local tmux state until the Hub commits a generation.
	var repaint *time.Ticker
	var repaintC <-chan time.Time
	defer func() {
		if repaint != nil {
			repaint.Stop()
		}
	}()
	redraw := func() {
		if interactive {
			var frame strings.Builder
			frame.WriteString("\x1b[H\x1b[2J")
			screen := topScreen{out: &frame, width: topWidth(output), color: topColor(interactive)}
			screen.draw(dashboard, roles, state, offline)
			fmt.Fprint(a.out, frame.String())
			return
		}
		if offline != nil {
			fmt.Fprintf(a.out, "Hub 离线 · %s\n", terminalText(offline.Error()))
		}
		a.showTopView(dashboard, roles, state)
	}
	redraw()
	for {
		if overviewNeedsRefresh(dashboard, roles) {
			if repaint == nil {
				repaint = time.NewTicker(2 * time.Second)
				repaintC = repaint.C
			}
		} else if repaint != nil {
			repaint.Stop()
			repaint, repaintC = nil, nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-resize:
			redraw()
		case <-repaintC:
			if next := a.overviewRoles(ctx, dashboard); !maps.Equal(roles, next) {
				roles = next
				redraw()
			}
		case update := <-updates:
			if update.offline != nil {
				if offline == nil || offline.Error() != update.offline.Error() {
					offline = update.offline
					redraw()
				}
				continue
			}
			if offline != nil || update.seq == 0 || update.seq > dashboard.Seq {
				offline = read()
				roles = a.overviewRoles(ctx, dashboard)
				state.reconcile(dashboard)
				redraw()
			}
		case result := <-restarted:
			restarted = nil
			state.notice = result
			redraw()
		case key, ok := <-keys:
			if !ok {
				keys = nil
				continue
			}
			if state.restart != 0 {
				if params := state.confirmRestart(key); params != nil {
					restarted = make(chan string, 1)
					go a.restartOverviewRole(ctx, params, restarted)
				}
				redraw()
				continue
			}
			if restarted != nil && (key == 'r' || key == 'R') {
				continue
			}
			if key == 'q' || key == 3 {
				return nil
			}
			open := key == '\r' || key == '\n'
			if !state.tasks && key >= '1' && key <= '9' {
				index := int(key - '1')
				if index >= len(dashboard.Roles) {
					continue
				}
				state.role = dashboard.Roles[index].Role.ID
				open = true
			}
			if open {
				roleID, taskID := state.role, state.task
				taskView := state.tasks
				offline = read()
				if offline != nil {
					redraw()
					continue
				}
				roles = a.overviewRoles(ctx, dashboard)
				state.reconcile(dashboard)
				if taskView {
					task, found := overviewTask(overviewTasks(dashboard, state.filterRole), taskID)
					if !found {
						redraw()
						continue
					}
					roleID = task.OwnerRoleID
					if task.State == "delivered" && task.ReviewerRoleID != 0 {
						roleID = task.ReviewerRoleID
					}
				}
				if err := a.openOverviewRole(ctx, dashboard, roles, roleID); err != nil {
					fmt.Fprintf(a.out, "%s\n", terminalText(err.Error()))
					continue
				}
			} else if !state.key(dashboard, key) {
				continue
			}
			redraw()
		}
	}
}

type overviewUpdate struct {
	seq     int64
	offline error
}

// The subscription resumes from the last complete SSE event. An update can be
// coalesced because snapshots include the current data and its cursor atomically.
func (a *app) followDashboard(ctx context.Context, after int64, reconnecting bool, updates chan overviewUpdate) {
	for ctx.Err() == nil {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet,
			"http://agt"+a.base()+"/events/subscribe", nil)
		if err != nil {
			return
		}
		req.Header.Set("Last-Event-ID", strconv.FormatInt(after, 10))
		res, err := a.client.http.Do(req)
		if err == nil {
			if res.StatusCode == http.StatusOK {
				if reconnecting {
					notifyOverview(updates, overviewUpdate{})
				}
				after = scanUpdates(res.Body, after, func(seq int64) {
					notifyOverview(updates, overviewUpdate{seq: seq})
				})
				err = errors.New("event stream disconnected")
			} else {
				err = fmt.Errorf("event stream HTTP %d", res.StatusCode)
			}
			res.Body.Close()
		}
		if ctx.Err() != nil {
			return
		}
		notifyOverview(updates, overviewUpdate{offline: err})
		reconnecting = true
		timer := time.NewTimer(time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func scanUpdates(reader io.Reader, after int64, notify func(int64)) int64 {
	stream := bufio.NewReader(reader)
	var id int64
	fragmented := false
	for {
		line, more, err := stream.ReadLine()
		if err != nil {
			break
		}
		if more || fragmented {
			fragmented = more
			continue // Large data lines need no allocation or decoding here.
		}
		if text, found := strings.CutPrefix(string(line), "id: "); found {
			id, _ = strconv.ParseInt(text, 10, 64)
		}
		if len(line) == 0 {
			if id > after {
				after = id
				notify(after)
			}
			id = 0
		}
	}
	return after
}

func notifyOverview(updates chan overviewUpdate, update overviewUpdate) {
	select {
	case <-updates:
	default:
	}
	updates <- update
}

func readKeys(ctx context.Context, input io.Reader, keys chan<- byte) {
	defer close(keys)
	reader := bufio.NewReader(input)
	for {
		key, err := reader.ReadByte()
		if err != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case keys <- key:
		}
	}
}

func topTerminal(input io.Reader) (func(), bool) {
	file, ok := input.(*os.File)
	if !ok {
		return nil, false
	}
	fd := int(file.Fd())
	original, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	if err != nil {
		return nil, false
	}
	raw := *original
	raw.Lflag &^= unix.ICANON | unix.ECHO
	raw.Cc[unix.VMIN], raw.Cc[unix.VTIME] = 1, 0
	if err := unix.IoctlSetTermios(fd, unix.TCSETS, &raw); err != nil {
		return nil, false
	}
	return func() { _ = unix.IoctlSetTermios(fd, unix.TCSETS, original) }, true
}

func terminalText(text string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, text)
}

func tokenText(tokens int64) string {
	if tokens < 1000 {
		return strconv.FormatInt(tokens, 10)
	}
	return fmt.Sprintf("%.0fk", float64(tokens)/1000)
}

func contextText(sample *adapter.ContextSample) string {
	text, _ := contextUsage(sample)
	return text
}

func contextUsage(sample *adapter.ContextSample) (string, float64) {
	if sample == nil {
		return "—", -1
	}
	if sample.Percent != nil {
		return fmt.Sprintf("%.1f%%", *sample.Percent), *sample.Percent
	}
	if sample.InputTokens != nil {
		input := *sample.InputTokens
		if sample.ContextWindow != nil && *sample.ContextWindow > 0 {
			window := *sample.ContextWindow
			percent := 100 * float64(input) / float64(window)
			return fmt.Sprintf("%.0f%% (%s/%s)", percent, tokenText(input), tokenText(window)), percent
		}
		return tokenText(input), -1
	}
	if sample.TotalTokens != nil {
		return tokenText(*sample.TotalTokens), -1
	}
	return "—", -1
}

type overviewRole struct {
	window  string
	pane    string
	pending bool
	standby bool
	dead    bool
}

func (a *app) overviewRoles(ctx context.Context, dashboard hub.Dashboard) map[int64]overviewRole {
	if len(dashboard.Roles) == 0 {
		return nil
	}
	m, err := a.tmux(dashboard.Workspace)
	if err != nil {
		return nil
	}
	windows, err := m.OverviewWindows(ctx)
	if err != nil {
		return nil
	}
	roles := make(map[int64]overviewRole, len(dashboard.Roles))
	for _, entry := range dashboard.Roles {
		if target := overviewRoleWindow(dashboard.Workspace.ID, entry, windows); target.window != "" || target.dead {
			roles[entry.Role.ID] = target
		} else if a.standbyRole(ctx, entry, m, windows) {
			roles[entry.Role.ID] = overviewRole{standby: true}
		}
	}
	return roles
}

func overviewRoleWindow(workspace int64, entry hub.DashboardRole, windows map[string]tmux.Binding) overviewRole {
	role, generation := entry.Role.ID, entry.Role.CurrentGeneration
	for _, candidate := range []struct {
		name       string
		generation int64
		pane       string
		pending    bool
	}{
		{stageWindow(workspace, role, generation+1), generation + 1, "", true},
		{tmux.RoleTarget(workspace, role), generation, registeredPane(entry), false},
		{stageWindow(workspace, role, generation), generation, registeredPane(entry), false},
	} {
		pane := windows[candidate.name]
		if pane.Window != "" && pane.Generation == tmux.GenerationBinding(workspace, role, candidate.generation) &&
			(candidate.pending || candidate.pane != "" && pane.Pane == candidate.pane) {
			if pane.Dead {
				if candidate.pending {
					continue
				}
				return overviewRole{dead: true}
			}
			return overviewRole{window: pane.Window, pane: pane.Pane, pending: candidate.pending}
		}
	}
	return overviewRole{}
}

func registeredPane(entry hub.DashboardRole) string {
	if entry.Instance != nil && entry.Instance.Generation == entry.Role.CurrentGeneration {
		return entry.Instance.Pane
	}
	return ""
}

func overviewRoleNames(dashboard hub.Dashboard) map[int64]string {
	names := make(map[int64]string, len(dashboard.Roles))
	for _, entry := range dashboard.Roles {
		names[entry.Role.ID] = terminalText(entry.Role.Name)
	}
	return names
}

// A one-shot snapshot keeps both sections visible without interactive navigation.
func (a *app) showOverview(dashboard hub.Dashboard, roles map[int64]overviewRole, selected int, detail bool) {
	fmt.Fprintf(a.out, "%s  seq=%d\n", terminalText(dashboard.Workspace.Key), dashboard.Seq)
	names := overviewRoleNames(dashboard)
	fmt.Fprintln(a.out, "角色")
	a.showOverviewRoles(dashboard, roles, names, selected, detail)
	a.showOverviewExtras(dashboard, roles, names, detail)
	a.showTaskPanel(overviewTasks(dashboard, 0), names, 0, false)
}

func (a *app) showTopView(dashboard hub.Dashboard, roles map[int64]overviewRole, state overviewState) {
	fmt.Fprintf(a.out, "%s  seq=%d\n", terminalText(dashboard.Workspace.Key), dashboard.Seq)
	if state.notice != "" {
		fmt.Fprintln(a.out, terminalText(state.notice))
	}
	names := overviewRoleNames(dashboard)
	if state.tasks {
		fmt.Fprintln(a.out, "[角色] | >[任务]")
		if state.filterRole != 0 {
			fmt.Fprintf(a.out, "相关角色：%s\n", overviewRoleName(names, state.filterRole))
		}
		a.showTaskPanel(overviewTasks(dashboard, state.filterRole), names, state.task, state.taskDetail)
		fmt.Fprintln(a.out, "Tab 角色 · j/k 选择 · Enter 打开负责人/验收人 · d 任务详情 · t 全部任务 · q 退出")
	} else {
		fmt.Fprintln(a.out, ">[角色] | [任务]")
		a.showOverviewRoles(dashboard, roles, names, overviewRoleIndex(dashboard, state.role), state.roleDetail)
		a.showOverviewExtras(dashboard, roles, names, state.roleDetail)
		fmt.Fprintln(a.out, "Tab 任务 · 1–9 跳转 · j/k 选择 · Enter 打开 · r 干净重启 · R 续会话重启 · d 详情 · t 相关任务 · q 退出")
	}
}

func topElapsed(at string, relative bool) string {
	start, err := time.Parse(time.RFC3339Nano, at)
	if err != nil {
		return ""
	}
	elapsed := max(time.Since(start), 0)
	var value string
	switch {
	case elapsed >= time.Hour:
		value = fmt.Sprintf("%dh", elapsed/time.Hour)
	case elapsed >= time.Minute:
		value = fmt.Sprintf("%dm", elapsed/time.Minute)
	case relative:
		return "刚刚"
	default:
		return "<1m"
	}
	if relative {
		return value + "前"
	}
	return value
}

func overviewRoleCells(entry hub.DashboardRole, target overviewRole, tasks []hub.Task, width int) (cli, status, dynamic string) {
	role := entry.Role
	status = "offline"
	if entry.Instance != nil {
		status = entry.Instance.Status
	}
	if status == "unknown" && target.window != "" {
		status = "待同步"
	}
	if target.standby {
		status = "待命"
	}
	if target.pending || status == "starting" {
		status = "待完成启动"
	}
	if target.dead {
		status = "已退出"
	}
	cli = terminalText(role.CLI)
	if entry.Model != "" {
		cli += " · " + terminalText(entry.Model)
	}
	var activity strings.Builder
	for _, task := range tasks {
		if task.OwnerRoleID != role.ID || (task.State != "claimed" && task.State != "blocked") {
			continue
		}
		var h taskDescription
		_ = json.Unmarshal(task.Handoff, &h)
		title := taskSentence(h.Title)
		if title == "" {
			title = taskSentence(h.Goal)
		}
		label := fmt.Sprintf("#%d", task.ID)
		suffix := ""
		if task.ClaimedAt.Valid {
			if age := topElapsed(task.ClaimedAt.String, false); age != "" {
				suffix = " · " + age
			}
		}
		if title != "" {
			title = strings.TrimSpace(topCell(title, width-len(label)-1-utf8.RuneCountInString(suffix)))
			if title != "" {
				label += " " + title
			}
		}
		fmt.Fprintf(&activity, "  %s%s", label, suffix)
	}
	if activity.Len() == 0 && status == "idle" && entry.LastActiveAt != "" {
		activity.WriteString("  " + topElapsed(entry.LastActiveAt, true))
	}
	if entry.PendingUnread > 0 {
		fmt.Fprintf(&activity, "  待取件 %d", entry.PendingUnread)
	}
	return cli, status, activity.String()
}

func (a *app) showOverviewRoles(dashboard hub.Dashboard, roles map[int64]overviewRole, roleNames map[int64]string, selected int, detail bool) {
	for i, entry := range dashboard.Roles {
		role := entry.Role
		cli, status, activity := overviewRoleCells(entry, roles[role.ID], dashboard.Tasks, 40)
		marker := " "
		if i == selected {
			marker = ">"
		}
		fmt.Fprintf(a.out, "%s %d  %s (%s)  %s  上下文 %s%s\n", marker, i+1, roleNames[role.ID], cli, status, contextText(entry.Context), activity)
		if detail && i == selected {
			fmt.Fprintf(a.out, "    角色 #%d · 代次 %d · %s\n", role.ID, role.CurrentGeneration, terminalText(role.Duties))
		}
	}
}

func (a *app) showOverviewExtras(dashboard hub.Dashboard, roles map[int64]overviewRole, names map[int64]string, detail bool) {
	if len(dashboard.Discussions) > 0 {
		fmt.Fprintln(a.out, "讨论")
		a.showOverviewDiscussions(dashboard)
	}
	fmt.Fprintln(a.out, "待您处理")
	a.showOverviewPending(dashboard, roles, names, detail)
	fmt.Fprintln(a.out, "最近动态")
	a.showRecentActivity(dashboard.RecentActivity)
}

func (a *app) showRecentActivity(items []hub.DashboardActivity) {
	if len(items) == 0 {
		fmt.Fprintln(a.out, "  暂无动态")
	}
	for _, item := range items {
		at, err := time.Parse(time.RFC3339Nano, item.HappenedAt)
		clock := "--:--"
		if err == nil {
			clock = at.Local().Format("15:04")
		}
		fmt.Fprintf(a.out, "  %s %s %s\n", clock, terminalText(item.RoleName), terminalText(item.Summary))
	}
}

func (a *app) showOverviewDiscussions(dashboard hub.Dashboard) {
	for _, discussion := range dashboard.Discussions {
		fmt.Fprintf(a.out, "  #%d · %s · 已满轮 %d/%d · %d 帖\n", discussion.ID, terminalText(discussion.Topic), discussion.CompletedParticipants, discussion.ParticipantCount, discussion.PostCount)
	}
}

func (a *app) showOverviewPending(dashboard hub.Dashboard, roles map[int64]overviewRole, roleNames map[int64]string, detail bool) {
	pending := 0
	promptRoles := make(map[int64]bool)
	for _, prompt := range dashboard.Prompts {
		promptRoles[prompt.RoleID] = true
		label := "确认"
		if prompt.Kind == "input" || prompt.Kind == "question" {
			label = "提问"
		}
		state := prompt.State
		if state == "responding" {
			state = "回应待确认"
		}
		fmt.Fprintf(a.out, "  %s #%d  %s  %s (%s)", label, prompt.ID, roleNames[prompt.RoleID], terminalText(prompt.Kind), state)
		if prompt.ManualOnly {
			fmt.Fprint(a.out, " · 请到角色窗格处理")
		}
		if detail {
			fmt.Fprintf(a.out, " · %s", terminalText(string(prompt.Display)))
		}
		fmt.Fprintln(a.out)
		pending++
	}
	for index, entry := range dashboard.Roles {
		roleID := entry.Role.ID
		switch {
		case roles[roleID].pending || entry.Instance != nil && entry.Instance.Status == "starting":
			fmt.Fprintf(a.out, "  待完成启动  %s · 按 %d 打开原生窗格\n", roleNames[roleID], index+1)
		case !promptRoles[roleID] && entry.Instance != nil && entry.Instance.Status == "waiting":
			fmt.Fprintf(a.out, "  原生确认  %s · 按 %d 打开原生窗格\n", roleNames[roleID], index+1)
		default:
			continue
		}
		pending++
	}
	now := time.Now()
	for _, task := range dashboard.Tasks {
		deadline, _ := time.Parse(time.RFC3339Nano, task.DeadlineAt.String)
		overdue := !deadline.IsZero() && !deadline.After(now) &&
			(task.State == "open" || task.State == "claimed" || task.State == "blocked")
		var labels []string
		if task.CancellationRequested {
			labels = append(labels, "待停止确认")
		}
		if task.State == "blocked" {
			labels = append(labels, "受阻")
		}
		if overdue {
			labels = append(labels, "逾期")
		}
		if len(labels) == 0 {
			continue
		}
		fmt.Fprintf(a.out, "  %s #%d  %s  %s\n", strings.Join(labels, "、"), task.ID, roleNames[task.OwnerRoleID], terminalText(task.BlockReason.String))
		pending++
	}
	if pending == 0 {
		fmt.Fprintln(a.out, "  无")
	}
}

func (a *app) openOverviewRole(ctx context.Context, dashboard hub.Dashboard, roles map[int64]overviewRole, roleID int64) error {
	target := roles[roleID]
	if target.window == "" {
		return tmux.ErrMissing
	}
	manager, err := a.tmux(dashboard.Workspace)
	if err != nil {
		return err
	}
	return manager.SelectPane(ctx, target.window, target.pane)
}

func overviewNeedsRefresh(dashboard hub.Dashboard, roles map[int64]overviewRole) bool {
	for _, entry := range dashboard.Roles {
		target := roles[entry.Role.ID]
		if target.pending || target.window == "" && entry.Instance != nil && entry.Instance.Status != "offline" {
			return true
		}
	}
	return false
}

// Detail fields remain bounded summaries; list titles retain the whole sentence.
func taskSentence(text string) string {
	return strings.Join(strings.Fields(terminalText(text)), " ")
}

func taskSummary(text string, limit int) string {
	text = taskSentence(text)
	runes := []rune(text)
	if len(runes) > limit {
		return string(runes[:limit]) + "…"
	}
	return text
}

type taskDescription struct {
	Title      string `json:"title"`
	Goal       string `json:"goal"`
	Acceptance string `json:"acceptance"`
}

func overviewRoleName(names map[int64]string, id int64) string {
	if name := names[id]; name != "" {
		return name
	}
	return fmt.Sprintf("#%d", id)
}

func (a *app) showTaskPanel(tasks []hub.Task, names map[int64]string, selected int64, detail bool) {
	fmt.Fprintln(a.out, "任务")
	a.showTaskRows(tasks, names, selected, detail)
}

func (a *app) showTaskRows(tasks []hub.Task, names map[int64]string, selected int64, detail bool) {
	if len(tasks) == 0 {
		fmt.Fprintln(a.out, "  无")
		return
	}
	group := ""
	for _, task := range tasks {
		heading := "进行中"
		if task.State == "closed" || task.State == "cancelled" {
			heading = "最近完成"
		}
		if heading != group {
			fmt.Fprintln(a.out, "  "+heading)
			group = heading
		}
		var handoff taskDescription
		_ = json.Unmarshal(task.Handoff, &handoff)
		title := taskSentence(handoff.Title)
		if title == "" {
			title = taskSentence(handoff.Goal)
		}
		if title == "" {
			title = "无"
		}
		owner := overviewRoleName(names, task.OwnerRoleID)
		if task.Pool != "" && !task.ClaimGeneration.Valid {
			owner = "池:" + terminalText(task.Pool)
		}
		if task.ReviewerRoleID != 0 {
			owner += " -> " + overviewRoleName(names, task.ReviewerRoleID)
		}
		marker := " "
		if task.ID == selected {
			marker = ">"
		}
		parent := ""
		if task.ParentTaskID != 0 {
			parent = fmt.Sprintf(" · 子#%d", task.ParentTaskID)
		}
		fmt.Fprintf(a.out, "%s #%d%s · %s · %s · %s\n", marker, task.ID, parent, terminalText(task.State), owner, title)
		if detail && task.ID == selected {
			a.showTaskDetail(task, handoff)
		}
	}
}

func (a *app) showTaskDetail(task hub.Task, handoff taskDescription) {
	for _, field := range []struct{ label, text string }{{"目标", handoff.Goal}, {"验收", handoff.Acceptance}, {"交付", task.DeliveryRef.String}, {"阻塞", task.BlockReason.String}} {
		value := taskSummary(field.text, 200)
		if value == "" {
			value = "无"
		}
		fmt.Fprintf(a.out, "    %s：%s\n", field.label, value)
	}
	// Decode pointer lists independently so legacy or malformed values
	// cannot suppress the existing title, goal, or acceptance summary.
	var pointers struct {
		ContextRefs json.RawMessage `json:"context_refs"`
		OwnedPaths  json.RawMessage `json:"owned_paths"`
	}
	_ = json.Unmarshal(task.Handoff, &pointers)
	for _, field := range []struct {
		label string
		raw   json.RawMessage
	}{{"上下文引用", pointers.ContextRefs}, {"独占路径", pointers.OwnedPaths}} {
		var paths []string
		if json.Unmarshal(field.raw, &paths) != nil {
			continue
		}
		if value := taskSummary(strings.Join(paths, ", "), 200); value != "" {
			fmt.Fprintf(a.out, "    %s：%s\n", field.label, value)
		}
	}
}

type overviewState struct {
	restart                byte
	restartUnknown         bool
	notice                 string
	tasks                  bool
	role, task, filterRole int64
	roleDetail, taskDetail bool
}

func overviewRoleIndex(dashboard hub.Dashboard, id int64) int {
	for i, entry := range dashboard.Roles {
		if entry.Role.ID == id {
			return i
		}
	}
	return -1
}

func overviewTasks(dashboard hub.Dashboard, filter int64) []hub.Task {
	tasks := make([]hub.Task, 0, len(dashboard.Tasks)+len(dashboard.RecentTasks))
	for _, group := range [][]hub.Task{dashboard.Tasks, dashboard.RecentTasks} {
		for _, task := range group {
			if filter == 0 || task.OwnerRoleID == filter || task.ReviewerRoleID == filter {
				tasks = append(tasks, task)
			}
		}
	}
	return tasks
}

func overviewTask(tasks []hub.Task, id int64) (hub.Task, bool) {
	for _, task := range tasks {
		if task.ID == id {
			return task, true
		}
	}
	return hub.Task{}, false
}

func (state *overviewState) reconcile(dashboard hub.Dashboard) {
	if i := overviewRoleIndex(dashboard, state.role); i < 0 {
		if state.restart != 0 {
			state.restart, state.notice = 0, "角色已移除，取消重启"
		}
		state.role = 0
		if len(dashboard.Roles) > 0 {
			state.role = dashboard.Roles[0].Role.ID
		}
	} else if state.restart != 0 && state.restartUnknown {
		instance := dashboard.Roles[i].Instance
		if instance == nil || instance.Status != "unknown" {
			state.restart, state.notice = 0, "角色状态已变化，取消重启"
		}
	}
	if state.filterRole != 0 && overviewRoleIndex(dashboard, state.filterRole) < 0 {
		state.filterRole = 0
	}
	tasks := overviewTasks(dashboard, state.filterRole)
	if _, found := overviewTask(tasks, state.task); !found {
		state.task = 0
		if len(tasks) > 0 {
			state.task = tasks[0].ID
		}
	}
}

func (state *overviewState) key(dashboard hub.Dashboard, key byte) bool {
	switch key {
	case 'r', 'R':
		i := overviewRoleIndex(dashboard, state.role)
		if state.tasks || i < 0 {
			return false
		}
		action := "干净重启"
		if key == 'R' {
			action = "保留上下文重启"
		}
		state.restart = key
		instance := dashboard.Roles[i].Instance
		state.restartUnknown = instance != nil && instance.Status == "unknown"
		if state.restartUnknown {
			action = "状态为 unknown，请确认原生进程已停止后再" + action
		}
		state.notice = fmt.Sprintf("%s %s (#%d)？按 y 确认，其他键取消", action, dashboard.Roles[i].Role.Name, state.role)
	case '\t':
		state.tasks = !state.tasks
	case 't':
		if state.tasks {
			state.filterRole = 0
		} else {
			state.tasks = true
			state.filterRole = state.role
		}
	case 'd':
		if state.tasks {
			state.taskDetail = !state.taskDetail
		} else {
			state.roleDetail = !state.roleDetail
		}
	case 'j', 'k':
		step := 1
		if key == 'k' {
			step = -1
		}
		if state.tasks {
			tasks := overviewTasks(dashboard, state.filterRole)
			if len(tasks) > 0 {
				index := 0
				for i, task := range tasks {
					if task.ID == state.task {
						index = i
						break
					}
				}
				state.task = tasks[(index+len(tasks)+step)%len(tasks)].ID
			}
		} else if len(dashboard.Roles) > 0 {
			index := overviewRoleIndex(dashboard, state.role)
			if index < 0 {
				index = 0
			}
			state.role = dashboard.Roles[(index+len(dashboard.Roles)+step)%len(dashboard.Roles)].Role.ID
		}
	default:
		return false
	}
	state.reconcile(dashboard)
	return true
}

func (state *overviewState) confirmRestart(key byte) []string {
	mode := state.restart
	state.restart = 0
	if key != 'y' || mode == 0 {
		state.notice = "已取消重启"
		return nil
	}
	state.notice = fmt.Sprintf("正在重启角色 #%d…", state.role)
	args := []string{"--role", strconv.FormatInt(state.role, 10)}
	if mode == 'R' {
		args = append(args, "--resume")
	}
	if state.restartUnknown {
		args = append(args, "--confirm-stopped")
	}
	return args
}

func (worker app) restartOverviewRole(ctx context.Context, params []string, done chan<- string) {
	// The default config may belong to another workspace. Use registered roles unless explicitly overridden.
	if !worker.configExplicit {
		worker.config = ""
	}
	var output strings.Builder
	worker.out = &output
	if err := worker.lifecycle(ctx, "recycle", params); err != nil {
		done <- "重启失败：" + err.Error()
		return
	}
	done <- "重启完成：" + strings.TrimSpace(output.String())
}
