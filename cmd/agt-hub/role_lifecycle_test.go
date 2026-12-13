package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"agent-teams/internal/hub"
)

func TestManagedRoleLifecycleUsesSiblingAndFixedArgv(t *testing.T) {
	sibling := filepath.Join(t.TempDir(), "hub bin")
	if err := os.MkdirAll(sibling, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sibling, "agt"), []byte("#!/bin/sh\nprintf '%s\\n' \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	// A mistaken PATH lookup must stay in the fixture, never run the system AGT.
	other := t.TempDir()
	if err := os.WriteFile(filepath.Join(other, "agt"), []byte("#!/bin/sh\necho wrong-PATH >&2\nexit 71\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", other)
	for _, configured := range []bool{false, true} {
		t.Run(map[bool]string{false: "defaults", true: "config and tmux"}[configured], func(t *testing.T) {
			tmuxSocket, configPath := "", ""
			if configured {
				tmuxSocket = "/fixture/tmux sock"
				configPath = "/fixture/workspace config.json"
			}
			config, _ := json.Marshal(map[string]string{"config_path": configPath})
			callback := managedRoleLifecycle(filepath.Join(sibling, "agt-hub"), "/fixture/database file", "/fixture/hub sock", tmuxSocket)
			output, err := callback(context.Background(), hub.Workspace{ID: 5, Config: config}, 7, "recycle", hub.RoleLifecycleOptions{Resume: configured})
			if err != nil {
				t.Fatal(err)
			}
			want := []string{"--db", "/fixture/database file", "--socket", "/fixture/hub sock"}
			if configured {
				want = append(want, "--tmux-socket", tmuxSocket, "--config", configPath)
			}
			want = append(want, "--workspace", "5", "recycle", "--role", "7")
			if configured {
				want = append(want, "--resume")
			}
			got := strings.Split(strings.TrimSuffix(output, "\n"), "\n")
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("argv=%q want %q", got, want)
			}
		})
	}
}

func TestManagedRoleLifecyclePreservesFailureOutputAndRejectsOtherActions(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "agt"), []byte("#!/bin/sh\necho partial-progress\necho fixture-error >&2\nexit 7\n"), 0700); err != nil {
		t.Fatal(err)
	}
	callback := managedRoleLifecycle(filepath.Join(dir, "agt-hub"), "/fixture/db", "/fixture/hub", "")
	for _, action := range []string{"retire", "down"} {
		output, err := callback(context.Background(), hub.Workspace{ID: 5, Config: json.RawMessage(`{}`)}, 7, action, hub.RoleLifecycleOptions{})
		if err == nil {
			t.Fatalf("%s unexpectedly succeeded", action)
		}
		if action == "retire" {
			if !strings.Contains(output, "partial-progress") || !strings.Contains(output, "fixture-error") {
				t.Fatalf("lost combined output: %q", output)
			}
		} else if output != "" {
			t.Fatalf("invalid action ran CLI: %q", output)
		}
	}
}
