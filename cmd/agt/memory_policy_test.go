package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agent-teams/internal/hub"
	"agent-teams/internal/policy"
)

func TestLifecycleWorkspacePersistsOptionalPolicyFilesWithoutLosingUnknownFields(t *testing.T) {
	for _, tc := range []struct {
		name   string
		config workspaceConfig
		want   string
		puts   int
	}{
		{"no config preserves", workspaceConfig{}, `["old.md"]`, 0},
		{"nil preserves", workspaceConfig{Key: "test", Root: "/tmp"}, `["old.md"]`, 0},
		{"empty clears", workspaceConfig{Key: "test", Root: "/tmp", OptionalPolicyFiles: []string{}}, `[]`, 1},
		{"updates", workspaceConfig{Key: "test", Root: "/tmp", OptionalPolicyFiles: []string{"new.md", "/absolute.md"}}, `["new.md","/absolute.md"]`, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current := hub.Workspace{ID: 1, Key: "test", Root: "/tmp", Config: json.RawMessage(`{"policy_files":["required.md"],"optional_policy_files":["old.md"],"unknown":{"n":9007199254740993}}`)}
			var puts int
			a := app{client: &client{http: &http.Client{Transport: overviewTestTransport(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodGet {
					raw, _ := json.Marshal([]hub.Workspace{current})
					return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(raw))}, nil
				}
				puts++
				if r.Method != http.MethodPut {
					t.Fatalf("unexpected method %s", r.Method)
				}
				if err := json.NewDecoder(r.Body).Decode(&current); err != nil {
					t.Fatal(err)
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
			})}}}
			workspace, err := a.lifecycleWorkspace(context.Background(), 1, tc.config, true)
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(workspace.Config, &fields); err != nil {
				t.Fatal(err)
			}
			if puts != tc.puts || string(fields["optional_policy_files"]) != tc.want || string(fields["policy_files"]) != `["required.md"]` || string(fields["unknown"]) != `{"n":9007199254740993}` {
				t.Fatalf("puts=%d config=%s", puts, workspace.Config)
			}
		})
	}
}

func TestLifecycleWorkspaceCreatesOptionalPolicyConfiguration(t *testing.T) {
	a := app{client: &client{http: &http.Client{Transport: overviewTestTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`[]`))}, nil
		}
		var workspace hub.Workspace
		if err := json.NewDecoder(r.Body).Decode(&workspace); err != nil {
			t.Fatal(err)
		}
		var config policy.Workspace
		if err := json.Unmarshal(workspace.Config, &config); err != nil {
			t.Fatal(err)
		}
		if len(config.Files) != 1 || config.Files[0] != "required.md" || len(config.OptionalFiles) != 1 || config.OptionalFiles[0] != "optional.md" {
			t.Fatal(config)
		}
		return &http.Response{StatusCode: 201, Body: io.NopCloser(strings.NewReader(`{"id":1}`))}, nil
	})}}}
	workspace, err := a.lifecycleWorkspace(context.Background(), 0, workspaceConfig{Key: "test", Root: "/tmp", PolicyFiles: []string{"required.md"}, OptionalPolicyFiles: []string{"optional.md"}}, true)
	if err != nil || workspace.ID != 1 {
		t.Fatalf("workspace %+v err=%v", workspace, err)
	}
}

func TestAGTMemorySourcesPersistAcrossRecycleAndReportDrift(t *testing.T) {
	f := newCLIFixture(t)
	write := func(path, body string) {
		t.Helper()
		requireCLI(t, os.MkdirAll(filepath.Dir(path), 0700))
		requireCLI(t, os.WriteFile(path, []byte(body), 0600))
	}
	home := filepath.Join(f.dir, "home")
	preferences := filepath.Join(home, "agt", "memory", "PREFERENCES.md")
	write(preferences, "global preference")
	write(filepath.Join(home, "agt", "memory", "GLOBAL_IDEAS.md"), "global idea")
	root := filepath.Join(f.dir, "work")
	write(filepath.Join(root, "required.md"), "required rule")
	write(filepath.Join(root, "optional.md"), "optional rule")
	configPath := filepath.Join(f.dir, "workspace.json")
	config, err := readWorkspaceConfig(configPath)
	requireCLI(t, err)
	config.PolicyFiles = []string{"required.md"}
	config.OptionalPolicyFiles = []string{"optional.md", "later.md"}
	raw, err := json.Marshal(config)
	requireCLI(t, err)
	requireCLI(t, os.WriteFile(configPath, raw, 0600))
	out, err := f.invoke("agt", "", nil, append(append([]string(nil), f.globalArgs[:len(f.globalArgs)-2]...), "up")...)
	if err != nil {
		t.Fatalf("up: %v %s", err, out)
	}
	readCurrent := func() currentInstance {
		t.Helper()
		var current currentInstance
		requireCLI(t, json.Unmarshal([]byte(f.get(t, "/roles/1/instances/current")), &current))
		return current
	}
	first := readCurrent()
	if first.Launch.Policy == nil || len(first.Launch.Policy.Sources) != 4 {
		t.Fatalf("initial policy %+v", first.Launch.Policy)
	}
	entry, err := os.ReadFile(first.Launch.Policy.Entry)
	requireCLI(t, err)
	position := -1
	for _, text := range []string{"global preference", "global idea", "required rule", "optional rule"} {
		index := strings.Index(string(entry), text)
		if index <= position {
			t.Fatalf("wrong layer order: %s", entry)
		}
		position = index
	}
	if policy.Digest(entry) != first.Launch.Policy.SHA256 {
		t.Fatal("recorded entry SHA mismatch")
	}
	write(filepath.Join(root, "later.md"), "later optional rule")
	out, err = f.invoke("agt", "", nil, append(f.globalArgs, "doctor")...)
	if err == nil || !strings.Contains(out, "workspace policy differs") {
		t.Fatalf("new optional source drift not reported: %v %s", err, out)
	}
	f.hook(t, 1, "Stop", `{"session_id":"workflow-1","hook_event_name":"Stop","stop_hook_active":true}`)
	f.cli(t, "recycle", "--role", "1")
	second := readCurrent()
	if second.Generation != 2 || second.Launch.Policy == nil || len(second.Launch.Policy.Sources) != 5 || second.Launch.Policy.SHA256 == first.Launch.Policy.SHA256 {
		t.Fatalf("recycled policy %+v", second)
	}
	write(preferences, "global preference revised")
	out, err = f.invoke("agt", "", nil, append(f.globalArgs, "doctor")...)
	if err == nil || !strings.Contains(out, "workspace policy differs") {
		t.Fatalf("global drift not reported: %v %s", err, out)
	}
	// Registration, not the source configuration file, supplies project settings.
	requireCLI(t, os.Remove(configPath))
	f.hook(t, 2, "Stop", `{"session_id":"workflow-2","hook_event_name":"Stop","stop_hook_active":true}`)
	f.cli(t, "recycle", "--role", "1")
	third := readCurrent()
	if third.Generation != 3 || third.Launch.Policy == nil || len(third.Launch.Policy.Sources) != 5 || third.Launch.Policy.SHA256 == second.Launch.Policy.SHA256 {
		t.Fatalf("persisted optional policy lost %+v", third)
	}
	entry, err = os.ReadFile(third.Launch.Policy.Entry)
	requireCLI(t, err)
	requireCLIText(t, string(entry), "global preference revised")
	requireCLIText(t, string(entry), "later optional rule")
	f.cli(t, "doctor")
}

func TestLifecycleWorkspaceRecordsExplicitConfigPath(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		existing, explicit, create bool
		want                       string
	}{
		{"create", false, true, true, ""},
		{"merge", true, true, true, ""},
		{"default path preserves", true, false, true, "/previous/workspace.json"},
		{"recycle preserves", true, true, false, "/previous/workspace.json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current := hub.Workspace{ID: 1, Key: "test", Root: "/tmp", Config: json.RawMessage(`{"unknown":{"kept":true},"config_path":"/previous/workspace.json"}`)}
			a := app{config: "workspace.json", configExplicit: tc.explicit}
			a.client = &client{http: &http.Client{Transport: overviewTestTransport(func(r *http.Request) (*http.Response, error) {
				if r.Method == "GET" {
					all := []hub.Workspace{}
					if tc.existing {
						all = append(all, current)
					}
					raw, _ := json.Marshal(all)
					return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(raw))}, nil
				}
				if r.Method != "POST" && r.Method != "PUT" {
					t.Fatalf("unexpected %s", r.Method)
				}
				requireCLI(t, json.NewDecoder(r.Body).Decode(&current))
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"id":1}`))}, nil
			})}}
			ws, err := a.lifecycleWorkspace(context.Background(), 0, workspaceConfig{Key: "test", Root: "/tmp"}, tc.create)
			requireCLI(t, err)
			var values map[string]json.RawMessage
			requireCLI(t, json.Unmarshal(ws.Config, &values))
			want := tc.want
			if want == "" {
				want, err = filepath.Abs(a.config)
				requireCLI(t, err)
			}
			raw, _ := json.Marshal(want)
			if string(values["config_path"]) != string(raw) {
				t.Fatalf("config_path=%s want %s", values["config_path"], raw)
			}
			if tc.existing && string(values["unknown"]) != `{"kept":true}` {
				t.Fatalf("unknown config lost: %s", ws.Config)
			}
		})
	}
}

func TestLifecycleWorkspacePersistsProfileWithoutLosingUnknownFields(t *testing.T) {
	for _, existing := range []bool{false, true} {
		t.Run(fmt.Sprintf("existing=%t", existing), func(t *testing.T) {
			current := hub.Workspace{ID: 1, Key: "test", Root: "/tmp", Config: json.RawMessage(`{"profile":"old","unknown":{"kept":true}}`)}
			a := app{client: &client{http: &http.Client{Transport: overviewTestTransport(func(r *http.Request) (*http.Response, error) {
				if r.Method == "GET" {
					all := []hub.Workspace{}
					if existing {
						all = append(all, current)
					}
					raw, _ := json.Marshal(all)
					return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(raw))}, nil
				}
				requireCLI(t, json.NewDecoder(r.Body).Decode(&current))
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"id":1}`))}, nil
			})}}}
			ws, err := a.lifecycleWorkspace(context.Background(), 0, workspaceConfig{Key: "test", Root: "/tmp", Profile: "team"}, true)
			requireCLI(t, err)
			var values map[string]json.RawMessage
			requireCLI(t, json.Unmarshal(ws.Config, &values))
			if string(values["profile"]) != `"team"` || existing && string(values["unknown"]) != `{"kept":true}` {
				t.Fatalf("profile merge lost fields: %s", ws.Config)
			}
		})
	}
}
