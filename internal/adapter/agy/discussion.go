package agy

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"

	"agent-teams/internal/adapter"
)

// Transcript enrichment is optional and must not change the Stop decision.
func readStopTranscript(session string) (*adapter.DiscussionTurn, *adapter.ContextSample) {
	if !filepath.IsLocal(session) || filepath.Base(session) != session || session == "." {
		return nil, nil
	}
	root := os.Getenv("AGT_AGY_BRAIN_DIR")
	if root == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, nil
		}
		root = filepath.Join(home, ".gemini", "antigravity-cli", "brain")
	}
	file, err := os.Open(filepath.Join(root, session, ".system_generated", "logs", "transcript.jsonl"))
	if err != nil {
		return nil, nil
	}
	defer file.Close()
	decoder := json.NewDecoder(file)
	var turn adapter.DiscussionTurn
	var inputTokens int64
	for {
		var step struct {
			Index                 *int64 `json:"step_index"`
			Type, Source, Content string
			InputTokens           int64 `json:"input_tokens"`
			CacheReadTokens       int64 `json:"cache_read_tokens"`
		}
		err := decoder.Decode(&step)
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, nil
		}
		switch step.Type {
		case "USER_INPUT":
			if step.Source != "USER_EXPLICIT" {
				continue
			}
			turn = adapter.DiscussionTurn{}
			_, rest, start := strings.Cut(step.Content, "<USER_REQUEST>")
			text, _, end := strings.Cut(rest, "</USER_REQUEST>")
			text = strings.TrimSpace(text)
			if step.Index == nil || !start || !end || strings.HasPrefix(text, "中文回复；先inbox_list/inbox_ack") || strings.HasPrefix(text, "agt reminder:") {
				continue
			}
			turn.StepIndex = *step.Index
			turn.UserText = limitText(text, 300)
		case "PLANNER_RESPONSE":
			if total := step.InputTokens + step.CacheReadTokens; total > 0 {
				inputTokens = total
			}
			if text := strings.TrimSpace(step.Content); turn.UserText != "" && text != "" {
				turn.LeadText = limitText(text, 600)
			}
		}
	}
	var sample *adapter.ContextSample
	if inputTokens > 0 {
		sample = &adapter.ContextSample{InputTokens: &inputTokens}
	}
	if turn.LeadText == "" {
		return nil, sample
	}
	return &turn, sample
}

func limitText(text string, n int) string {
	for i := range text {
		if n == 0 {
			return text[:i]
		}
		n--
	}
	return text
}
