package tmux

import (
	"strings"
	"testing"
)

func TestAGYIdleEvidenceRejectsDraftAndActiveInput(t *testing.T) {
	line := strings.Repeat("─", 80)
	for _, test := range []struct {
		name, history, input, footer string
		eligible, interrupt          bool
	}{
		{"normal empty composer", "Antigravity CLI 1.5.25", ">", "? for shortcuts   auto · Gemini 4 Neon", true, false},
		{"interrupted", "  ⎿  Interrupted · What should Antigravity CLI do instead?", ">", "? for shortcuts  auto · Gemini 4 Neon", true, true},
		{"draft", "  ⎿  Interrupted · What should Antigravity CLI do instead?", "> unsubmitted draft", "? for shortcuts  auto · Gemini 4 Neon", false, false},
		{"active turn", "  Working · Esc to interrupt", ">", "? for shortcuts  auto · Gemini 4 Neon", false, false},
		{"permission", "  ⎿  Interrupted · What should Antigravity CLI do instead?", ">", "Approve command? [y/N]", false, false},
		{"ordinary text about interruption", "The user said Interrupted · retry", ">", "? for shortcuts  auto · Gemini 4 Neon", true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			rows := make([]string, 16)
			rows[11], rows[12], rows[13], rows[14], rows[15] = test.history, line, test.input, line, test.footer
			got, interrupted := agyIdleEvidence(screen{x: 2, y: 13, width: 190, raw: strings.Join(rows, "\n")})
			if (got != "") != test.eligible || interrupted != test.interrupt {
				t.Fatalf("eligible=%v, interrupted=%v", got != "", interrupted)
			}
		})
	}
}
