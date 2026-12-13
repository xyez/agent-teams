package tmux

import (
	"strings"
	"testing"
)

func TestClaudeIdleEvidenceRequiresCompleteNativeComposer(t *testing.T) {
	// Reuse native spacing/status/footer from TestClaudeComposerNativeSpacingAndStatus.
	footer := "  ⏵⏵ auto mode on (shift+tab to cycle)"
	for _, test := range []struct {
		name, input, footer, history string
		x                            int
		eligible                     bool
	}{
		{"native empty", "", footer, "", 2, true},
		{"draft", "Reply READY.", footer, "", 2, false},
		{"active footer", "", "  ⏵⏵ auto mode on · esc to interrupt", "", 2, false},
		{"visible active hint", "", footer, "Working · Esc to interrupt", 2, false},
		{"missing native footer", "", "", "", 2, false},
		{"wrong cursor", "", footer, "", 3, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			rows := make([]string, 25)
			rows[18] = test.history
			rows[19] = strings.Repeat("─", 80)
			rows[20] = "❯\u00a0" + test.input
			rows[21] = rows[19]
			rows[22] = "  AGT context 9.0%"
			rows[23] = test.footer
			got := claudeIdleEvidence(screen{x: test.x, y: 20, width: 80, raw: strings.Join(rows, "\n")})
			if (got != "") != test.eligible {
				t.Fatalf("eligible=%t want %t", got != "", test.eligible)
			}
		})
	}
}
