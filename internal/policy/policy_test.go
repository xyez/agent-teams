package policy_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"agent-teams/internal/policy"
)

func writePolicySource(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestLoadOrdersGlobalRequiredAndOptionalMemory(t *testing.T) {
	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	root := t.TempDir()
	preferences := filepath.Join(configHome, "agt", "memory", "PREFERENCES.md")
	ideas := filepath.Join(configHome, "agt", "memory", "GLOBAL_IDEAS.md")
	required := filepath.Join(root, "required.md")
	optional := filepath.Join(root, "optional.md")
	for _, path := range []string{preferences, ideas, required, optional} {
		writePolicySource(t, path, filepath.Base(path))
	}
	snapshot, merged, err := policy.Load(root, json.RawMessage(`{"policy_files":["required.md"],"optional_policy_files":["optional.md"]}`))
	if err != nil {
		t.Fatal(err)
	}
	if snapshot == nil || len(snapshot.Sources) != 4 {
		t.Fatalf("missing memory layers: %+v", snapshot)
	}
	position := -1
	for i, want := range []string{preferences, ideas, required, optional} {
		if snapshot.Sources[i].Path != want || snapshot.Sources[i].SHA256 != policy.Digest([]byte(filepath.Base(want))) {
			t.Fatalf("source[%d]=%+v want %s", i, snapshot.Sources[i], want)
		}
		index := strings.Index(string(merged), "Project policy source: "+fmt.Sprintf("%q", want))
		if index <= position {
			t.Fatalf("wrong merged source order: %s", merged)
		}
		position = index
	}
	if snapshot.SHA256 != policy.Digest(merged) {
		t.Fatal("merged SHA mismatch")
	}
	repeated, body, err := policy.Load(root, json.RawMessage(`{"policy_files":["required.md"],"optional_policy_files":["optional.md"]}`))
	if err != nil || repeated.SHA256 != snapshot.SHA256 || !bytes.Equal(body, merged) {
		t.Fatalf("unstable load %+v %v", repeated, err)
	}
	writePolicySource(t, optional, "changed")
	changed, _, err := policy.Load(root, json.RawMessage(`{"policy_files":["required.md"],"optional_policy_files":["optional.md"]}`))
	if err != nil || changed.SHA256 == snapshot.SHA256 || changed.Sources[3].SHA256 == snapshot.Sources[3].SHA256 {
		t.Fatalf("source drift not reflected %+v %v", changed, err)
	}
}

func TestLoadMissingOptionalSourcesPreservesNilContractAndDoesNotCreateFiles(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)
	root := t.TempDir()
	for _, config := range []json.RawMessage{nil, json.RawMessage(`{}`), json.RawMessage(`{"optional_policy_files":["missing.md"]}`)} {
		snapshot, body, err := policy.Load(root, config)
		if err != nil || snapshot != nil || body != nil {
			t.Fatalf("no-source load %+v %q %v", snapshot, body, err)
		}
	}
	if _, err := os.Stat(filepath.Join(home, "agt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Load created global memory directory: %v", err)
	}
	// A present empty regular file is still a source with recorded evidence.
	path := filepath.Join(home, "agt", "memory", "PREFERENCES.md")
	writePolicySource(t, path, "")
	snapshot, _, err := policy.Load(root, nil)
	if err != nil || snapshot == nil || len(snapshot.Sources) != 1 || snapshot.Sources[0].SHA256 != policy.Digest(nil) {
		t.Fatalf("empty source %+v %v", snapshot, err)
	}
}

func TestLoadPreservesRequiredOrderingDuplicatesAndMissingErrors(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	root := t.TempDir()
	path := filepath.Join(root, "rules.md")
	writePolicySource(t, path, "required text")
	snapshot, body, err := policy.Load(root, json.RawMessage(`{"policy_files":["rules.md","rules.md"],"optional_policy_files":["rules.md"]}`))
	if err != nil || snapshot == nil || len(snapshot.Sources) != 3 {
		t.Fatalf("duplicate semantics %+v %v", snapshot, err)
	}
	expected := strings.Repeat(fmt.Sprintf("\n<!-- Project policy source: %q -->\nrequired text\n", path), 3)
	if string(body) != expected || snapshot.SHA256 != policy.Digest([]byte(expected)) {
		t.Fatalf("legacy source format changed %q", body)
	}
	if _, _, err := policy.Load(root, json.RawMessage(`{"policy_files":["missing.md"],"optional_policy_files":["rules.md"]}`)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("required missing ignored: %v", err)
	}
}

func TestLoadOptionalNonRegularAndDanglingLinksAreSkipped(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)
	root := t.TempDir()
	directory := filepath.Join(root, "directory")
	if err := os.Mkdir(directory, 0700); err != nil {
		t.Fatal(err)
	}
	memory := filepath.Join(home, "agt", "memory")
	if err := os.MkdirAll(filepath.Join(memory, "PREFERENCES.md"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "absent"), filepath.Join(memory, "GLOBAL_IDEAS.md")); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "absolute.md")
	writePolicySource(t, target, "absolute source")
	link := filepath.Join(root, "linked.md")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	snapshot, _, err := policy.Load(root, json.RawMessage(`{"optional_policy_files":["directory","missing.md","linked.md"]}`))
	if err != nil || snapshot == nil || len(snapshot.Sources) != 1 || snapshot.Sources[0].Path != target {
		t.Fatalf("optional filtering %+v %v", snapshot, err)
	}
	absoluteConfig, _ := json.Marshal(policy.Workspace{OptionalFiles: []string{target}})
	absolute, _, err := policy.Load(root, absoluteConfig)
	if err != nil || absolute == nil || len(absolute.Sources) != 1 || absolute.Sources[0].Path != target || absolute.SHA256 != snapshot.SHA256 {
		t.Fatalf("absolute optional source %+v %v", absolute, err)
	}
	if _, _, err := policy.Load(root, json.RawMessage(`{"policy_files":["directory"]}`)); err == nil || !strings.Contains(err.Error(), "regular file") {
		t.Fatalf("required directory accepted: %v", err)
	}
}

func TestLoadRetainsOptionalIOErrors(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	root := t.TempDir()
	if err := os.Symlink("loop", filepath.Join(root, "loop")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := policy.Load(root, json.RawMessage(`{"optional_policy_files":["loop"]}`)); err == nil {
		t.Fatal("optional IO error ignored")
	}
}

func TestLoadRetainsOptionalReadPermissionErrors(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read mode-000 files")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	root := t.TempDir()
	path := filepath.Join(root, "private.md")
	writePolicySource(t, path, "private")
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	if _, _, err := policy.Load(root, json.RawMessage(`{"optional_policy_files":["private.md"]}`)); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("optional permission error ignored: %v", err)
	}
}

func TestLoadWithoutUserConfigDirectoryStillLoadsProjectPolicy(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux UserConfigDir environment semantics")
	}
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("HOME", "")
	root := t.TempDir()
	path := filepath.Join(root, "required.md")
	writePolicySource(t, path, "project policy")
	snapshot, _, err := policy.Load(root, json.RawMessage(`{"policy_files":["required.md"]}`))
	if err != nil || snapshot == nil || len(snapshot.Sources) != 1 || snapshot.Sources[0].Path != path {
		t.Fatalf("project load depended on HOME: %+v %v", snapshot, err)
	}
}

func TestLoadGlobalAndOptionalSourceAdditionsAndRemovalsChangeSHA(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)
	root := t.TempDir()
	writePolicySource(t, filepath.Join(root, "required.md"), "project")
	config := json.RawMessage(`{"policy_files":["required.md"],"optional_policy_files":["optional.md"]}`)
	load := func() *policy.Snapshot {
		t.Helper()
		snapshot, _, err := policy.Load(root, config)
		if err != nil || snapshot == nil {
			t.Fatalf("load %+v %v", snapshot, err)
		}
		return snapshot
	}
	baseline := load()
	preferences := filepath.Join(home, "agt", "memory", "PREFERENCES.md")
	ideas := filepath.Join(home, "agt", "memory", "GLOBAL_IDEAS.md")
	writePolicySource(t, preferences, "preference")
	withPreference := load()
	if len(withPreference.Sources) != 2 || withPreference.SHA256 == baseline.SHA256 {
		t.Fatal(withPreference)
	}
	writePolicySource(t, ideas, "global idea")
	withBoth := load()
	if len(withBoth.Sources) != 3 || withBoth.SHA256 == withPreference.SHA256 {
		t.Fatal(withBoth)
	}
	if err := os.Remove(preferences); err != nil {
		t.Fatal(err)
	}
	withoutPreference := load()
	if len(withoutPreference.Sources) != 2 || withoutPreference.SHA256 == withBoth.SHA256 || withoutPreference.Sources[0].Path != ideas {
		t.Fatal(withoutPreference)
	}
	if err := os.Remove(ideas); err != nil {
		t.Fatal(err)
	}
	if restored := load(); restored.SHA256 != baseline.SHA256 || len(restored.Sources) != 1 {
		t.Fatal(restored)
	}
	optional := filepath.Join(root, "optional.md")
	writePolicySource(t, optional, "optional idea")
	withOptional := load()
	if len(withOptional.Sources) != 2 || withOptional.SHA256 == baseline.SHA256 {
		t.Fatal(withOptional)
	}
	if err := os.Remove(optional); err != nil {
		t.Fatal(err)
	}
	if restored := load(); restored.SHA256 != baseline.SHA256 || len(restored.Sources) != 1 {
		t.Fatal(restored)
	}
}

func TestLoadForRoleOrdersProfileWorkspaceAndRoleSources(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)
	root := t.TempDir()
	template := filepath.Join(home, "agt", "templates", "team")
	paths := []string{
		filepath.Join(home, "agt", "memory", "PREFERENCES.md"),
		filepath.Join(home, "agt", "memory", "GLOBAL_IDEAS.md"),
		filepath.Join(template, "policy", "a.md"),
		filepath.Join(template, "policy", "b.md"),
		filepath.Join(root, "role.md"),
		filepath.Join(template, "roles", "lead.md"),
		filepath.Join(root, "required.md"),
		filepath.Join(root, "optional.md"),
	}
	for i, path := range paths {
		writePolicySource(t, path, fmt.Sprintf("source %d", i))
	}
	snapshot, body, err := policy.LoadForRole(root, json.RawMessage(`{"profile":"team","policy_files":["required.md"],"optional_policy_files":["optional.md"]}`), json.RawMessage(`{"policy_files":["role.md","template:roles/lead.md"]}`))
	if err != nil || snapshot == nil || len(snapshot.Sources) != len(paths) {
		t.Fatalf("snapshot=%+v err=%v", snapshot, err)
	}
	previous := -1
	for i, path := range paths {
		position := strings.Index(string(body), fmt.Sprintf("source %d", i))
		if position <= previous {
			t.Fatalf("wrong merged body order: %s", body)
		}
		previous = position
		if snapshot.Sources[i].Path != path || snapshot.Sources[i].SHA256 != policy.Digest([]byte(fmt.Sprintf("source %d", i))) {
			t.Fatalf("source[%d]=%+v", i, snapshot.Sources[i])
		}
	}
	if snapshot.SHA256 != policy.Digest(body) {
		t.Fatal("merged SHA mismatch")
	}
	// A missing optional profile does not create templates or a snapshot.
	emptyHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", emptyHome)
	absent, merged, err := policy.Load(root, json.RawMessage(`{"profile":"absent"}`))
	if err != nil || absent != nil || merged != nil {
		t.Fatalf("missing optional profile: %+v %q %v", absent, merged, err)
	}
	if _, err := os.Stat(filepath.Join(emptyHome, "agt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("loader created directories: %v", err)
	}
}

func TestLoadForRoleRejectsRequiredMissingAndTemplateEscape(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)
	root := t.TempDir()
	template := filepath.Join(home, "agt", "templates", "team")
	writePolicySource(t, filepath.Join(template, "roles", "safe.md"), "safe")
	outside := filepath.Join(t.TempDir(), "outside.md")
	writePolicySource(t, outside, "outside")
	if err := os.Symlink(outside, filepath.Join(template, "roles", "escape.md")); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, workspace, role string }{
		{"missing role source", `{"profile":"team"}`, `{"policy_files":["missing.md"]}`},
		{"lexical template escape", `{"profile":"team"}`, `{"policy_files":["template:../outside.md"]}`},
		{"realpath template escape", `{"profile":"team"}`, `{"policy_files":["template:roles/escape.md"]}`},
		{"invalid profile", `{"profile":"../team"}`, `{}`},
		{"template without profile", `{}`, `{"policy_files":["template:roles/safe.md"]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := policy.LoadForRole(root, json.RawMessage(tc.workspace), json.RawMessage(tc.role)); err == nil {
				t.Fatal("invalid required policy was accepted")
			}
		})
	}
}
