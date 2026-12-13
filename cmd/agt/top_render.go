package main

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"strings"
	"unicode"

	"agent-teams/internal/adapter"
	"agent-teams/internal/hub"
	"golang.org/x/sys/unix"
)

type topScreen struct {
	out   io.Writer
	width int
	color bool
}

func topWidth(file *os.File) int {
	size, err := unix.IoctlGetWinsize(int(file.Fd()), unix.TIOCGWINSZ)
	if err != nil || size.Col == 0 {
		return 100
	}
	return int(size.Col)
}

func topColor(interactive bool) bool {
	_, disabled := os.LookupEnv("NO_COLOR")
	return interactive && !disabled
}

// Measure plain cells before adding escape sequences. Ambiguous box and block
// characters occupy one cell in the tmux grid.
func cellWidth(r rune) int {
	switch {
	case r >= 0xff61 && r <= 0xff9f:
		return 1
	case unicode.In(r, unicode.Mn, unicode.Me, unicode.Cf):
		return 0
	case unicode.In(r, unicode.Han, unicode.Hangul, unicode.Hiragana, unicode.Katakana),
		r >= 0x3000 && r <= 0x303f, r >= 0xff01 && r <= 0xff60, r >= 0xffe0 && r <= 0xffe6,
		r >= 0x1f300 && r <= 0x1faff:
		return 2
	}
	return 1
}

func topCell(text string, width int) string {
	return fitCell(text, width, " ")
}

func fitCell(text string, width int, pad string) string {
	if width <= 0 {
		return ""
	}
	n, cut, used := 0, 0, 0
	for i, r := range text {
		if n < width {
			cut, used = i, n
		}
		n += cellWidth(r)
		if n > width {
			return text[:cut] + "…" + strings.Repeat(pad, width-used-1)
		}
	}
	return text + strings.Repeat(pad, width-n)
}

const (
	cyan          = "96"
	green         = "92"
	yellow        = "93"
	red           = "91"
	muted         = "90"
	selectedStyle = "1;44"
)

func (s topScreen) paint(style, text string) string {
	if !s.color || style == "" {
		return text
	}
	return "\x1b[" + style + "m" + text + "\x1b[0m"
}

func (s topScreen) start(title string) {
	label := fitCell("─ "+title+" ", s.width-2, "─")
	fmt.Fprintln(s.out, s.paint(cyan, "╭"+label+"╮"))
}

func (s topScreen) end() {
	fmt.Fprintln(s.out, s.paint(cyan, "╰"+strings.Repeat("─", s.width-2)+"╯"))
}

func (s topScreen) row(cells string) {
	fmt.Fprintln(s.out, s.paint(cyan, "│ ")+cells+s.paint(cyan, " │"))
}

// The plain and framed views share all task, discussion and pending text.
func (s topScreen) section(title string, body *strings.Builder) {
	s.start(title)
	for _, line := range strings.Split(strings.TrimSuffix(body.String(), "\n"), "\n") {
		style := ""
		if strings.HasPrefix(line, "> ") {
			line = "▸ " + line[2:]
			style = selectedStyle
		}
		s.row(s.paint(style, topCell(terminalText(line), s.width-4)))
	}
	s.end()
	body.Reset()
}

func topStatus(status string) (string, string) {
	switch status {
	case "idle":
		return "● idle", green
	case "busy":
		return "● busy", cyan
	case "待命":
		return "● 待命", muted
	case "待同步", "unknown":
		return "○ " + status, yellow
	case "已退出", "offline":
		return "✕ " + status, red
	default:
		return "● " + terminalText(status), yellow
	}
}

func topContext(sample *adapter.ContextSample) (string, string) {
	text, percent := contextUsage(sample)
	if percent < 0 {
		return text, "37"
	}
	style := green
	if percent >= 80 {
		style = red
	} else if percent >= 60 {
		style = yellow
	}
	filled := min(8, max(0, int(math.Round(percent*8/100))))
	return strings.Repeat("█", filled) + strings.Repeat("░", 8-filled) + " " + text, style
}

func (s topScreen) roleTable(d hub.Dashboard, roles map[int64]overviewRole, names map[int64]string, selected int64) {
	s.start("角色")
	space := s.width - 4
	name := min(20, max(6, space/8))
	const fixed = 4 + 12 + 25 + 5 // index, status, context and column gaps
	engine := min(32, max(10, space-name-fixed-24))
	dynamic := space - name - fixed - engine
	widths := [6]int{4, name, engine, 12, 25, space}
	render := func(values, styles [6]string, active bool) {
		var line strings.Builder
		remaining := space
		for i, value := range values {
			if remaining == 0 {
				break
			}
			width := min(remaining, widths[i])
			cell := topCell(value, width)
			remaining -= width
			if remaining > 0 {
				cell += " "
				remaining--
			}
			style := styles[i]
			if active {
				style = selectedStyle + ";" + style
			}
			line.WriteString(s.paint(style, cell))
		}
		s.row(line.String())
	}
	render([6]string{"#", "角色", "引擎与模型", "状态", "上下文", "动态"}, [6]string{cyan, cyan, cyan, cyan, cyan, cyan}, false)
	for i, entry := range d.Roles {
		id := entry.Role.ID
		cli, status, activity := overviewRoleCells(entry, roles[id], d.Tasks, dynamic)
		status, statusColor := topStatus(status)
		usage, usageColor := topContext(entry.Context)
		marker := " "
		if id == selected {
			marker = "▸"
		}
		render([6]string{fmt.Sprintf("%s %d", marker, i+1), names[id], cli, status, usage, strings.TrimSpace(activity)}, [6]string{cyan, "97", "37", statusColor, usageColor, "37"}, id == selected)
	}
	s.end()
}

func (s topScreen) shortcuts(text string) {
	parts := strings.Split(topCell(text, s.width), " · ")
	for i, part := range parts {
		key, label, found := strings.Cut(part, " ")
		parts[i] = s.paint("1;96", key)
		if found {
			parts[i] += " " + label
		}
	}
	fmt.Fprintln(s.out, strings.Join(parts, s.paint(muted, " · ")))
}

func (s topScreen) draw(d hub.Dashboard, roles map[int64]overviewRole, state overviewState, offline error) {
	if s.width < 4 {
		return
	}
	bar := func(text, style string) { fmt.Fprintln(s.out, s.paint(style, topCell(terminalText(text), s.width))) }
	tabs := "▸ 角色   任务"
	if state.tasks {
		tabs = "  角色 ▸ 任务"
	}
	bar(fmt.Sprintf(" AGT  /  %s    %s    seq=%d", d.Workspace.Key, tabs, d.Seq), "1;96")
	if offline != nil {
		bar(" Hub 离线 · "+offline.Error(), red)
	}
	if state.notice != "" {
		style := yellow
		if strings.HasPrefix(state.notice, "重启完成") {
			style = green
		}
		if strings.HasPrefix(state.notice, "重启失败") {
			style = red
		}
		bar(" "+state.notice, "1;"+style)
	}
	names := overviewRoleNames(d)
	var body strings.Builder
	a := app{out: &body}
	if state.tasks {
		tasks := overviewTasks(d, state.filterRole)
		title := "任务"
		if state.filterRole != 0 {
			title += " · 相关角色：" + overviewRoleName(names, state.filterRole)
		}
		a.showTaskRows(tasks, names, state.task, false)
		s.section(title, &body)
		if task, ok := overviewTask(tasks, state.task); state.taskDetail && ok {
			var handoff taskDescription
			_ = json.Unmarshal(task.Handoff, &handoff)
			a.showTaskDetail(task, handoff)
			s.section(fmt.Sprintf("任务详情 · #%d", task.ID), &body)
		}
		s.shortcuts("Tab 角色 · j/k 选择 · Enter 打开负责人/验收人 · d 详情 · t 全部 · q 退出")
		return
	}
	s.roleTable(d, roles, names, state.role)
	if i := overviewRoleIndex(d, state.role); state.roleDetail && i >= 0 {
		role := d.Roles[i].Role
		fmt.Fprintf(&body, "#%d · 代次 %d · %s", role.ID, role.CurrentGeneration, terminalText(role.Duties))
		s.section("角色详情 · "+names[role.ID], &body)
	}
	if len(d.Discussions) > 0 {
		a.showOverviewDiscussions(d)
		s.section("进行中讨论", &body)
	}
	a.showOverviewPending(d, roles, names, state.roleDetail)
	s.section("待您处理", &body)
	a.showRecentActivity(d.RecentActivity)
	s.section("最近动态", &body)
	s.shortcuts("Tab 任务 · j/k 选择 · Enter 打开 · r 重启 · R 续会话 · d 详情 · t 相关 · q 退出 · 1–9 跳转")
}
