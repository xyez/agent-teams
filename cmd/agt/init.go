package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"agent-teams/internal/policy"
)

func (a *app) initWorkspace(args []string) error {
	flags := flag.NewFlagSet("init", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	var template, session string
	flags.StringVar(&template, "template", "", "workspace template profile")
	flags.StringVar(&session, "session", "", "tmux session name")
	if err := parse(flags, args); err != nil {
		return err
	}
	explicitSession := false
	flags.Visit(func(f *flag.Flag) {
		if f.Name == "session" {
			explicitSession = true
		}
	})

	root, err := os.Getwd()
	if err != nil {
		return err
	}
	key := filepath.Base(root)
	if key == string(filepath.Separator) {
		key = "workspace"
	}
	var values map[string]json.RawMessage
	if template != "" {
		directory, err := policy.TemplateDir(template)
		if err != nil {
			return err
		}
		raw, err := os.ReadFile(filepath.Join(directory, "workspace.json"))
		if err != nil {
			return err
		}
		if err := json.Unmarshal(raw, &values); err != nil {
			return err
		}
		if values == nil {
			return errors.New("workspace template must be a JSON object")
		}
		values["profile"], _ = json.Marshal(template)
	} else {
		roles, err := json.Marshal([]roleConfig{{Name: "codex", CLI: "codex"}, {Name: "claude", CLI: "claude"}, {Name: "agy", CLI: "agy"}})
		if err != nil {
			return err
		}
		values = map[string]json.RawMessage{"roles": roles}
	}
	values["key"], _ = json.Marshal(key)
	values["root_path"], _ = json.Marshal(root)
	if explicitSession {
		values["tmux_session"], _ = json.Marshal(session)
	}
	body, err := json.MarshalIndent(values, "", "  ")
	if err != nil {
		return err
	}

	if err := os.MkdirAll(filepath.Dir(a.config), 0700); err != nil {
		return err
	}
	file, err := os.OpenFile(a.config, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, writeErr := file.Write(append(body, '\n'))
	if err := errors.Join(writeErr, file.Close()); err != nil {
		_ = os.Remove(a.config)
		return err
	}
	_, err = fmt.Fprintf(a.out, "Created %s. Edit roles if needed, then run agt up.\n", a.config)
	return err
}

// Give first-time users a configuration hint before launching the Hub.
func (a *app) preflightWorkspace(workspace int64, config workspaceConfig) error {
	if config.Key != "" {
		return nil
	}
	if _, err := os.Stat(a.db); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if workspace != 0 {
			return fmt.Errorf("workspace %d does not exist; omit --workspace to register a new configuration", workspace)
		}
		return fmt.Errorf("no workspace configuration; run agt init in the workspace or supply --config (expected %s)", a.config)
	}
	return nil
}
