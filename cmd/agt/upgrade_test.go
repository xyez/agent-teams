package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestUpgradeHubOnlyRefreshesOverviewsAfterSuccessfulRestart(t *testing.T) {
	script, err := os.ReadFile("../../scripts/upgrade.sh")
	requireCLI(t, err)
	for _, tc := range []struct {
		name                 string
		hubOnly, failRestart bool
		want                 []string
	}{
		{"hub-only", true, false, []string{"restart-hub", "refresh-overviews"}},
		{"restart-failed", true, true, []string{"restart-hub"}},
		{"full-upgrade", false, false, []string{"down", "up"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, name := range []string{"scripts", "bin", "fake-bin"} {
				requireCLI(t, os.Mkdir(filepath.Join(dir, name), 0700))
			}
			path := filepath.Join(dir, "scripts", "upgrade.sh")
			requireCLI(t, os.WriteFile(path, script, 0700))
			log := filepath.Join(dir, "calls")
			failure := ""
			if tc.failRestart {
				failure = "case \"$*\" in *restart-hub) exit 42 ;; esac\n"
			}
			cli := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> '" + log + "'\n" + failure
			template := filepath.Join(dir, "cli-template")
			requireCLI(t, os.WriteFile(template, []byte(cli), 0700))
			requireCLI(t, os.WriteFile(filepath.Join(dir, "bin", "agt"), []byte(cli), 0700))
			fakeGo := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = build ]; then\n for program in agt agt-hub agt-mcp; do cp '%s' \"$3/$program\"; done\nfi\n", template)
			requireCLI(t, os.WriteFile(filepath.Join(dir, "fake-bin", "go"), []byte(fakeGo), 0700))
			args := []string{path}
			if tc.hubOnly {
				args = append(args, "--hub-only")
			}
			args = append(args, "--db", filepath.Join(dir, "db"))
			cmd := exec.Command("bash", args...)
			cmd.Env = append(os.Environ(), "PATH="+filepath.Join(dir, "fake-bin")+string(os.PathListSeparator)+os.Getenv("PATH"))
			out, err := cmd.CombinedOutput()
			if (err != nil) != tc.failRestart {
				t.Fatalf("upgrade: %v %s", err, out)
			}
			raw, err := os.ReadFile(log)
			requireCLI(t, err)
			lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
			if len(lines) != len(tc.want) {
				t.Fatalf("commands %q, want %v", lines, tc.want)
			}
			for i, want := range tc.want {
				if !strings.HasSuffix(lines[i], " "+want) {
					t.Fatalf("commands %q, want %v", lines, tc.want)
				}
			}
		})
	}
}
