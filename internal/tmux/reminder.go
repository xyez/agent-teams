package tmux

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"agent-teams/internal/adapter"
)

const (
	ReminderSent      = "sent"
	ReminderDraft     = "draft"
	ReminderAmbiguous = "ambiguous"
)

const reminder = adapter.FixedReminder

const claudeReverseCursor = "\x1b[7m \x1b[0m"

var (
	errScreenChanging    = errors.New("pane screen changed during capture")
	errScreenUnavailable = errors.New("pane is not accepting isolated input")
)

const (
	agyAcceptEditsPlaceholder = "Accept-edits mode: file edits auto-approved (shift+tab to cycle)"
	agyAutoPlaceholder        = "Auto mode: edits & safe commands auto-approved (shift+tab to cycle)"
)

var (
	ansiSGR          = regexp.MustCompile("\\x1b\\[[0-9;:]*m")
	divider          = regexp.MustCompile("^─{10,}$")
	agyStartupBanner = regexp.MustCompile(`(^|[[:space:]])Antigravity CLI [0-9]+\.[0-9]+\.[0-9]+[[:space:]]*$`)
	claudeStatusLine = regexp.MustCompile(`^AGT context (unknown|[0-9]+\.[0-9]%)$`)
)

type screen struct {
	binding     Binding
	x, y, width int
	raw         string
}

func (m *Manager) snapshot(ctx context.Context, role string, b Binding) (screen, error) {
	geometry := func() (string, error) {
		return m.run(ctx, "display-message", "-p", "-t", b.Pane, "#{pane_id} #{window_id} #{pane_pid} #{pane_in_mode} #{pane_input_off} #{pane_synchronized} #{cursor_x} #{cursor_y} #{pane_width}")
	}
	before, err := geometry()
	if err != nil {
		return screen{}, err
	}
	body, err := m.run(ctx, "capture-pane", "-p", "-e", "-t", b.Pane)
	if err != nil {
		return screen{}, err
	}
	after, err := geometry()
	if err != nil {
		return screen{}, err
	}
	check, err := m.lookup(ctx, role)
	if err != nil {
		return screen{}, err
	}
	if check.Dead {
		return screen{}, ErrDead
	}
	return decodedSnapshot(b, check, before, after, body)
}

func decodedSnapshot(b, check Binding, before, after, body string) (screen, error) {
	values := strings.Fields(before)
	final := strings.Fields(after)
	if b != check || b.Dead || !ownsGeometry(b, values) || !ownsGeometry(b, final) {
		return screen{}, ErrAmbiguous
	}
	if before != after {
		return screen{}, errScreenChanging
	}
	if values[3] != "0" || values[4] != "0" || values[5] != "0" {
		return screen{}, errScreenUnavailable
	}
	x, xerr := strconv.Atoi(values[6])
	y, yerr := strconv.Atoi(values[7])
	w, werr := strconv.Atoi(values[8])
	if xerr != nil || yerr != nil || werr != nil {
		return screen{}, ErrAmbiguous
	}
	return screen{binding: b, x: x, y: y, width: w, raw: body}, nil
}

func ownsGeometry(b Binding, fields []string) bool {
	return len(fields) == 9 && fields[0] == b.Pane && fields[1] == b.Window && fields[2] == b.PID
}

func (m *Manager) stableSnapshot(ctx context.Context, role string, b Binding, deadline time.Time) (screen, error) {
	for {
		s, err := m.snapshot(ctx, role, b)
		if !errors.Is(err, errScreenChanging) || !time.Now().Before(deadline) {
			return s, err
		}
		select {
		case <-ctx.Done():
			return screen{}, ctx.Err()
		case <-time.After(15 * time.Millisecond):
		}
	}
}

// AGYStartupReady checks the already-owned candidate before generation
// activation. A bare shell prompt or an obscured composer is insufficient.
func (m *Manager) AGYStartupReady(ctx context.Context, role string, b Binding, resume bool) (bool, error) {
	s, err := m.snapshot(ctx, role, b)
	if errors.Is(err, ErrAmbiguous) || errors.Is(err, errScreenChanging) || errors.Is(err, errScreenUnavailable) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return agyStartupReady(s, resume), nil
}

func agyStartupReady(s screen, resume bool) bool {
	state, _ := composer(s, "agy")
	if state != "empty" {
		return false
	}
	// Resumed history may have scrolled the banner out of view. The owned
	// complete empty composer remains necessary in both launch modes.
	if resume {
		return true
	}
	rows := strings.Split(s.raw, "\n")
	for _, line := range rows[:s.y-1] {
		if agyStartupBanner.MatchString(ansiSGR.ReplaceAllString(line, "")) {
			return true
		}
	}
	return false
}

// AGYIdleEvidence observes an owned pane without injecting input.
func (m *Manager) AGYIdleEvidence(ctx context.Context, role string, b Binding) (string, bool) {
	snapshot, err := m.snapshot(ctx, role, b)
	if err != nil {
		return "", false
	}
	return agyIdleEvidence(snapshot)
}

func agyIdleEvidence(s screen) (string, bool) {
	state, _ := composer(s, "agy")
	if state != "empty" {
		return "", false
	}
	rows := strings.Split(s.raw, "\n")
	interrupted := false
	footer := false
	for i := max(0, s.y-3); i < min(len(rows), s.y+6); i++ {
		line := strings.TrimSpace(ansiSGR.ReplaceAllString(rows[i], ""))
		if strings.Contains(strings.ToLower(line), "esc to interrupt") {
			return "", false
		}
		if i < s.y-1 && strings.HasPrefix(line, "⎿") &&
			strings.HasPrefix(strings.TrimSpace(strings.TrimPrefix(line, "⎿")), "Interrupted ·") {
			interrupted = true
		}
		if i == s.y+2 && strings.HasPrefix(line, "? for shortcuts") {
			footer = true
		}
	}
	if !footer {
		return "", false
	}
	return s.raw, interrupted
}

// ClaudeIdleEvidence observes a complete native composer in an exactly owned pane.
func (m *Manager) ClaudeIdleEvidence(ctx context.Context, role string, b Binding) string {
	snapshot, err := m.snapshot(ctx, role, b)
	if err != nil {
		return ""
	}
	return claudeIdleEvidence(snapshot)
}

func claudeIdleEvidence(s screen) string {
	return adoptedIdleEvidence(s, "claude")
}

// AdoptedIdleEvidence reads an exact owned composer without editing the terminal.
func (m *Manager) AdoptedIdleEvidence(ctx context.Context, role string, b Binding, client string) string {
	if !b.Adopted {
		return ""
	}
	snapshot, err := m.snapshot(ctx, role, b)
	if err != nil {
		return ""
	}
	return adoptedIdleEvidence(snapshot, client)
}

func adoptedIdleEvidence(s screen, client string) string {
	if client == "agy" {
		frame, _ := agyIdleEvidence(s)
		return frame
	}
	state, _ := composer(s, client)
	if state == "empty" && !visibleInterruptHint(s) {
		return s.raw
	}
	return ""
}

func visibleInterruptHint(s screen) bool {
	rows := strings.Split(s.raw, "\n")
	for i := max(0, s.y-4); i < min(len(rows), s.y+6); i++ {
		if strings.Contains(strings.ToLower(ansiSGR.ReplaceAllString(rows[i], "")), "esc to interrupt") {
			return true
		}
	}
	return false
}

// composer examines only the input surface. Runtime lifecycle comes from
// native events and is deliberately outside this package.
func composer(s screen, client string) (state, text string) {
	raw := strings.Split(s.raw, "\n")
	if s.y <= 0 || s.y+2 >= len(raw) {
		return ReminderAmbiguous, ""
	}
	plain := func(i int) string { return ansiSGR.ReplaceAllString(raw[i], "") }
	input := plain(s.y)
	text, ok := inputText(input, client)
	if !ok {
		return ReminderAmbiguous, ""
	}
	if !divider.MatchString(strings.TrimSpace(plain(s.y-1))) || !divider.MatchString(strings.TrimSpace(plain(s.y+1))) {
		return ReminderAmbiguous, ""
	}
	// A visible nonempty composer without an unambiguous placeholder is a draft,
	// even if its client hides the footer while editing.
	placeholder := false
	switch client {
	case "claude":
		placeholder = strings.HasPrefix(input, "❯\u00a0") && strings.HasPrefix(text, `Try "`) ||
			text == " " && strings.HasSuffix(raw[s.y], claudeReverseCursor) ||
			text != "" && strings.Contains(raw[s.y], "\x1b[2m"+text)
	case "codex":
		placeholder = text == "Ask Codex to do anything" && strings.Contains(raw[s.y], "\x1b[2m"+text)
	case "agy":
		if text == agyAcceptEditsPlaceholder || text == agyAutoPlaceholder {
			placeholder = strings.Contains(raw[s.y], "\x1b[90m"+text)
		}
		if text == agyAutoPlaceholder {
			mode, _, _ := strings.Cut(plain(s.y+2), "·")
			placeholder = placeholder || strings.HasPrefix(mode, "? for shortcuts") && strings.HasSuffix(strings.TrimSpace(mode), " auto")
		}
	}
	if text != "" && !(placeholder && s.x == 2) {
		return ReminderDraft, text
	}
	if s.x != 2 {
		return ReminderAmbiguous, ""
	}
	footer := strings.TrimSpace(plain(s.y + 2))
	if client == "claude" {
		if claudeStatusLine.MatchString(footer) && s.y+3 < len(raw) {
			footer = strings.TrimSpace(plain(s.y + 3))
		}
		if strings.HasPrefix(footer, "? for shortcuts") ||
			(strings.HasPrefix(footer, "⏵⏵ ") && !strings.Contains(footer, "esc to interrupt")) {
			return "empty", ""
		}
	}
	if client == "codex" && !visibleInterruptHint(s) {
		for i := s.y + 2; i < min(s.y+6, len(raw)); i++ {
			if hint := strings.TrimSpace(plain(i)); strings.HasPrefix(hint, "? for shortcuts") ||
				strings.HasPrefix(hint, "← for agents · ? for shortcuts") {
				return "empty", ""
			}
		}
	}
	if client == "agy" {
		for i := s.y + 2; i < min(s.y+6, len(raw)); i++ {
			if strings.HasPrefix(strings.TrimSpace(plain(i)), "? for shortcuts") {
				return "empty", ""
			}
		}
	}
	return ReminderAmbiguous, ""
}

func inputText(line, client string) (string, bool) {
	switch client {
	case "claude":
		if line == "❯" {
			return "", true
		}
		if text, ok := strings.CutPrefix(line, "❯\u00a0"); ok {
			return text, true
		}
		return strings.CutPrefix(line, "❯ ")
	case "codex":
		if line == "›" {
			return "", true
		}
		return strings.CutPrefix(line, "› ")
	case "agy":
		if line == ">" {
			return "", true
		}
		return strings.CutPrefix(line, "> ")
	default:
		return "", false
	}
}

// reminderColumns only measures the fixed reminders' known character set, not
// arbitrary terminal layout: printable ASCII, Han, and the punctuation we send.
func reminderColumns(text string) (int, bool) {
	columns := 0
	for _, r := range text {
		switch {
		case r >= ' ' && r <= '~':
			columns++
		case unicode.Is(unicode.Han, r) || r == '；' || r == '，' || r == '。':
			columns += 2
		default:
			return 0, false
		}
	}
	return columns, true
}

// fixedDraft recognizes the complete reminder across physical composer rows.
// TUI renderers may indent continuation rows and omit one space at a line break.
func fixedDraft(s screen, client, message string) (complete, prefix bool) {
	rows := strings.Split(s.raw, "\n")
	if s.y < 1 || s.y+1 >= len(rows) || !divider.MatchString(strings.TrimSpace(ansiSGR.ReplaceAllString(rows[s.y+1], ""))) {
		return false, true
	}
	start := s.y
	for start > 0 && !divider.MatchString(strings.TrimSpace(ansiSGR.ReplaceAllString(rows[start-1], ""))) {
		start--
	}
	if start == 0 {
		return false, true
	}
	remaining := message
	previousColumn := 0
	for i := start; i <= s.y; i++ {
		raw := rows[i]
		if client == "claude" && i == s.y {
			raw = strings.TrimSuffix(raw, claudeReverseCursor)
		}
		line := ansiSGR.ReplaceAllString(raw, "")
		segment := line
		column := 0
		if i == start {
			var ok bool
			segment, ok = inputText(line, client)
			if !ok {
				return false, true
			}
			column = 2
		} else {
			segment = strings.TrimPrefix(line, "  ")
			column = len(line) - len(segment) // Only the known ASCII continuation indent.
			if previousColumn < s.width-2 {
				// A known wide rune cannot occupy the final single column.
				next, _ := utf8.DecodeRuneInString(segment)
				nextColumns, known := reminderColumns(string(next))
				wideWrap := known && nextColumns == 2 && previousColumn+nextColumns > s.width-2
				if !wideWrap {
					// Soft wraps start a word which would not fit on the last row.
					nextWord, _, _ := strings.Cut(segment, " ")
					wordColumns, known := reminderColumns(nextWord)
					if !known || !strings.HasPrefix(remaining, " ") || nextWord == "" || previousColumn+1+wordColumns <= s.width-2 {
						return false, false
					}
				}
			}
			if !strings.HasPrefix(segment, " ") {
				remaining = strings.TrimPrefix(remaining, " ")
			}
		}
		columns, known := reminderColumns(segment)
		if !known {
			return false, false
		}
		column += columns
		if segment == "" || !strings.HasPrefix(remaining, segment) {
			return false, false
		}
		remaining = remaining[len(segment):]
		previousColumn = column
		if i == s.y {
			if remaining == "" {
				return s.x == column, false
			}
			return false, true
		}
	}
	return false, true
}

// composer verifies each input frame independently. Output and footer repaints
// outside that frame can occur without changing the owned input.
func sameInputPosition(a, b screen) bool {
	return a.binding == b.binding && a.y == b.y && a.width == b.width
}

// Remind sends a fixed inbox hint only once after observing the exact owned
// draft. Callers must already have native evidence that the CLI is idle.
func (m *Manager) Remind(ctx context.Context, role, client string) (string, error) {
	if client != "claude" && client != "agy" {
		return ReminderAmbiguous, errors.New("tmux reminders require Claude or AGY")
	}
	return m.remind(ctx, role, client, reminder, false)
}

const adoptedReminder = "Run agt inbox, then use agt task and agt send to collaborate."

// RemindAdopted also works in a native session without AGT's MCP integration.
func (m *Manager) RemindAdopted(ctx context.Context, role, client string) (string, error) {
	if client != "claude" && client != "agy" && client != "codex" {
		return ReminderAmbiguous, errors.New("adopted reminders require Claude, AGY, or Codex")
	}
	return m.remind(ctx, role, client, adoptedReminder, true)
}

func (m *Manager) remind(ctx context.Context, role, client, message string, adopted bool) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, err := m.lookup(ctx, role)
	if err != nil {
		return ReminderAmbiguous, err
	}
	if b.Dead {
		return ReminderAmbiguous, ErrDead
	}
	if adopted != b.Adopted {
		return ReminderAmbiguous, ErrAmbiguous
	}
	deadline := time.Now().Add(600 * time.Millisecond)
	ready, err := m.stableSnapshot(ctx, role, b, deadline)
	if errors.Is(err, errScreenChanging) || errors.Is(err, errScreenUnavailable) {
		return ReminderAmbiguous, nil
	}
	if err != nil {
		return ReminderAmbiguous, err
	}
	state, _ := composer(ready, client)
	if state != "empty" {
		return state, nil
	}
	if adopted && adoptedIdleEvidence(ready, client) == "" {
		return ReminderAmbiguous, nil
	}
	check, err := m.stableSnapshot(ctx, role, b, deadline)
	if errors.Is(err, errScreenChanging) || errors.Is(err, errScreenUnavailable) {
		return ReminderAmbiguous, nil
	}
	if err != nil {
		return ReminderAmbiguous, err
	}
	state, _ = composer(check, client)
	if state == ReminderDraft {
		return state, nil
	}
	if state != "empty" || !sameInputPosition(ready, check) || adopted && adoptedIdleEvidence(check, client) == "" {
		return ReminderAmbiguous, nil
	}
	if _, err := m.run(ctx, "send-keys", "-t", b.Pane, "-l", "--", message); err != nil {
		return ReminderAmbiguous, err
	}
	deadline = time.Now().Add(600 * time.Millisecond)
	for time.Now().Before(deadline) {
		pasted, err := m.stableSnapshot(ctx, role, b, deadline)
		if errors.Is(err, errScreenChanging) || errors.Is(err, errScreenUnavailable) {
			return ReminderAmbiguous, nil
		}
		if err != nil {
			return ReminderAmbiguous, err
		}
		if pasted.binding != ready.binding || pasted.width != ready.width {
			return ReminderAmbiguous, nil
		}
		if state, _ := composer(pasted, client); state != "empty" {
			complete, prefix := fixedDraft(pasted, client, message)
			if !complete && !prefix {
				return ReminderAmbiguous, nil
			}
			if complete {
				check, err := m.stableSnapshot(ctx, role, b, deadline)
				if errors.Is(err, errScreenChanging) || errors.Is(err, errScreenUnavailable) {
					return ReminderAmbiguous, nil
				}
				if err != nil {
					return ReminderAmbiguous, err
				}
				confirmed, _ := fixedDraft(check, client, message)
				if !confirmed || check.x != pasted.x || !sameInputPosition(pasted, check) {
					return ReminderAmbiguous, nil
				}
				if _, err := m.run(ctx, "send-keys", "-t", b.Pane, "Enter"); err != nil {
					return ReminderAmbiguous, err
				}
				return ReminderSent, nil
			}
		}
		select {
		case <-ctx.Done():
			return ReminderAmbiguous, ctx.Err()
		case <-time.After(15 * time.Millisecond):
		}
	}
	return ReminderAmbiguous, fmt.Errorf("could not verify fixed reminder draft")
}
