package tmux

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestRoleWindowsAndDraft(t *testing.T) {
	root := os.Getenv("AGT_TMUX_TEST_ROOT")
	if root == "" {
		t.Fatal("set AGT_TMUX_TEST_ROOT to the dedicated spike directory")
	}
	dir, err := os.MkdirTemp(root, "t-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	manager, err := New(filepath.Join(dir, "s"), dir, dir)
	if err != nil {
		t.Fatal(err)
	}
	manager.configFile = "/dev/null"
	t.Cleanup(func() { _, _ = manager.run(context.Background(), "kill-server") })
	if _, err = manager.Lookup(ctx, "review"); !errors.Is(err, ErrMissing) {
		t.Fatalf("missing: %v", err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	launch := func(role, client, mode string) Binding {
		t.Helper()
		b, err := manager.Ensure(ctx, role, self, "-test.run=TestPaneProcess", "--", "--fake", client, mode, dir)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	review := launch("review", "claude", "claude-status")
	observe := launch("observe", "agy", "auto-repaint")
	if review.Pane == observe.Pane || review.Window == observe.Window {
		t.Fatalf("duplicate binding %+v %+v", review, observe)
	}
	reopened, err := New(filepath.Join(dir, "s"), dir, dir)
	if err != nil {
		t.Fatal(err)
	}
	reconnect, err := reopened.Ensure(ctx, "review", self, "--unused-if-alive")
	if err != nil || reconnect != review {
		t.Fatalf("reconnect: %+v %v", reconnect, err)
	}
	if err := manager.Select(ctx, "observe"); err != nil {
		t.Fatal(err)
	}
	active, err := manager.run(ctx, "list-windows", "-t", "="+session, "-F", "#{window_id} #{window_active}")
	if err != nil || !strings.Contains(active, observe.Window+" 1") {
		t.Fatalf("select: %q %v", active, err)
	}
	wait := func(check func() bool) {
		t.Helper()
		until := time.Now().Add(2 * time.Second)
		for time.Now().Before(until) {
			if check() {
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatal("pane fixture wait timed out")
	}
	if _, err := exec.LookPath("script"); err == nil {
		t.Setenv("AGT_ATTACH_TEST_SOCKET", filepath.Join(dir, "s"))
		t.Setenv("AGT_ATTACH_TEST_CWD", dir)
		t.Setenv("TERM", "xterm")
		attach := exec.CommandContext(ctx, "script", "-q", "-e", "-c",
			shellQuote(self)+" -test.run=TestAttachProcess", "/dev/null")
		attach.Stdout, attach.Stderr = io.Discard, io.Discard
		input, err := attach.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		defer input.Close()
		if err := attach.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = attach.Process.Kill(); _, _ = attach.Process.Wait() }()
		wait(func() bool {
			clients, err := manager.run(ctx, "list-clients", "-F", "#{client_session}:#{window_id}")
			return err == nil && strings.Contains(clients, "agt:"+review.Window)
		})
		if _, err := manager.run(ctx, "detach-client", "-s", "="+session); err != nil {
			t.Fatal(err)
		}
		if err := attach.Wait(); err != nil {
			t.Fatal(err)
		}
	}
	checkScreen := func(role, client, state string) {
		t.Helper()
		wait(func() bool {
			b, err := manager.Lookup(ctx, role)
			if err != nil {
				return false
			}
			s, err := manager.snapshot(ctx, role, b)
			if err != nil {
				return false
			}
			found, _ := composer(s, client)
			return found == state
		})
	}
	checkScreen("review", "claude", "empty")
	checkScreen("observe", "agy", "empty")
	if _, err := manager.run(ctx, "send-keys", "-t", review.Pane, "-l", "--", "Human draft"); err != nil {
		t.Fatal(err)
	}
	checkScreen("review", "claude", ReminderDraft)
	result, err := manager.Remind(ctx, "review", "claude")
	if err != nil || result != ReminderDraft {
		t.Fatalf("draft: %v %s", err, result)
	}
	view, err := manager.run(ctx, "capture-pane", "-p", "-t", review.Pane)
	if err != nil || !strings.Contains(view, "Human draft") || strings.Contains(view, reminder) {
		t.Fatalf("draft changed: %q %v", view, err)
	}
	result, err = manager.Remind(ctx, "observe", "agy")
	if err != nil || result != ReminderSent {
		t.Fatalf("send: %v %s", err, result)
	}
	wait(func() bool {
		body, err := os.ReadFile(filepath.Join(dir, "agy.input"))
		return err == nil && string(body) == reminder+"\n"
	})
	race := launch("ambiguous", "claude", "mutate")
	checkScreen("ambiguous", "claude", "empty")
	result, err = manager.Remind(ctx, "ambiguous", "claude")
	if err != nil || result != ReminderAmbiguous {
		t.Fatalf("draft race: %v %s", err, result)
	}
	view, err = manager.run(ctx, "capture-pane", "-p", "-t", race.Pane)
	if err != nil || !strings.Contains(view, "user edit") {
		t.Fatalf("draft race was erased: %q %v", view, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "claude.input")); !os.IsNotExist(err) {
		t.Fatalf("unexpected Enter")
	}
	launch("ready", "claude", "claude-status")
	checkScreen("ready", "claude", "empty")
	result, err = manager.Remind(ctx, "ready", "claude")
	if err != nil || result != ReminderSent {
		t.Fatalf("send with Claude native spacing/status: %v %s", err, result)
	}
	wait(func() bool {
		body, err := os.ReadFile(filepath.Join(dir, "claude.input"))
		return err == nil && string(body) == reminder+"\n"
	})
	if _, err := manager.run(ctx, "send-keys", "-t", observe.Pane, "C-d"); err != nil {
		t.Fatal(err)
	}
	wait(func() bool { dead, e := manager.Lookup(ctx, "observe"); return e == nil && dead.Dead })
	ok, err := manager.Alive(ctx, "observe")
	if err != nil || ok {
		t.Fatalf("dead: %v %v", ok, err)
	}
	restarted := launch("observe", "agy", "normal")
	if restarted.Pane != observe.Pane || restarted.Dead || restarted.PID == observe.PID {
		t.Fatalf("respawn: %+v", restarted)
	}
}

func TestAttachProcess(t *testing.T) {
	socket := os.Getenv("AGT_ATTACH_TEST_SOCKET")
	if socket == "" {
		return
	}
	manager, err := New(socket, os.Getenv("AGT_ATTACH_TEST_CWD"), os.Getenv("AGT_ATTACH_TEST_CWD"))
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.Attach(context.Background(), "review", os.Stdin, os.Stdout, os.Stderr); err != nil {
		t.Fatal(err)
	}
}

func TestPaneProcess(t *testing.T) {
	idx := -1
	for i, v := range os.Args {
		if v == "--fake" {
			idx = i
			break
		}
	}
	if idx < 0 {
		return
	}
	client, mode, dir := os.Args[idx+1], os.Args[idx+2], os.Args[idx+3]
	stty := exec.Command("stty", "raw", "-echo")
	stty.Stdin = os.Stdin
	if err := stty.Run(); err != nil {
		t.Fatal(err)
	}
	glyph := ">"
	if client == "claude" {
		glyph = "❯"
	}
	line := "──────────────"
	state := ""
	render := func() {
		header, footer, display := "history", "? for shortcuts", state
		if mode == "auto-repaint" {
			if state == "" {
				display = agyAutoPlaceholder
				footer = "? for shortcuts                                      auto\x1b[2m · Gemini 4 Neon · high"
			} else {
				header, footer = "history repainted", "footer repainted"
			}
		}
		separator := " "
		if mode == "claude-status" {
			separator = "\u00a0"
			footer = "  AGT context 9.0%\r\n  ⏵⏵ auto mode on (shift+tab to cycle)"
			if state == "" {
				display = claudeReverseCursor
			}
		}
		rows := []string{glyph + separator + display}
		columns, known := reminderColumns(state)
		if !known {
			t.Fatalf("unsupported fixture input %q", state)
		}
		column := 2 + columns
		if columns > 78 {
			rows = wrappedFixture(glyph+separator, state, 78)
			lastColumns, _ := reminderColumns(strings.TrimPrefix(rows[len(rows)-1], "  "))
			column = 2 + lastColumns
		}
		if mode == "claude-status" && len(state) > 0 {
			rows[len(rows)-1] += claudeReverseCursor
		}
		_, _ = fmt.Fprintf(os.Stdout, "\x1b[2J\x1b[H%s\r\n%s\r\n%s\r\n%s\r\n%s\x1b[%d;%dH",
			header, line, strings.Join(rows, "\r\n"), line, footer, 2+len(rows), 1+column)

	}
	render()
	for {
		var buf [64]byte
		n, err := os.Stdin.Read(buf[:])
		if err != nil {
			return
		}
		for i, value := range buf[:n] {
			switch value {
			case 4:
				return
			case '\r', '\n':
				f, err := os.OpenFile(filepath.Join(dir, client+".input"), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
				if err != nil {
					t.Fatal(err)
				}
				_, _ = fmt.Fprintln(f, state)
				_ = f.Close()
				state = ""
			default:
				state += string(buf[i : i+1])
			}
		}
		if !utf8.ValidString(state) {
			continue
		}
		if mode == "mutate" && len(state) >= len(reminder) {
			state += " user edit"
		}
		render()
	}
}

func TestClaudeComposerNativeSpacingAndStatus(t *testing.T) {
	// Rows and geometry from spike/e2e-phase1/logs/claude-composer-{ansi,geometry}.txt.
	// The observed nonempty line has no retained styling and must be left alone.
	lines := make([]string, 25)
	lines[19] = strings.Repeat("─", 80)
	lines[21] = lines[19]
	lines[22] = "  AGT context 9.0%"
	lines[23] = "  ⏵⏵ auto mode on (shift+tab to cycle)"

	for _, tc := range []struct {
		name, input, footer, wantState, wantText string
	}{
		{"captured input", "Reply READY.", lines[23], ReminderDraft, "Reply READY."},
		{"empty", "", lines[23], "empty", ""},
		{"dim placeholder", "\x1b[2mReply READY.\x1b[0m", lines[23], "empty", ""},
		{"busy footer", "", "  ⏵⏵ auto mode on · esc to interrupt", ReminderAmbiguous, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lines[20] = "❯\u00a0" + tc.input
			lines[23] = tc.footer
			s := screen{x: 2, y: 20, width: 80, raw: strings.Join(lines, "\n")}
			state, text := composer(s, "claude")
			if state != tc.wantState || text != tc.wantText {
				t.Fatalf("composer = (%q, %q), want (%q, %q)", state, text, tc.wantState, tc.wantText)
			}
		})
	}
}

func TestR2EmptyComposerCaptures(t *testing.T) {
	for _, test := range []struct {
		name, client, line, status, footer, state string
		x                                         int
	}{
		{"Claude reverse cursor", "claude", "❯\u00a0\x1b[7m \x1b[0m", "  AGT context 4.0%", "  ⏵⏵ auto mode on (shift+tab to cycle)", "empty", 2},
		{"Claude unstyled space", "claude", "❯\u00a0 ", "  AGT context 4.0%", "  ⏵⏵ auto mode on (shift+tab to cycle)", ReminderDraft, 2},
		{"Claude reverse cursor before draft", "claude", "❯\u00a0\x1b[7m \x1b[0mdraft", "  AGT context 4.0%", "  ⏵⏵ auto mode on (shift+tab to cycle)", ReminderDraft, 2},
		{"AGY native Auto placeholder", "agy", "> " + agyAutoPlaceholder, "", "? for shortcuts                                      auto\x1b[2m · Gemini 4 Neon · high", "empty", 2},
		{"AGY draft otherwise like Auto", "agy", "> " + agyAutoPlaceholder + "!", "", "? for shortcuts                                      auto\x1b[2m · Gemini 4 Neon · high", ReminderDraft, 2},
		{"AGY text in different mode", "agy", "> " + agyAutoPlaceholder, "", "? for shortcuts                                      normal\x1b[2m · Gemini 4 Neon · high", ReminderDraft, 2},
		{"AGY moved cursor", "agy", "> " + agyAutoPlaceholder, "", "? for shortcuts                                      auto\x1b[2m · Gemini 4 Neon · high", ReminderDraft, 3},
	} {
		t.Run(test.name, func(t *testing.T) {
			// Composer rows and cursor geometry from e2e-phase1/r2/logs/auto-{1,2}-ansi.txt.
			lines := make([]string, 24)
			lines[12], lines[13], lines[14] = strings.Repeat("─", 80), test.line, strings.Repeat("─", 80)
			lines[15] = test.footer
			if test.status != "" {
				lines[15], lines[16] = test.status, test.footer
			}
			status, _ := composer(screen{x: test.x, y: 13, width: 80, raw: strings.Join(lines, "\n")}, test.client)
			if status != test.state {
				t.Fatalf("composer=%s want %s", status, test.state)
			}
		})
	}
}

func wrappedFixture(prefix, input string, width int) []string {
	var rows []string
	for {
		columns, known := reminderColumns(input)
		if !known {
			panic("unsupported wrapped fixture input")
		}
		if columns <= width {
			return append(rows, prefix+input)
		}
		end, lastSpace, used := 0, -1, 0
		for index, r := range input {
			columns, _ := reminderColumns(string(r))
			if used+columns > width {
				break
			}
			used += columns
			end = index + utf8.RuneLen(r)
			if r == ' ' {
				lastSpace = index
			}
		}
		if lastSpace > 0 {
			end = lastSpace
		}
		rows = append(rows, prefix+input[:end])
		input = strings.TrimPrefix(input[end:], " ")
		prefix = "  "
	}
}

func TestFixedDraftWrappedComposer(t *testing.T) {
	const width = 42
	divider := strings.Repeat("─", width)
	for _, client := range []string{"agy", "claude"} {
		prompt := "> "
		if client == "claude" {
			prompt = "❯\u00a0"
		}
		rows := wrappedFixture(prompt, reminder, width-2)
		last := rows[len(rows)-1]
		if len(rows) > 1 {
			last = strings.TrimPrefix(last, "  ")
		} else {
			last = strings.TrimPrefix(last, prompt)
		}
		end, _ := reminderColumns(last)
		end += 2
		if client == "claude" {
			rows[len(rows)-1] += claudeReverseCursor
		}
		raw := strings.Join(append(append([]string{divider}, rows...), divider, "footer"), "\n")
		good := screen{raw: raw, x: end, y: len(rows), width: width}
		if ok, _ := fixedDraft(good, client, reminder); !ok {
			t.Fatalf("%s: failed exact wrapped reminder: %q", client, raw)
		}
		bad := good
		bad.raw = strings.Replace(raw, "inbox_list", "inbox_lXst", 1)
		if ok, _ := fixedDraft(bad, client, reminder); ok {
			t.Fatalf("%s: accepted changed draft", client)
		}
		bad = good
		bad.x--
		if ok, _ := fixedDraft(bad, client, reminder); ok {
			t.Fatalf("%s: accepted displaced cursor", client)
		}
		bad = good
		// An early newline is extra input, even when every word is present.
		bad.raw = strings.Replace(raw, "inbox_list", "inbox_\n  list", 1)
		bad.y++
		if ok, _ := fixedDraft(bad, client, reminder); ok {
			t.Fatalf("%s: accepted early draft line break", client)
		}
	}
}

func TestClaudeNativeTryPlaceholders(t *testing.T) {
	// Exact composer text from r4/logs/claude-placeholder-raw.txt and r5
	// logs/native-1-after-draft-removal.txt, claude-gen2-frame-*.txt, and native-1-draft-before.txt.
	frame := strings.Repeat("─", 80)
	for _, tc := range []struct {
		name, input, footer string
		x, y                int
		want                string
	}{
		{"r4 native placeholder", `Try "edit <filepath> to…"`, "  ⏵⏵ auto mode on (shift+tab to cycle)", 2, 20, "empty"},
		{"r5 gen1 native placeholder", `Try "how does <filepath> work?"`, "  ⏵⏵ auto mode on (shift+tab to cycle)", 2, 21, "empty"},
		{"r5 gen2 native placeholder", `Try "how do I log an error?"`, "  ⏵⏵ auto mode on (shift+tab to cycle)", 2, 21, "empty"},
		{"r5 actual draft", "AGT_R5_DRAFT_1", "  ⏵⏵ auto mode on (shift+tab to cycle)", 2, 21, ReminderDraft},
		{"partial Try draft", "Try this", "  ⏵⏵ auto mode on (shift+tab to cycle)", 2, 21, ReminderDraft},
		{"moved cursor", `Try "edit <filepath> to…"`, "  ⏵⏵ auto mode on (shift+tab to cycle)", 3, 20, ReminderDraft},
		{"busy footer", `Try "edit <filepath> to…"`, "  ⏵⏵ auto mode on · esc to interrupt", 2, 20, ReminderAmbiguous},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lines := make([]string, tc.y+4)
			lines[tc.y-1], lines[tc.y], lines[tc.y+1], lines[tc.y+2], lines[tc.y+3] = frame, "❯\u00a0"+tc.input, frame, "  AGT context unknown", tc.footer
			state, _ := composer(screen{x: tc.x, y: tc.y, width: 80, raw: strings.Join(lines, "\n")}, "claude")
			if state != tc.want {
				t.Fatalf("composer=%s want %s", state, tc.want)
			}
		})
	}
}

func TestR4RepaintDoesNotInvalidatePaneOwnership(t *testing.T) {
	b := Binding{Session: "agt", Window: "@2", Pane: "%2", PID: "999", Generation: "1/2/1"}
	before := "%2 @2 999 0 0 0 2 13 80"
	after := "%2 @2 999 0 0 0 41 16 80"
	if _, err := decodedSnapshot(b, b, before, after, ""); !errors.Is(err, errScreenChanging) || errors.Is(err, ErrAmbiguous) {
		t.Fatalf("cursor repaint was reported as lost ownership: %v", err)
	}
	s, err := decodedSnapshot(b, b, after, after, "")
	if err != nil || s.x != 41 || s.y != 16 || s.width != 80 {
		t.Fatalf("stable single pane rejected: %+v %v", s, err)
	}
	unowned := b
	unowned.PID = "1000"
	if _, err := decodedSnapshot(b, unowned, before, after, ""); !errors.Is(err, ErrAmbiguous) {
		t.Fatalf("replacement pane was accepted during repaint: %v", err)
	}
	blocked := "%2 @2 999 1 0 0 2 13 80"
	if _, err := decodedSnapshot(b, b, blocked, blocked, ""); !errors.Is(err, errScreenUnavailable) {
		t.Fatalf("copy mode was treated as an interactive input pane: %v", err)
	}
}

func TestR4AGY80ColumnReminder(t *testing.T) {
	frame := strings.Repeat("─", 80)
	// The current shared reminder fits in the captured native 80-column prompt.
	columns, known := reminderColumns(reminder)
	if !known || columns+2 > 78 {
		t.Fatal("fixed reminder must leave room for the cursor")
	}
	s := screen{x: columns + 2, y: 1, width: 80, raw: strings.Join([]string{frame, "> " + reminder, frame, "                                                     auto\x1b[2m · Gemini 4 Neon · high"}, "\n")}
	if ok, _ := fixedDraft(s, "agy", reminder); !ok {
		t.Fatal("80-column reminder did not match")
	}
	// r4/logs/reminder-2-3.txt shows a diagnostic interleaved with the prompt.
	s.x, s.y = 41, 4
	s.raw = strings.Join([]string{frame,
		"> Uagt reminder: role pane binding is ambiguous",
		"───────────────────────────────────────────────se inbox_list and inbox_ack. Clai",
		"m tasks with task_claim and follow the               auto\x1b[2m · Gemini 4 Neon · high",
		"\x1b[0m  message. Use task_deliver with evidence and linked message_id, then",
		"  task_close. If blocked, use task_block.", frame}, "\n")
	if ok, _ := fixedDraft(s, "agy", reminder); ok {
		t.Fatal("accepted the interleaved r4 capture")
	}
}

func TestAGYStartupReadyFromNativePane(t *testing.T) {
	// Visible rows in r3/logs/role-2-last.txt. The empty Auto composer has its
	// cursor at the editable column even though it displays the mode text.
	divider := strings.Repeat("─", 80)
	original := []string{
		"",
		"      ▄▀▀▄        Antigravity CLI 1.5.25",
		"     ▀▀▀▀▀▀       [redacted] (Google AI Ultra)",
		"    ▀▀▀▀▀▀▀▀      Gemini 4 Neon (High)",
		"   ▄▀▀    ▀▀▄     ~/codes/project/agent/tools/spike/e2e-phase1/r3/work",
		"  ▄▀▀      ▀▀▄",
		"",
		"",
		" ┃ Auto is now the default agent mode",
		" ┃ Press Shift+Tab to switch agent modes, or change Agent Mode in /config.",
		" ┃ esc to dismiss",
		divider,
		"> Auto mode: edits & safe commands auto-approved (shift+tab to cycle)",
		divider,
		"? for shortcuts                                      auto · Gemini 4 Neon · high",
	}
	for _, tc := range []struct {
		name, banner, input, footer string
		x                           int
		want, resume                bool
	}{
		{"native default Auto", original[1], original[12], original[14], 2, true, false},
		{"unsubmitted draft", original[1], "> draft", original[14], 2, false, false},
		{"cursor moved", original[1], original[12], original[14], 3, false, false},
		{"missing native banner", "", original[12], original[14], 2, false, false},
		{"blocking menu", original[1], original[12], "Trust this workspace? [y/N]", 2, false, false},
		{"resume history hides banner", "", original[12], original[14], 2, true, true},
		{"resume unsubmitted draft", "", "> draft", original[14], 2, false, true},
		{"resume blocking menu", "", original[12], "Trust this workspace? [y/N]", 2, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows := append([]string(nil), original...)
			rows[1], rows[12], rows[14] = tc.banner, tc.input, tc.footer
			got := agyStartupReady(screen{x: tc.x, y: 12, width: 80, raw: strings.Join(rows, "\n")}, tc.resume)
			if got != tc.want {
				t.Fatalf("startup readiness = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestCommandUsesCLocale(t *testing.T) {
	t.Setenv("LC_ALL", "zh_CN.UTF-8")
	t.Setenv("TMUX", "inherited")
	t.Setenv("TMUX_PANE", "%9")
	cmd := (&Manager{}).command(context.Background(), "has-session")
	if len(cmd.Args) < 2 || cmd.Args[1] != "-u" {
		t.Fatalf("tmux must retain UTF-8 format output under LC_ALL=C: %v", cmd.Args)
	}
	var locales []string
	for _, env := range cmd.Env {
		if strings.HasPrefix(env, "LC_ALL=") {
			locales = append(locales, env)
		}
		if strings.HasPrefix(env, "TMUX=") || strings.HasPrefix(env, "TMUX_PANE=") {
			t.Fatalf("inherited tmux binding: %s", env)
		}
	}
	if len(locales) != 1 || locales[0] != "LC_ALL=C" {
		t.Fatalf("locale = %v, want only LC_ALL=C", locales)
	}
}
