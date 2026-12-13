package agy

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStopDiscussionTurn(t *testing.T) {
	root := t.TempDir()
	t.Setenv("AGT_AGY_BRAIN_DIR", root)
	dir := filepath.Join(root, "session", ".system_generated", "logs")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	read := func(body string) (int64, string, string) {
		if body != "" {
			if err := os.WriteFile(filepath.Join(dir, "transcript.jsonl"), []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
		}
		cb, err := Parse("Stop", []byte(`{"conversationId":"session","fullyIdle":true,"continuationActive":false}`))
		if err != nil || !cb.Stop {
			t.Fatalf("Stop: %+v %v", cb, err)
		}
		if turn := cb.DiscussionTurn; turn != nil {
			return turn.StepIndex, turn.UserText, turn.LeadText
		}
		return -1, "", ""
	}
	const input = `{"step_index":10,"type":"USER_INPUT","source":"USER_EXPLICIT","content":"<USER_REQUEST>\n%s\n</USER_REQUEST>metadata"}
`
	const answer = `{"type":"PLANNER_RESPONSE","content":"中间"}
{"type":"PLANNER_RESPONSE","content":"%s"}
{"type":"PLANNER_RESPONSE","tool_calls":[]}
`
	if step, _, _ := read(""); step != -1 {
		t.Fatal("missing file")
	}
	user, lead := strings.Repeat("问", 301), strings.Repeat("答", 70000)
	body := fmt.Sprintf(input, user) + fmt.Sprintf(answer, lead)
	if i, u, l := read(body); i != 10 || u != strings.Repeat("问", 300) || l != strings.Repeat("答", 600) {
		t.Fatalf("turn %d lengths %d %d", i, len(u), len(l))
	}
	for _, suffix := range []string{"{", fmt.Sprintf(input, "中文回复；先inbox_list/inbox_ack；任务交单。") + fmt.Sprintf(answer, "回复"), fmt.Sprintf(input, "agt reminder: wake") + fmt.Sprintf(answer, "回复")} {
		if step, _, _ := read(body + suffix); step != -1 {
			t.Fatalf("unexpected turn for %s", suffix)
		}
	}
}

func TestStopTranscriptContext(t *testing.T) {
	root := t.TempDir()
	t.Setenv("AGT_AGY_BRAIN_DIR", root)
	dir := filepath.Join(root, "session", ".system_generated", "logs")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	// A reminder has no discussion turn, but its model usage is still observable.
	const body = `{"step_index":1,"type":"USER_INPUT","source":"USER_EXPLICIT","content":"<USER_REQUEST>agt reminder: wake</USER_REQUEST>"}
{"type":"PLANNER_RESPONSE","input_tokens":123}
{"type":"PLANNER_RESPONSE","input_tokens":3194,"cache_read_tokens":150730,"tool_calls":[]}
{"type":"PLANNER_RESPONSE","content":"done"}`
	if err := os.WriteFile(filepath.Join(dir, "transcript.jsonl"), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	cb, err := Parse("Stop", []byte(`{"conversationId":"session","fullyIdle":true,"continuationActive":false}`))
	if err != nil || cb.DiscussionTurn != nil || cb.Context == nil || cb.Context.InputTokens == nil || *cb.Context.InputTokens != 153924 || cb.Context.ContextWindow != nil || cb.Context.Percent != nil {
		t.Fatalf("Stop: %+v %v", cb, err)
	}
}
