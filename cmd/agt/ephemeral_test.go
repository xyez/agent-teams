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
)

func TestEphemeralUpAndDoctorWithoutConfigurationEntry(t *testing.T) {
	root := t.TempDir()
	role := hub.Role{ID: 2, WorkspaceID: 1, Name: "tmp-claude-fixture", CLI: "claude", Policy: json.RawMessage(`{"ephemeral":true,"mode":"on_demand"}`)}
	a := app{}
	// `up` must not touch lifecycle state or try to launch a temporary role.
	requireCLI(t, a.ensureRoleMode(context.Background(), nil, hub.Workspace{ID: 1}, role, nil, false, false, true))
	bin := t.TempDir()
	requireCLI(t, os.WriteFile(filepath.Join(bin, "tmux"), []byte("#!/bin/sh\necho 'no server running on fixture' >&2\nexit 1\n"), 0700))
	requireCLI(t, os.WriteFile(filepath.Join(bin, "claude"), []byte("#!/bin/sh\necho 'Claude Code fixture 1.0'\n"), 0700))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	config := filepath.Join(root, "workspace.json")
	requireCLI(t, os.WriteFile(config, []byte(`{"key":"fixture","root_path":"`+root+`","roles":[]}`), 0600))
	dashboard := hub.Dashboard{Workspace: hub.Workspace{ID: 1, Root: root, Config: json.RawMessage(`{}`)}, Roles: []hub.DashboardRole{{Role: role}}}
	var out bytes.Buffer
	a = app{workspace: 1, config: config, db: filepath.Join(root, "absent.db"), socket: filepath.Join(root, "hub"), out: &out}
	a.client = &client{http: &http.Client{Transport: overviewTestTransport(func(r *http.Request) (*http.Response, error) {
		var raw []byte
		switch r.URL.Path {
		case "/healthz":
			raw = []byte(`{}`)
		case "/v1/workspaces/1/dashboard":
			raw, _ = json.Marshal(dashboard)
		default:
			t.Fatalf("unexpected request %s", r.URL.Path)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(raw))}, nil
	})}}
	// DB/tmux are intentionally absent; only absence of role/config failures matters.
	if err := a.doctor(context.Background(), nil); err == nil || err.Error() != "doctor found problems" {
		t.Fatal(err)
	}
	for _, line := range strings.Split(out.String(), "\n") {
		if strings.Contains(line, role.Name) && strings.HasPrefix(line, "[FAIL]") {
			t.Fatal(out.String())
		}
	}
}
