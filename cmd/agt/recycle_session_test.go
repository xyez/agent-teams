package main

import (
	"agent-teams/internal/adapter"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"agent-teams/internal/hub"
)

func TestLifecycleRoleSelectorUsesNumericIDBeforeExactName(t *testing.T) {
	roles := []hub.Role{{ID: 1, Name: "2"}, {ID: 2, Name: "worker"}}
	for _, tc := range []struct {
		selector string
		id       int64
		found    bool
	}{{"2", 2, true}, {"worker", 2, true}, {"missing", 0, false}} {
		role, found := selectLifecycleRole(roles, tc.selector)
		if found != tc.found || found && role.ID != tc.id {
			t.Fatalf("selector=%q got=%+v found=%t", tc.selector, role, found)
		}
	}
}

func TestRecycleSessionNoticeIsPureIdempotentAndReportsFailure(t *testing.T) {
	for _, tc := range []struct {
		name, session string
		fail          bool
	}{{"session", "old-native-session", false}, {"empty", "", false}, {"send failure", "old-native-session", true}} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			a := app{client: &client{http: &http.Client{Transport: overviewTestTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.Method != "POST" || r.URL.Path != "/v1/workspaces/4/messages" || r.Header.Get("Idempotency-Key") != "recycle-session:7:2:3" {
					t.Fatalf("%s %s key=%s", r.Method, r.URL.Path, r.Header.Get("Idempotency-Key"))
				}
				var body map[string]json.RawMessage
				requireCLI(t, json.NewDecoder(r.Body).Decode(&body))
				if len(body) != 2 || string(body["recipient_role_id"]) != "7" || len(body["task_id"]) != 0 || len(body["role_id"]) != 0 {
					t.Fatal(body)
				}
				var payload map[string]string
				requireCLI(t, json.Unmarshal(body["payload"], &payload))
				if len(payload) != 2 || payload["subject"] == "" || !strings.Contains(payload["body"], tc.session) || !strings.Contains(payload["body"], "2") || !strings.Contains(payload["body"], "3") {
					t.Fatal(payload)
				}
				if tc.fail {
					return &http.Response{StatusCode: 500, Body: io.NopCloser(strings.NewReader(`{"error":"fixture send failure"}`))}, nil
				}
				return &http.Response{StatusCode: 201, Body: io.NopCloser(strings.NewReader(`{"id":1}`))}, nil
			})}}}
			previous := currentInstance{Generation: 2, InstanceSpec: hub.InstanceSpec{CLISession: tc.session}}
			err := a.notifyRecycleSession(context.Background(), 4, 7, previous, 3)
			if tc.session == "" {
				if err != nil || calls != 0 {
					t.Fatalf("empty session requested: calls=%d err=%v", calls, err)
				}
			} else if tc.fail {
				if err == nil || !strings.Contains(err.Error(), "新代已提交") || !strings.Contains(err.Error(), "交接通知未送达") {
					t.Fatalf("wrong failure: %v", err)
				}
			} else if err != nil || calls != 1 {
				t.Fatalf("calls=%d err=%v", calls, err)
			}
		})
	}
}

func TestResumeSessionValidation(t *testing.T) {
	for _, tc := range []struct {
		name, cli, session, actual string
		gen                        int64
		adopted, wantError         bool
	}{
		{"same", "claude", "session", "session", 2, false, false},
		{"missing", "claude", "", "", 2, false, true},
		{"changed CLI", "agy", "session", "session", 2, false, true},
		{"no current", "claude", "session", "session", 0, false, true},
		{"adopted", "claude", "session", "session", 2, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			role := hub.Role{CLI: "claude", CurrentGeneration: tc.gen}
			process := json.RawMessage(`{}`)
			if tc.adopted {
				process = json.RawMessage(`{"adopted":true}`)
			}
			current := currentInstance{Generation: tc.gen, InstanceSpec: hub.InstanceSpec{Adapter: "claude", CLISession: tc.session, Process: process}}
			session, err := resumeSessionFor(role, &roleConfig{CLI: tc.cli}, current)
			if (err != nil) != tc.wantError {
				t.Fatalf("session=%q err=%v", session, err)
			}
		})
	}
	if validateResumedSession("session", "other") == nil || validateResumedSession("session", "") == nil || validateResumedSession("", "other") != nil {
		t.Fatal("session matching is not strict for resume")
	}
}

func TestToolProfileConfigAndFinalArgs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "workspace.json")
	for _, profile := range []string{"", "worker", "orchestrator", "invalid"} {
		raw, _ := json.Marshal(map[string]any{"key": "fixture", "root_path": t.TempDir(), "roles": []any{map[string]string{"name": "worker", "cli": "claude", "tool_profile": profile}}})
		requireCLI(t, os.WriteFile(path, raw, 0600))
		config, err := readWorkspaceConfig(path)
		if profile == "invalid" {
			if err == nil {
				t.Fatal("invalid profile accepted")
			}
			continue
		}
		requireCLI(t, err)
		if config.Roles[0].ToolProfile != profile {
			t.Fatal(config)
		}
	}
	managed := adapter.Managed{Args: []string{"--settings", "managed"}, FinalArgs: []string{"--disallowedTools", "Write,Edit,NotebookEdit"}}
	user := []string{"--disallowedTools", ""}
	got := nativeRoleArgs(managed, user)
	want := []string{"--settings", "managed", "--disallowedTools", "", "--disallowedTools", "Write,Edit,NotebookEdit"}
	if !slices.Equal(got, want) {
		t.Fatal(got)
	}
	managed.FinalArgs = nil
	if got := nativeRoleArgs(managed, user); !slices.Equal(got, want[:4]) {
		t.Fatal(got)
	}
}
