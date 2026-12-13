// Package tmux binds stable role windows on the user's tmux server.
package tmux

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
)

const session = "agt"
const bindingFormat = "#{session_name}\t#{window_name}\t#{window_id}\t#{pane_id}\t#{pane_dead}\t#{pane_pid}\t#{@agt_role}\t#{@agt_binding}\t#{@agt_session}\t#{@agt_pane}\t#{@agt_adopted}\t#{pid}"

var (
	ErrMissing   = errors.New("role pane does not exist")
	ErrDead      = errors.New("role pane has exited")
	ErrAmbiguous = errors.New("role pane binding is ambiguous")
	identifier   = regexp.MustCompile("^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$")
	paneID       = regexp.MustCompile("^%[0-9]+$")
	windowID     = regexp.MustCompile("^@[0-9]+$")
)

type Binding struct {
	Session    string
	Window     string
	Pane       string
	Dead       bool
	PID        string
	ServerPID  string
	Generation string
	Name       string
	Adopted    bool
}

type Manager struct {
	socket     string
	session    string
	cwd        string
	owner      string
	configFile string
	mu         sync.Mutex
}

// New uses tmux's default server and configuration unless an explicit test
// socket is supplied. The database path identifies the session's owner.
func New(socket, cwd, owner string, sessions ...string) (*Manager, error) {
	name := session
	if len(sessions) > 0 {
		name = sessions[0]
	}
	name, err := SessionName(name)
	if err != nil {
		return nil, err
	}

	if !filepath.IsAbs(cwd) || !filepath.IsAbs(owner) {
		return nil, errors.New("tmux working directory and owner path must be absolute")
	}
	if socket != "" {
		var err error
		socket, err = privateSocket(socket)
		if err != nil {
			return nil, err
		}
	}
	if info, err := os.Stat(cwd); err != nil || !info.IsDir() {
		return nil, errors.New("tmux working directory does not exist")
	}
	return &Manager{session: name, socket: socket, cwd: filepath.Clean(cwd), owner: filepath.Clean(owner)}, nil
}

func privateSocket(socket string) (string, error) {
	if !filepath.IsAbs(socket) {
		return "", errors.New("tmux test socket must be absolute")
	}
	socket = filepath.Clean(socket)
	parent := filepath.Dir(socket)
	info, err := os.Stat(parent)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Getuid()) {
		return "", errors.New("tmux socket parent must be an existing user-owned mode-0700 directory")
	}
	realParent, err := filepath.EvalSymlinks(parent)
	if err != nil || realParent != parent {
		return "", errors.New("tmux socket must use the private directory's real path")
	}
	if info, err := os.Lstat(socket); err == nil && info.Mode()&os.ModeSocket == 0 {
		return "", errors.New("configured tmux socket is not a Unix socket")
	} else if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	return socket, nil
}

func (m *Manager) command(ctx context.Context, args ...string) *exec.Cmd {
	// Keep UTF-8 and structured format output while forcing English diagnostics.
	options := []string{"-u"}
	if m.socket != "" {
		options = append(options, "-S", m.socket)
	}
	if m.configFile != "" {
		options = append(options, "-f", m.configFile)
	}
	cmd := exec.CommandContext(ctx, "tmux", append(options, args...)...)
	cmd.Dir = m.cwd
	for _, item := range os.Environ() {
		if !strings.HasPrefix(item, "TMUX=") && !strings.HasPrefix(item, "TMUX_PANE=") && !strings.HasPrefix(item, "LC_ALL=") {
			cmd.Env = append(cmd.Env, item)
		}
	}
	cmd.Env = append(cmd.Env, "LC_ALL=C")
	return cmd
}

func (m *Manager) run(ctx context.Context, args ...string) (string, error) {
	cmd := m.command(ctx, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	data, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("tmux %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return string(data), nil
}

func OverviewBinding(workspace int64) string { return fmt.Sprintf("workspace:%d", workspace) }

func RoleTarget(workspace, role int64) string { return fmt.Sprintf("w%d-r%d", workspace, role) }

func GenerationBinding(workspace, role, generation int64) string {
	return fmt.Sprintf("%d/%d/%d", workspace, role, generation)
}

// SessionFromConfig resolves the optional workspace tmux session without
// interpreting other workspace configuration fields.
func SessionFromConfig(raw json.RawMessage) (string, error) {
	var config struct {
		Session string `json:"tmux_session"`
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &config); err != nil {
			return "", err
		}
	}
	return SessionName(config.Session)
}

// SessionName defaults and validates a workspace tmux session identifier.
func SessionName(name string) (string, error) {
	if name == "" {
		return session, nil
	}
	if !identifier.MatchString(name) {
		return "", errors.New("invalid tmux session identifier")
	}
	return name, nil
}

func AttachCommand(socket string, sessions ...string) string {
	name := session
	if len(sessions) > 0 && sessions[0] != "" {
		name = sessions[0]
	}
	command := "tmux"
	if socket != "" {
		command += " -S " + shellQuote(socket)
	}
	return command + " a -t " + name
}

func (m *Manager) AttachCommand() string { return AttachCommand(m.socket, m.session) }

func (m *Manager) target(role string) string { return "=" + m.session + ":=" + role }

func (m *Manager) lookup(ctx context.Context, role string) (Binding, error) {
	if !identifier.MatchString(role) {
		return Binding{}, errors.New("invalid tmux role identifier")
	}
	windows, err := m.OverviewWindows(ctx)
	if err != nil {
		return Binding{}, err
	}
	binding, found := windows[role]
	if !found {
		return Binding{}, ErrMissing
	}
	if binding.Window == "" {
		return Binding{}, ErrAmbiguous
	}
	return binding, nil
}

func (m *Manager) Lookup(ctx context.Context, role string) (Binding, error) {
	return m.lookup(ctx, role)
}

func (m *Manager) Alive(ctx context.Context, role string) (bool, error) {
	b, err := m.lookup(ctx, role)
	if errors.Is(err, ErrMissing) {
		return false, nil
	}
	return err == nil && !b.Dead, err
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

func paneCommand(argv []string) string {
	quoted := make([]string, len(argv))
	for i, arg := range argv {
		quoted[i] = shellQuote(arg)
	}
	return "exec " + strings.Join(quoted, " ")
}

// Ensure reuses an existing live binding. A known dead window is respawned in
// place; ambiguous bindings and other tmux errors are preserved for inspection.
func (m *Manager) Ensure(ctx context.Context, role string, argv ...string) (Binding, error) {
	return m.EnsureGeneration(ctx, role, "", argv...)
}

// EnsureGeneration associates each owned window with its durable instance.
func (m *Manager) EnsureGeneration(ctx context.Context, role, generation string, argv ...string) (Binding, error) {
	return m.EnsureGenerationNamed(ctx, role, generation, role, argv...)
}

// EnsureGenerationNamed keeps the binding key separate from the window title.
func (m *Manager) EnsureGenerationNamed(ctx context.Context, role, generation, display string, argv ...string) (Binding, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(argv) == 0 || argv[0] == "" {
		return Binding{}, errors.New("missing role launch command")
	}
	b, err := m.lookup(ctx, role)
	if err != nil && !errors.Is(err, ErrMissing) {
		return Binding{}, err
	}
	if err == nil {
		if b.Generation != generation {
			return Binding{}, ErrAmbiguous
		}
		if !b.Dead {
			return m.setDisplayName(ctx, b, display)
		}
	}
	command := paneCommand(argv)
	var create []string
	if err == nil {
		create = []string{"respawn-pane", "-t", b.Pane, "-c", m.cwd, command}
	} else {
		exists, err := m.hasSession(ctx)
		if err != nil {
			return Binding{}, err
		}
		if exists {
			// The temporary exact target must not be an unrelated user's window.
			if _, err := m.run(ctx, "list-panes", "-t", m.target(role)); err == nil {
				return Binding{}, ErrAmbiguous
			} else if !strings.Contains(err.Error(), "can't find window") {
				return Binding{}, err
			}
			create = []string{"new-window", "-d", "-t", "=" + m.session + ":", "-n", role, "-c", m.cwd, command}
		} else {
			create = []string{"new-session", "-d", "-s", m.session, "-n", role, "-c", m.cwd, command,
				";", "set-option", "-t", "=" + m.session + ":", "@agt_session", m.owner}
		}
	}
	if b.Window == "" {
		create = append(create, ";", "set-option", "-w", "-t", m.target(role), "@agt_role", role,
			";", "set-option", "-wF", "-t", m.target(role), "@agt_pane", "#{pane_id}",
			";", "set-option", "-w", "-t", m.target(role), "automatic-rename", "off",
			";", "set-option", "-w", "-t", m.target(role), "allow-rename", "off",
			";", "set-option", "-w", "-t", m.target(role), "remain-on-exit", "on")
		if generation != "" {
			create = append(create, ";", "set-option", "-w", "-t", m.target(role), "@agt_binding", generation)
		}
	}
	if role == "top" {
		create = append(create, ";", "set-option", "-t", "="+m.session+":", "@agt_workspace", generation)
	}
	if _, err := m.run(ctx, create...); err != nil {
		return Binding{}, err
	}
	b, err = m.lookup(ctx, role)
	if err != nil {
		return Binding{}, err
	}
	return m.setDisplayName(ctx, b, display)
}

// SetDisplayName updates the title of a currently owned binding.
func (m *Manager) SetDisplayName(ctx context.Context, role, display string) error {
	binding, err := m.lookup(ctx, role)
	if errors.Is(err, ErrMissing) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = m.setDisplayName(ctx, binding, display)
	return err
}

func (m *Manager) setDisplayName(ctx context.Context, binding Binding, display string) (Binding, error) {
	display = strings.Map(func(r rune) rune {
		if r < ' ' || r == 127 {
			return ' '
		}
		return r
	}, display)
	if display == ";" {
		display = "; "
	}
	if binding.Name != display {
		if _, err := m.run(ctx, "rename-window", "-t", binding.Window, "--", display); err != nil {
			return Binding{}, err
		}
		binding.Name = display
	}
	return binding, nil
}

// Remove closes the exact window observed by the caller, including a dead pane.
func (m *Manager) Remove(ctx context.Context, role string, expected Binding) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	found, err := m.lookup(ctx, role)
	if errors.Is(err, ErrMissing) {
		return nil
	}
	if err != nil {
		return err
	}
	if expected.Pane != found.Pane || expected.Window != found.Window ||
		expected.PID != found.PID || expected.Generation != found.Generation {
		return ErrAmbiguous
	}
	if found.Adopted {
		return m.unadoptLocked(ctx, found)
	}
	_, err = m.run(ctx, "kill-window", "-t", found.Window)
	return err
}

// StopPane stops only the registered, non-adopted pane. User splits survive.
func (m *Manager) StopPane(ctx context.Context, role string, expected Binding) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if expected.ServerPID == "" || expected.PID == "" {
		return ErrAmbiguous
	}
	found, err := m.lookup(ctx, role)
	if errors.Is(err, ErrMissing) {
		observed, probeErr := m.InspectPane(ctx, expected.Pane)
		if errors.Is(probeErr, ErrMissing) {
			return nil
		}
		if probeErr != nil {
			return probeErr
		}
		if observed.Dead || observed.ServerPID != expected.ServerPID || observed.PID != expected.PID {
			return nil
		}
		return ErrAmbiguous
	}
	if err != nil {
		return err
	}
	if found.Adopted || expected.ServerPID != found.ServerPID || expected.Pane != found.Pane || expected.Window != found.Window || expected.PID != found.PID || expected.Generation != found.Generation {
		return ErrAmbiguous
	}

	return m.stopPaneLocked(ctx, found, nil)
}

func (m *Manager) stopPaneLocked(ctx context.Context, found Binding, args []string) error {
	panes, err := m.run(ctx, "list-panes", "-t", found.Window, "-F", "#{pane_id}")
	if err != nil {
		return err
	}
	args = append(args, "kill-pane", "-t", found.Pane)
	if len(strings.Fields(panes)) > 1 {
		for _, option := range []string{"@agt_role", "@agt_pane", "@agt_binding"} {
			args = append(args, ";", "set-option", "-wu", "-t", found.Window, option)
		}
	}
	_, err = m.run(ctx, args...)
	return err
}

// ClearDanglingBinding removes only stale window markers after an explicit
// stop confirmation. A moved pane still exists elsewhere on the same server.
func (m *Manager) ClearDanglingBinding(ctx context.Context, role, generation, pane string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !paneID.MatchString(pane) {
		return ErrAmbiguous
	}
	const format = "#{pane_id}\t#{session_name}\t#{@agt_session}\t#{window_id}\t#{@agt_role}\t#{@agt_binding}\t#{@agt_pane}\t#{@agt_adopted}"
	lines, err := m.run(ctx, "list-panes", "-a", "-F", format)
	if err != nil {
		return err
	}
	var window string
	for _, line := range strings.Split(strings.TrimSuffix(lines, "\n"), "\n") {
		f := strings.Split(line, "\t")
		if len(f) != 8 || f[0] == pane {
			return ErrAmbiguous
		}
		if f[1] != m.session || f[2] != m.owner || f[4] != role {
			continue
		}
		if !windowID.MatchString(f[3]) || (window != "" && window != f[3]) || f[5] != generation || f[6] != pane || f[7] != "" {
			return ErrAmbiguous
		}
		window = f[3]
	}
	if window == "" {
		return ErrAmbiguous
	}
	_, err = m.run(ctx, "set-option", "-wu", "-t", window, "@agt_role",
		";", "set-option", "-wu", "-t", window, "@agt_pane",
		";", "set-option", "-wu", "-t", window, "@agt_binding")
	return err
}

// Down closes AGT's panes. User-created panes and windows remain in the
// session. tmux removes the session itself if its last pane is gone.
func (m *Manager) Down(ctx context.Context, workspace int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	exists, err := m.hasSession(ctx)
	if err != nil || !exists {
		return err
	}
	if workspace > 0 {
		value, err := m.run(ctx, "show-options", "-qv", "-t", "="+m.session+":", "@agt_workspace")
		if err != nil {
			return err
		}
		if strings.TrimSuffix(value, "\n") != OverviewBinding(workspace) {
			return fmt.Errorf("tmux session belongs to a different workspace: %s", strings.TrimSpace(value))
		}
	}
	const format = "#{pane_id}\t#{@agt_pane}\t#{@agt_role}\t#{@agt_adopted}\t#{window_id}\t#{window_name}"
	panes, err := m.run(ctx, "list-panes", "-s", "-t", "="+m.session, "-F", format)
	if err != nil {
		return err
	}
	released := make(map[string]bool)
	for _, pane := range strings.Split(panes, "\n") {
		fields := strings.SplitN(pane, "\t", 6)
		if len(fields) != 6 || !identifier.MatchString(fields[2]) || !paneID.MatchString(fields[1]) {
			continue
		}
		id, owned, adopted, window, name := fields[0], fields[1], fields[3], fields[4], fields[5]
		if adopted != "" && windowID.MatchString(window) {
			if !released[window] {
				binding := Binding{Pane: owned, Window: window, Name: name, Adopted: true}
				if err := m.unadoptLocked(ctx, binding); err != nil {
					return err
				}
				released[window] = true
			}
			continue
		}
		if id == owned {
			if _, err := m.run(ctx, "kill-pane", "-t", id); err != nil {
				return err
			}
		}
	}
	return nil
}

func (m *Manager) hasSession(ctx context.Context) (bool, error) {
	value, err := m.run(ctx, "display-message", "-p", "-t", "="+m.session+":", "#{session_id}\t#{@agt_session}")
	if err == nil {
		sessionID, owner, _ := strings.Cut(strings.TrimSuffix(value, "\n"), "\t")
		if sessionID == "" {
			return false, nil
		}
		if owner != m.owner {
			return false, fmt.Errorf("tmux session %s belongs to another owner: %w", m.session, ErrAmbiguous)
		}
		return true, nil
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	message := err.Error()
	if strings.HasSuffix(message, ": can't find session: ="+m.session) ||
		strings.HasSuffix(message, ": can't find session: "+m.session) ||
		strings.Contains(message, ": no server running on ") ||
		strings.Contains(message, ": error connecting to ") && strings.HasSuffix(message, " (No such file or directory)") {
		return false, nil
	}
	return false, err
}

// OverviewWindows indexes AGT windows by their stable ownership marker.
func (m *Manager) OverviewWindows(ctx context.Context) (map[string]Binding, error) {
	lines, err := m.run(ctx, "list-panes", "-s", "-t", "="+m.session+":", "-F", bindingFormat)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if strings.Contains(err.Error(), "can't find session") || strings.Contains(err.Error(), "no server running") ||
			strings.Contains(err.Error(), "error connecting to") && strings.Contains(err.Error(), "No such file or directory") {
			return nil, nil
		}
		return nil, err
	}
	return m.parseWindows(lines), nil
}

func (m *Manager) parseWindows(lines string) map[string]Binding {
	rows := strings.Split(strings.TrimSuffix(lines, "\n"), "\n")
	registered := make(map[string][]string)
	for _, line := range rows {
		fields := strings.Split(line, "\t")
		if len(fields) == 12 && fields[0] == m.session && fields[8] == m.owner && identifier.MatchString(fields[6]) && fields[3] == fields[9] && paneID.MatchString(fields[3]) && windowID.MatchString(fields[2]) {
			registered[fields[2]] = fields
		}
	}
	windows := make(map[string]Binding)
	for _, line := range rows {
		fields := strings.Split(line, "\t")
		if len(fields) != 12 || fields[0] != m.session || fields[8] != m.owner || !identifier.MatchString(fields[6]) {
			continue
		}
		role := fields[6]
		adopted := fields[10] != ""
		if adopted && fields[9] != fields[3] {
			continue // Other panes in an adopted user window are never AGT bindings.
		}
		if !adopted && fields[3] != fields[9] {
			if own := registered[fields[2]]; own != nil && own[0] == fields[0] && own[6] == fields[6] && own[7] == fields[7] && own[8] == fields[8] && own[9] == fields[9] && own[10] == fields[10] && own[11] == fields[11] {
				continue
			}
		}
		if _, duplicate := windows[role]; duplicate || fields[9] != fields[3] ||
			!windowID.MatchString(fields[2]) || !paneID.MatchString(fields[3]) || (fields[4] != "0" && fields[4] != "1") {
			windows[role] = Binding{}
			continue
		}
		windows[role] = Binding{Session: m.session, Name: fields[1], Window: fields[2], Pane: fields[3],
			Dead: fields[4] == "1", PID: fields[5], Generation: fields[7], Adopted: adopted, ServerPID: fields[11]}
	}
	return windows
}

// SelectPane selects the window and exact pane observed in an ownership-checked snapshot.
func (m *Manager) SelectPane(ctx context.Context, window, pane string) error {
	if !windowID.MatchString(window) || !paneID.MatchString(pane) {
		return ErrAmbiguous
	}
	_, err := m.run(ctx, "select-window", "-t", "="+m.session+":"+window,
		";", "select-pane", "-t", "="+m.session+":"+window+"."+pane)
	return err
}

func (m *Manager) Select(ctx context.Context, role string) error {
	b, err := m.lookup(ctx, role)
	if err != nil {
		return err
	}
	return m.SelectPane(ctx, b.Window, b.Pane)
}

// Attach reconnects to the existing role window using the caller's terminal.
func (m *Manager) Attach(ctx context.Context, role string, stdin io.Reader, stdout, stderr io.Writer) error {
	b, err := m.lookup(ctx, role)
	if err != nil {
		return err
	}
	if b.Dead {
		return ErrDead
	}
	if current, _, _ := strings.Cut(os.Getenv("TMUX"), ","); current != "" {
		socket, err := m.run(ctx, "display-message", "-p", "-t", b.Pane, "#{socket_path}")
		if err != nil {
			return err
		}
		if strings.TrimSuffix(socket, "\n") == current {
			return m.SelectPane(ctx, b.Window, b.Pane)
		}
	}
	if err := m.SelectPane(ctx, b.Window, b.Pane); err != nil {
		return err
	}
	cmd := m.command(ctx, "attach-session", "-t", "="+m.session+":")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	return cmd.Run()
}
