package hub_test

import (
	"encoding/json"
	"testing"

	"agent-teams/internal/adapter/claude"
	"agent-teams/internal/hub"
)

func TestClaudeStartupIdleEvidence(t *testing.T) {
	for _, tc := range []struct {
		name   string
		prior  string
		start  string
		status string
	}{
		{name: "new staged instance", start: "", status: "idle"},
		{name: "early StatusLine", prior: "StatusLine", status: "idle"},
		{name: "active turn", prior: "UserPromptSubmit", status: "busy"},
		{name: "waiting prompt", prior: "PermissionRequest", status: "waiting"},
		{name: "restart observation lost", prior: "restart", status: "unknown"},
		{name: "non-startup source", start: `,"source":"compact"`, status: "unknown"},
		{name: "background work", start: `,"background_tasks":[{"id":"running"}]`, status: "unknown"},
		{name: "active continuation", start: `,"stop_hook_active":true`, status: "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			role, err := f.hub.CreateRole(f.ctx, f.actor.WorkspaceID, "terminal", "claude", "")
			ok(t, err)
			actor, err := f.hub.Activate(f.ctx, hub.Actor{WorkspaceID: f.actor.WorkspaceID, RoleID: role},
				hub.InstanceSpec{Adapter: "claude", CLISession: "native"}, nil)
			ok(t, err)
			prior := tc.prior
			if prior == "restart" {
				prior = "UserPromptSubmit"
			}
			if prior != "" {
				cb, err := claude.Parse(prior, []byte(`{"session_id":"native","tool_name":"Bash","tool_use_id":"approval"}`))
				ok(t, err)
				_, err = f.hub.ApplyCallback(f.ctx, actor, cb)
				ok(t, err)
			}
			if tc.prior == "restart" {
				ok(t, f.hub.ReconcileStartup(f.ctx))
			}
			start := `{"session_id":"native","hook_event_name":"SessionStart"` + tc.start + "}"
			if tc.start == "" {
				start = `{"session_id":"native","hook_event_name":"SessionStart","source":"startup"}`
			}
			cb, err := claude.Parse("SessionStart", []byte(start))
			ok(t, err)
			result, err := f.hub.ApplyCallback(f.ctx, actor, cb)
			ok(t, err)
			if result.Status != tc.status {
				t.Fatalf("SessionStart => %q, want %q", result.Status, tc.status)
			}
			events, err := f.hub.Events(f.ctx, actor.WorkspaceID, 0, 100)
			ok(t, err)
			last := events[len(events)-1]
			var update struct{ Status string }
			ok(t, json.Unmarshal(last.Data, &update))
			if last.Type != "instance.callback" || update.Status != tc.status {
				t.Fatalf("resident event %s with status %q, want instance.callback/%q", last.Type, update.Status, tc.status)
			}

			_, err = f.hub.Activate(f.ctx, actor, hub.InstanceSpec{Adapter: "claude"}, json.RawMessage(`{"reason":"recycle"}`))
			ok(t, err)
			_, err = f.hub.ApplyCallback(f.ctx, actor, cb)
			conflict(t, err)
		})
	}
}
