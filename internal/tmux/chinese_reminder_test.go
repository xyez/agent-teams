package tmux

import (
	"agent-teams/internal/adapter"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const chineseReminderFixture = adapter.FixedReminder

func TestChineseFixedDraftUsesDisplayColumns(t *testing.T) {
	frame := strings.Repeat("─", 80)
	// Known ASCII is one column; the reminder's Han/fullwidth punctuation is two.
	const columns = 67
	for _, client := range []string{"agy", "claude"} {
		prompt := "> "
		if client == "claude" {
			prompt = "❯\u00a0"
		}
		sample := screen{raw: strings.Join([]string{frame, prompt + chineseReminderFixture, frame, "footer"}, "\n"), x: columns + 2, y: 1, width: 80}
		if complete, _ := fixedDraft(sample, client, chineseReminderFixture); !complete {
			t.Fatalf("%s rejected a valid 69-column reminder", client)
		}
	}
}

func TestChineseReminderInIsolatedNativeComposer(t *testing.T) {
	for _, client := range []string{"claude", "agy"} {
		t.Run(client, func(t *testing.T) {
			dir := t.TempDir()
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			manager, err := New(filepath.Join(dir, "socket"), dir, dir)
			if err != nil {
				t.Fatal(err)
			}
			manager.configFile = "/dev/null"
			t.Cleanup(func() { _, _ = manager.run(context.Background(), "kill-server") })
			self, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			mode := "claude-status"
			if client == "agy" {
				mode = "auto-repaint"
			}
			binding, err := manager.Ensure(ctx, "chinese", self, "-test.run=^TestPaneProcess$", "--", "--fake", client, mode, dir)
			if err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(2 * time.Second)
			for {
				sample, err := manager.snapshot(ctx, "chinese", binding)
				if err == nil {
					if state, _ := composer(sample, client); state == "empty" {
						break
					}
				}
				if time.Now().After(deadline) {
					t.Fatal("isolated composer did not become ready")
				}
				time.Sleep(15 * time.Millisecond)
			}
			result, err := manager.remind(ctx, "chinese", client, chineseReminderFixture, false)
			if err != nil || result != ReminderSent {
				t.Fatalf("Chinese reminder not sent: state=%s err=%v", result, err)
			}
			deadline = time.Now().Add(time.Second)
			for {
				input, err := os.ReadFile(filepath.Join(dir, client+".input"))
				if err == nil && string(input) == chineseReminderFixture+"\n" {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("wrong UTF8 input %q err=%v", input, err)
				}
				time.Sleep(10 * time.Millisecond)
			}
		})
	}
}

func TestChineseFixedDraftAllowsWideRuneAtOneColumnBoundary(t *testing.T) {
	// The existing composer boundary is width-2. A two-column rune cannot
	// occupy the single remaining column when the previous cursor is width-3.
	const width = 39
	before := "中文回复；先inbox_list/inbox_ack；"
	after := "任务交单，纯通知用inbox_act消单。"
	frame := strings.Repeat("─", width)
	sample := screen{raw: strings.Join([]string{frame, "> " + before, "  " + after, frame, "footer"}, "\n"), x: 35, y: 2, width: width}
	if complete, _ := fixedDraft(sample, "agy", chineseReminderFixture); !complete {
		t.Fatal("natural wide-rune wrap was rejected")
	}
}

func TestChineseFixedReminderPreservesDraftProtection(t *testing.T) {
	for _, required := range []string{"中文回复", "先inbox_list/inbox_ack", "任务交单", "纯通知", "inbox_act"} {
		if !strings.Contains(adapter.FixedReminder, required) {
			t.Fatalf("shared reminder missing %q: %q", required, adapter.FixedReminder)
		}
	}
	columns, known := reminderColumns(reminder)
	if !known || columns != 67 || columns+2 > 78 || strings.Contains(reminder, "\n") {
		t.Fatalf("reminder columns=%d known=%v", columns, known)
	}
	frame := strings.Repeat("─", 80)
	valid := screen{raw: strings.Join([]string{frame, "> " + reminder, frame, "footer"}, "\n"), x: 69, y: 1, width: 80}
	for _, kind := range []string{"changed", "cursor", "unsupported"} {
		sample := valid
		switch kind {
		case "changed":
			sample.raw = strings.Replace(sample.raw, "中文回复", "中文回夏", 1)
		case "cursor":
			sample.x--
		case "unsupported":
			sample.raw = strings.Replace(sample.raw, "中文回复", "中文🙂", 1)
		}
		if complete, _ := fixedDraft(sample, "agy", reminder); complete {
			t.Fatalf("accepted %s draft", kind)
		}
	}
	// Here the next two-column punctuation still fits at the existing composer
	// boundary, so the extra physical line cannot be a natural wide-rune wrap.
	before := "中文回复；先inbox_list/inbox_ack"
	after := "；任务交单，纯通知用inbox_act消单。"
	frame = strings.Repeat("─", 38)
	early := screen{raw: strings.Join([]string{frame, "> " + before, "  " + after, frame, "footer"}, "\n"), x: 37, y: 2, width: 38}
	if complete, _ := fixedDraft(early, "agy", reminder); complete {
		t.Fatal("accepted early wide-rune line break")
	}
}

func TestAsciiAdoptedReminderRetainsSoftWrapProtection(t *testing.T) {
	const width = 42
	frame := strings.Repeat("─", width)
	rows := wrappedFixture("> ", adoptedReminder, width-2)
	sample := screen{raw: strings.Join(append(append([]string{frame}, rows...), frame, "footer"), "\n"), x: len(rows[len(rows)-1]), y: len(rows), width: width}
	if complete, _ := fixedDraft(sample, "agy", adoptedReminder); !complete {
		t.Fatal("ASCII adopted reminder wrap rejected")
	}
	sample.raw = strings.Replace(sample.raw, "Run agt", "Run\n  agt", 1)
	sample.y++
	if complete, _ := fixedDraft(sample, "agy", adoptedReminder); complete {
		t.Fatal("accepted early ASCII draft line break")
	}
}
