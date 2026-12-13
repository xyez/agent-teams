package doctor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"agent-teams/internal/adapter"
	"agent-teams/internal/adapter/agy"
	"agent-teams/internal/adapter/claude"
	"agent-teams/internal/adapter/codex"
	"agent-teams/internal/hub"
	"agent-teams/internal/tmux"
)

func Tmux(ctx context.Context, socket, owner string, dashboard hub.Dashboard, standby ...map[int64]bool) []Check {
	session, err := tmux.SessionFromConfig(dashboard.Workspace.Config)
	if err != nil {
		return []Check{checked("tmux.session", "", "Correct the workspace tmux_session.", err)}
	}
	action := "Inspect the session with " + tmux.AttachCommand(socket, session) + ", then run agt up."
	manager, err := tmux.New(socket, dashboard.Workspace.Root, owner, session)
	if err != nil {
		return []Check{checked("tmux.session", "", action, err)}
	}
	overview, err := livePane(ctx, manager, "top")
	if err == nil && overview.Generation != tmux.OverviewBinding(dashboard.Workspace.ID) {
		err = fmt.Errorf("overview belongs to %q; expected workspace %d", overview.Generation, dashboard.Workspace.ID)
	}
	checks := []Check{checked("tmux.overview", overview.Session+":"+overview.Pane, action, err)}
	for _, entry := range dashboard.Roles {
		role := entry.Role
		pane, paneErr := livePane(ctx, manager, tmux.RoleTarget(role.WorkspaceID, role.ID))
		if len(standby) > 0 && standby[0][role.ID] && (errors.Is(paneErr, tmux.ErrMissing) || errors.Is(paneErr, tmux.ErrDead)) {
			checks = append(checks, Check{Name: "tmux.role." + role.Name, Status: OK, Detail: "on_demand standby"})
			continue
		}
		if paneErr == nil && entry.Instance != nil && entry.Instance.Status == "offline" {
			paneErr = errors.New("offline instance still has a live native pane")
		}
		if paneErr == nil && (entry.Instance == nil || pane.Pane != entry.Instance.Pane) {
			paneErr = fmt.Errorf("pane %s is not the workspace's registered owner for role %s", pane.Pane, role.Name)
		}
		checks = append(checks, checked("tmux.role."+role.Name, pane.Session+":"+pane.Pane, action, paneErr))
		expected := tmux.GenerationBinding(role.WorkspaceID, role.ID, role.CurrentGeneration)
		if paneErr == nil && (pane.Generation != expected || role.CurrentGeneration != entry.Instance.Generation || entry.Instance.Adapter != role.CLI) {
			paneErr = fmt.Errorf("pane binding %q and/or instance adapter does not match %s (%s)", pane.Generation, expected, role.CLI)
		}
		checks = append(checks, checked("generation."+role.Name, expected, "Inspect the role pane, then run agt up to recover the binding.", paneErr))
	}
	return checks
}

func livePane(ctx context.Context, manager *tmux.Manager, target string) (tmux.Binding, error) {
	pane, err := manager.Lookup(ctx, target)
	if err == nil && pane.Dead {
		err = tmux.ErrDead
	}
	return pane, err
}

type Program struct {
	Name, Vendor, Role string
	ObservedVersion    string
	Args               []string
	Env                map[string]string
}

func Programs(ctx context.Context, configured map[string]Program) []Check {
	names := make([]string, 0, len(configured))
	for name := range configured {
		names = append(names, name)
	}
	sort.Strings(names)
	checks := make([]Check, 0, len(configured))
	probed := make(map[string]Check)
	for _, name := range names {
		program := configured[name]
		label := "cli." + program.Vendor
		if program.Role != "" {
			label += "." + program.Role
		}
		if program.ObservedVersion != "" {
			checks = append(checks, Check{Name: label, Status: OK, Detail: program.ObservedVersion})
			continue
		}
		if (program.Name != "" && program.Name != program.Vendor) || len(program.Args) != 0 || len(program.Env) != 0 {
			checks = append(checks, Check{Name: label, Status: Warn, Detail: "custom launch configured; version probe skipped"})
			continue
		}
		check, ok := probed[program.Vendor]
		if !ok {
			check = version(ctx, label, program.Vendor)
			probed[program.Vendor] = check
		}
		check.Name = label
		checks = append(checks, check)
	}
	return checks
}

func version(ctx context.Context, label, executable string) Check {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	data, err := exec.CommandContext(ctx, executable, "--version").Output()
	output := strings.TrimSpace(string(data))
	if err == nil && output == "" {
		err = errors.New("command returned no version")
	}
	return checked(label, output, "Install the CLI or correct the role program and retest with --version.", err)
}

func Hooks(role, vendor, directory, workspace string) Check {
	name := "hooks." + role
	action := "Inspect the managed hook file, remove duplicate AGT registrations from the loaded scopes, and run agt up."
	file, root, events := "hooks.json", "hooks", []string{"SessionStart", "Stop", "SessionEnd", "PermissionRequest", "UserPromptSubmit", "PreToolUse", "PostToolUse"}
	switch vendor {
	case "codex":
		return checked(name, "lifecycle is observed through app-server; command hooks are not required", "", nil)
	case "claude":
		file = "settings.json"
		events = append(events, "Notification")
	case "agy":
		file, root = "config/hooks.json", adapter.MCPServerName
		events = []string{"SessionStart", "Stop", "PreInvocation", "PostInvocation", "PreToolUse", "PostToolUse"}
		workspaceHooks := filepath.Join(workspace, ".agents", "hooks.json")
		data, err := readHooks(workspaceHooks)
		if err == nil && len(data[root]) > 0 {
			err = fmt.Errorf("AGT also registers hooks in %s", workspaceHooks)
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return checked(name, "", action, err)
		}
	}
	path := filepath.Join(directory, file)
	data, err := readHooks(path)
	if err != nil {
		return checked(name, "", action, err)
	}
	var handlers map[string]json.RawMessage
	if err := json.Unmarshal(data[root], &handlers); err != nil {
		return checked(name, "", action, fmt.Errorf("%s: %w", path, err))
	}
	for _, event := range events {
		n := agtHookCount(handlers[event], vendor, event)
		if n != 1 {
			return checked(name, "", action, fmt.Errorf("%s: %s has %d AGT registrations, expected one", path, event, n))
		}
	}
	if vendor == "claude" && agtHookCount(data["statusLine"], vendor, claude.NativeEventStatus) != 1 {
		return checked(name, "", action, fmt.Errorf("%s: expected a single AGT statusLine", path))
	}
	return checked(name, "one managed registration per event in "+path, "", nil)
}

// AGYHooks checks the native registry and the instance's session policy channel.
func AGYHooks(role, directory, workspace, home, policyPath string) Check {
	name := "hooks." + role
	action := "Run agt recycle for this role to configure native AGY hooks and session policy."
	path := filepath.Join(directory, "native-launch.json")
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return Hooks(role, "agy", directory, workspace)
	}
	if err != nil {
		return checked(name, "", action, err)
	}
	var launch adapter.Managed
	if err := json.Unmarshal(data, &launch); err != nil {
		return checked(name, "", action, err)
	}
	if launch.Program == "bwrap" {
		return Hooks(role, "agy", directory, workspace)
	}
	if launch.Env["AGT_SESSION_POLICY"] != policyPath {
		return checked(name, "", action, errors.New("session policy path does not match the recorded launch policy"))
	}
	if home == "" {
		home, err = os.UserHomeDir()
		if err != nil {
			return checked(name, "", action, err)
		}
	}
	config := filepath.Join(home, ".gemini", "config")
	hooks := Hooks(role, "agy", filepath.Dir(config), workspace)
	if hooks.Status != OK {
		return hooks
	}
	servers, err := readHooks(filepath.Join(config, "mcp_config.json"))
	if err != nil {
		return checked(name, "", action, err)
	}
	var registry map[string]struct {
		Command string
		Env     map[string]string
	}
	if err := json.Unmarshal(servers["mcpServers"], &registry); err != nil {
		return checked(name, "", action, err)
	}
	if mcp := registry[adapter.MCPServerName]; mcp.Command == "" || len(mcp.Env) != 0 {
		return checked(name, "", action, errors.New("native AGY MCP entry must inherit the role environment"))
	}
	return hooks
}

func readHooks(path string) (map[string]json.RawMessage, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var value map[string]json.RawMessage
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return value, nil
}

func agtHookCount(raw []byte, vendor, event string) int {
	var value any
	if len(raw) == 0 || json.Unmarshal(raw, &value) != nil {
		return 0
	}
	var visit func(any) int
	visit = func(value any) int {
		count := 0
		switch value := value.(type) {
		case []any:
			for _, child := range value {
				count += visit(child)
			}
		case map[string]any:
			if command, ok := value["command"].(string); ok {
				parts := strings.Fields(command)
				for i := 0; i+3 < len(parts); i++ {
					if strings.Trim(parts[i], "'\"") == "--adapter" && strings.Trim(parts[i+1], "'\"") == vendor &&
						strings.Trim(parts[i+2], "'\"") == "--event" && strings.Trim(parts[i+3], "'\"") == event {
						count++
						break
					}
				}
			}
			count += visit(value["hooks"])
		}
		return count
	}
	return visit(value)
}

func Capabilities(role, vendor string, raw json.RawMessage) []Check {
	name := "f11." + role
	action := "Use the native role pane for unavailable capabilities and rerun agt doctor after the client reports its capabilities."
	var capabilities []adapter.Capability
	if len(raw) > 0 && !bytes.Equal(raw, []byte("{}")) {
		if err := json.Unmarshal(raw, &capabilities); err != nil {
			return []Check{checked(name, "", action, fmt.Errorf("invalid capability matrix: %w", err))}
		}
	}
	if len(capabilities) == 0 {
		return []Check{{Name: name, Status: Warn, Detail: "no capability observations for this generation", Action: action}}
	}
	var expected []adapter.Capability
	switch vendor {
	case "claude":
		expected = claude.Capabilities()
	case "agy":
		expected = agy.Capabilities()
	case "codex":
		expected = codex.Capabilities(capabilities[0].Version)
	}

	var gaps []string
	seen := make(map[string]bool, len(capabilities))
	for _, cap := range capabilities {
		seen[cap.Name] = true
		if cap.Status != "supported" {
			gaps = append(gaps, cap.Name+" ("+cap.Status+")")
		}
	}
	for _, known := range expected {
		if !seen[known.Name] {
			gaps = append(gaps, known.Name+" (missing)")
		}
	}
	if len(gaps) > 0 {
		sort.Strings(gaps)
		return []Check{{Name: name, Status: Warn, Detail: strings.Join(gaps, ", "), Action: action}}
	}
	return []Check{checked(name, "all reported capabilities are supported", "", nil)}
}
