package main

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

func TestInboxActCLIRequiresBindingAndOneAction(t *testing.T) {
	for _, key := range []string{"AGT_HUB_SOCKET", "AGT_WORKSPACE_ID", "AGT_ROLE_ID", "AGT_GENERATION", "TMUX", "TMUX_PANE"} {
		t.Setenv(key, "")
	}
	a := app{}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--act", "1"}, "requires an AGT-bound"},
		{[]string{"--act", "0"}, "positive message ID"},
		{[]string{"--act", "-1"}, "positive message ID"},
		{[]string{"--ack", "1", "--act", "1"}, "not both"},
	} {
		if err := a.inbox(context.Background(), tc.args); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("args=%v err=%v", tc.args, err)
		}
	}
}

func TestAGTInboxActCLIUsesBoundRecipientAndTaskEligibility(t *testing.T) {
	f := newCLIFixture(t)
	out, err := f.invoke("agt", "", nil, append(append([]string(nil), f.globalArgs[:len(f.globalArgs)-2]...), "up")...)
	if err != nil {
		t.Fatalf("up: %v %s", err, out)
	}
	inbox := func(action string, id int64) (string, error) {
		return f.invoke("agt", "", f.binding(1), append(append([]string(nil), f.globalArgs...), "inbox", action, fmt.Sprint(id))...)
	}
	plain := cliID(t, f.cli(t, "send", "--to", "1", "--body", "pure notice"))
	if out, err := inbox("--act", plain); err == nil || !strings.Contains(out, "409") {
		t.Fatalf("act without ACK: %v %s", err, out)
	}
	if out, err := inbox("--ack", plain); err != nil || out != "" {
		t.Fatalf("ACK: %v %s", err, out)
	}
	for range 2 {
		if out, err := inbox("--act", plain); err != nil || out != "" {
			t.Fatalf("act: %v %s", err, out)
		}
	}
	task := cliID(t, f.cli(t, "task", "create", "--role", "1", "--title", "task", "--goal", "goal", "--acceptance", "acceptance"))
	dispatch := cliID(t, f.cli(t, "send", "--to", "1", "--task", fmt.Sprint(task), "--body", "task work"))
	if out, err := inbox("--ack", dispatch); err != nil {
		t.Fatalf("ACK dispatch: %v %s", err, out)
	}
	if out, err := inbox("--act", dispatch); err == nil || !strings.Contains(out, "409") {
		t.Fatalf("active dispatch bypass: %v %s", err, out)
	}
	f.mcp(t, 1, "task_claim", map[string]int64{"task_id": task, "contract_version": 1}, false)
	f.mcp(t, 1, "task_deliver", map[string]any{"task_id": task, "contract_version": 1, "evidence": "artifact"}, false)
	f.cli(t, "task", "close", "--id", fmt.Sprint(task), "--version", "1")
	if out, err := inbox("--act", dispatch); err != nil {
		t.Fatalf("terminal dispatch: %v %s", err, out)
	}
}
