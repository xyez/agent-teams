package policy_test

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"agent-teams/internal/policy"
)

func TestLoadSkipsOptionalFIFOAndRejectsRequiredFIFOWithoutOpening(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	root := t.TempDir()
	path := filepath.Join(root, "fifo")
	if err := syscall.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	for _, required := range []bool{false, true} {
		done := make(chan error, 1)
		go func() {
			config := json.RawMessage(`{"optional_policy_files":["fifo"]}`)
			if required {
				config = json.RawMessage(`{"policy_files":["fifo"]}`)
			}
			_, _, err := policy.Load(root, config)
			done <- err
		}()
		select {
		case err := <-done:
			if required && (err == nil || !strings.Contains(err.Error(), "regular file")) {
				t.Fatalf("required FIFO err=%v", err)
			}
			if !required && err != nil {
				t.Fatalf("optional FIFO err=%v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("policy Load blocked opening a FIFO")
		}
	}
}
