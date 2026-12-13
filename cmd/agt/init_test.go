package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInitGuidesFirstUpBeforeStartingHub(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("XDG_STATE_HOME", dir)
	err := run(context.Background(), []string{"up"})
	if err == nil || !strings.Contains(err.Error(), "run agt init") {
		t.Fatalf("first up should guide workspace initialization: %v", err)
	}
	for _, name := range []string{"hub.db", "hub.sock"} {
		if _, err := os.Stat(filepath.Join(dir, "agt", name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("first up created %s before configuration: %v", name, err)
		}
	}
	if err := run(context.Background(), []string{"init"}); err != nil {
		t.Fatal(err)
	}
	cfg, err := readWorkspaceConfig(filepath.Join(dir, "agt", "workspace.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Roles) != 3 || !filepath.IsAbs(cfg.Root) || cfg.OptionalPolicyFiles != nil {
		t.Fatalf("unexpected default workspace: %+v", cfg)
	}
	for _, role := range cfg.Roles {
		if role.Program != "" || len(role.Env) != 0 {
			t.Fatalf("default role overrides native configuration: %+v", role)
		}
	}
	if err := run(context.Background(), []string{"init"}); !errors.Is(err, os.ErrExist) {
		t.Fatalf("repeat init should preserve existing configuration: %v", err)
	}
}

func TestInitTemplatePreservesFieldsAndOnlyOverridesWorkspaceIdentity(t *testing.T) {
	for _, tc := range []struct {
		name     string
		args     []string
		session  string
		template bool
	}{
		{"template session retained", []string{"--template", "team"}, "template-session", true},
		{"explicit session", []string{"--template", "team", "--session", "chosen"}, "chosen", true},
		{"default roles with session", []string{"--session", "chosen"}, "chosen", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("XDG_CONFIG_HOME", home)
			root := t.TempDir()
			t.Chdir(root)
			directory := filepath.Join(home, "agt", "templates", "team")
			requireCLI(t, os.MkdirAll(directory, 0700))
			requireCLI(t, os.WriteFile(filepath.Join(directory, "workspace.json"), []byte(`{"key":"template-key","root_path":"/template/root","tmux_session":"template-session","unknown":{"kept":true},"roles":[{"name":"lead","cli":"codex","commander":true,"policy_files":["template:roles/lead.md"],"custom":"preserve"}]}`), 0600))
			a := app{config: filepath.Join(t.TempDir(), "workspace.json"), out: &bytes.Buffer{}}
			requireCLI(t, a.initWorkspace(tc.args))
			raw, err := os.ReadFile(a.config)
			requireCLI(t, err)
			var values map[string]json.RawMessage
			requireCLI(t, json.Unmarshal(raw, &values))
			for key, want := range map[string]string{"key": filepath.Base(root), "root_path": root, "tmux_session": tc.session} {
				encoded, _ := json.Marshal(want)
				if string(values[key]) != string(encoded) {
					t.Fatalf("%s=%s want %s", key, values[key], encoded)
				}
			}
			var roles []map[string]json.RawMessage
			requireCLI(t, json.Unmarshal(values["roles"], &roles))
			if tc.template {
				var unknown map[string]bool
				requireCLI(t, json.Unmarshal(values["unknown"], &unknown))
				if string(values["profile"]) != `"team"` || !unknown["kept"] || len(roles) != 1 || string(roles[0]["custom"]) != `"preserve"` || string(roles[0]["commander"]) != "true" {
					t.Fatalf("template fields lost: %s", raw)
				}
			} else if len(roles) != 3 || len(values["profile"]) != 0 {
				t.Fatalf("default init changed: %s", raw)
			}
			if err := a.initWorkspace(tc.args); !errors.Is(err, os.ErrExist) {
				t.Fatalf("repeat init did not preserve output: %v", err)
			}
		})
	}
}
