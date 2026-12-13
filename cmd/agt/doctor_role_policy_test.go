package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agent-teams/internal/hub"
	"agent-teams/internal/policy"
)

func TestDoctorChecksPolicyDriftSeparatelyForEachRole(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	root := t.TempDir()
	bin := t.TempDir()
	requireCLI(t, os.WriteFile(filepath.Join(bin, "tmux"), []byte("#!/bin/sh\necho 'no server running on fixture' >&2\nexit 1\n"), 0700))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	dashboard := hub.Dashboard{Workspace: hub.Workspace{ID: 1, Root: root, Config: json.RawMessage(`{}`)}}
	for i, name := range []string{"one", "two"} {
		file := name + ".md"
		requireCLI(t, os.WriteFile(filepath.Join(root, file), []byte("role "+name), 0600))
		raw, _ := json.Marshal(map[string]any{"policy_files": []string{file}, "program": "/fixture/unused"})
		snapshot, body, err := policy.LoadForRole(root, dashboard.Workspace.Config, raw)
		requireCLI(t, err)
		snapshot.Entry = filepath.Join(root, name+"-managed.md")
		requireCLI(t, os.WriteFile(snapshot.Entry, body, 0600))
		dashboard.Roles = append(dashboard.Roles, hub.DashboardRole{
			Role:     hub.Role{ID: int64(i + 1), WorkspaceID: 1, Name: name, CLI: "claude", CurrentGeneration: 1, Policy: raw},
			Instance: &hub.CurrentInstance{Generation: 1, InstanceSpec: hub.InstanceSpec{Adapter: "claude", Status: "idle", Launch: hub.LaunchContext{Policy: snapshot}}},
		})
	}
	var output bytes.Buffer
	a := app{workspace: 1, db: filepath.Join(root, "absent.db"), socket: filepath.Join(root, "hub"), out: &output}
	a.client = &client{http: &http.Client{Transport: overviewTestTransport(func(r *http.Request) (*http.Response, error) {
		var raw []byte
		switch r.URL.Path {
		case "/healthz":
			raw = []byte(`{}`)
		case "/v1/workspaces/1/dashboard":
			raw, _ = json.Marshal(dashboard)
		default:
			t.Fatalf("unexpected doctor request: %s", r.URL.Path)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(raw))}, nil
	})}}
	for _, drift := range []bool{false, true} {
		if drift {
			requireCLI(t, os.WriteFile(filepath.Join(root, "one.md"), []byte("changed role one"), 0600))
		}
		output.Reset()
		// Only the policy checks are under test; DB/tmux are intentionally absent.
		if err := a.doctor(context.Background(), nil); err == nil || err.Error() != "doctor found problems" {
			t.Fatalf("unexpected fixture health result: %v", err)
		}
		one := "[OK] policy.one"
		if drift {
			one = "[FAIL] policy.one"
		}
		if !strings.Contains(output.String(), one) || !strings.Contains(output.String(), "[OK] policy.two") {
			t.Fatalf("per-role policy checks incorrect: %s", output.String())
		}
	}
}
