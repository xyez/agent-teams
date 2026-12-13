// Command agt operates the local agent teams hub.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"agent-teams/internal/adapter"
	"agent-teams/internal/hub"
	"agent-teams/internal/tmux"
)

type app struct {
	socket, db, tmuxSocket, config string
	configExplicit                 bool
	workspace                      int64
	in                             io.Reader
	out                            io.Writer
	client                         *client
	nativeActor                    commandActor
}

type client struct{ http *http.Client }

func newClient(socket string) *client {
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}
	return &client{http: &http.Client{Transport: transport}}
}

func (c *client) call(ctx context.Context, method, path string, input, output any, headers ...http.Header) error {
	var body io.Reader
	if input != nil {
		data, err := json.Marshal(input)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	request, err := http.NewRequestWithContext(ctx, method, "http://agt"+path, body)
	if err != nil {
		return err
	}
	for _, header := range headers {
		for key, values := range header {
			request.Header[key] = values
		}
	}
	if input != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := c.http.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode >= 300 {
		var failure struct {
			Error string `json:"error"`
		}
		_ = json.NewDecoder(response.Body).Decode(&failure)
		return fmt.Errorf("hub HTTP %d: %s", response.StatusCode, failure.Error)
	}
	if output == nil {
		_, err = io.Copy(io.Discard, response.Body)
		return err
	}
	return json.NewDecoder(response.Body).Decode(output)
}

func (a *app) stateDir() string { return filepath.Dir(a.db) }

func (a *app) lifecycleLock() string { return a.db + ".lifecycle.lock" }

func (a *app) tmux(ws hub.Workspace, directories ...string) (*tmux.Manager, error) {
	session, err := tmux.SessionFromConfig(ws.Config)
	if err != nil {
		return nil, err
	}
	cwd := ws.Root
	if len(directories) > 0 && directories[0] != "" {
		cwd = directories[0]
	}
	return tmux.New(a.tmuxSocket, cwd, a.db, session)
}

func (a *app) base() string          { return fmt.Sprintf("/v1/workspaces/%d", a.workspace) }
func (a *app) print(value any) error { return json.NewEncoder(a.out).Encode(value) }
func (a *app) request(ctx context.Context, method, path string, input any, headers ...http.Header) error {
	var result json.RawMessage
	if err := a.client.call(ctx, method, path, input, &result, headers...); err != nil {
		return err
	}
	return a.print(result)
}

func parse(f *flag.FlagSet, args []string) error {
	if err := f.Parse(args); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return fmt.Errorf("unexpected arguments: %v", f.Args())
	}
	return nil
}

func (a *app) selectWorkspace(ctx context.Context) error {
	if a.workspace > 0 {
		return nil
	}
	var workspaces []hub.Workspace
	if err := a.client.call(ctx, "GET", "/v1/workspaces", nil, &workspaces); err != nil {
		return err
	}
	if len(workspaces) != 1 {
		return fmt.Errorf("select a workspace with --workspace ID")
	}
	a.workspace = workspaces[0].ID
	return nil
}

func run(ctx context.Context, args []string) error {
	if len(args) > 0 && args[0] == "hook" {
		return runHook(ctx, args[1:], os.Stdin, os.Stdout)
	}
	if len(args) > 0 && args[0] == "--adapter" {
		return runHook(ctx, args, os.Stdin, os.Stdout)
	}
	userConfig, err := os.UserConfigDir()
	if err != nil {
		return err
	}
	state := os.Getenv("XDG_STATE_HOME")
	if !filepath.IsAbs(state) {
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		state = filepath.Join(home, ".local", "state")
	}
	state = filepath.Join(state, "agt")
	var a app
	a.in, a.out = os.Stdin, os.Stdout
	f := flag.NewFlagSet("agt", flag.ContinueOnError)
	f.StringVar(&a.db, "db", filepath.Join(state, "hub.db"), "SQLite path")
	f.StringVar(&a.socket, "socket", filepath.Join(state, "hub.sock"), "hub Unix socket")
	f.StringVar(&a.tmuxSocket, "tmux-socket", "", "private tmux socket path for testing")
	f.StringVar(&a.config, "config", filepath.Join(userConfig, "agt", "workspace.json"), "workspace JSON")
	f.Int64Var(&a.workspace, "workspace", 0, "workspace ID (defaults to the sole workspace)")
	f.Usage = func() {
		fmt.Fprintln(f.Output(), "Usage: agt [options] {init|up|down|top|hook|doctor|send|task|prompt|recycle|spawn|retire|adopt|restart-hub|inbox|worktree|feishu}")
		f.PrintDefaults()
	}
	if err := f.Parse(args); err != nil {
		return err
	}
	f.Visit(func(field *flag.Flag) {
		if field.Name == "config" {
			a.configExplicit = true
		}
	})
	if f.NArg() == 0 {
		f.Usage()
		return fmt.Errorf("command required")
	}
	a.socket, err = filepath.Abs(a.socket)
	if err != nil {
		return err
	}
	a.db, err = filepath.Abs(a.db)
	if err != nil {
		return err
	}
	a.client = newClient(a.socket)
	defer func() { a.client.http.CloseIdleConnections() }()
	command, remaining := f.Arg(0), f.Args()[1:]
	switch command {
	case "init":
		return a.initWorkspace(remaining)
	case "up", "down", "recycle", "spawn", "retire", "run-role", "run-codex", "run-tui":
		return a.lifecycle(ctx, command, remaining)
	case "adopt":
		return a.adopt(ctx, remaining)
	case "run-adopted":
		return a.runAdopted(ctx, remaining)
	case "restart-hub":
		return a.restartHub(ctx, remaining)
	case "refresh-overviews":
		return a.refreshOverviews(ctx, remaining)
	case "inbox":
		return a.inbox(ctx, remaining)
	case "doctor":
		return a.doctor(ctx, remaining)
	case "hook":
		return runHook(ctx, remaining, a.in, a.out)
	case "top", "send", "task", "prompt", "worktree", "feishu":
		if command == "send" || command == "task" {
			var explicitSocket bool
			f.Visit(func(flag *flag.Flag) { explicitSocket = explicitSocket || flag.Name == "socket" })
			native, found, err := adapter.ResolveBinding(ctx)
			if err != nil {
				return err
			}
			if found && (!explicitSocket || native.Socket == a.socket) &&
				(a.workspace == 0 || native.WorkspaceID == a.workspace) {
				if native.Socket != a.socket {
					a.client.http.CloseIdleConnections()
					a.socket, a.client = native.Socket, newClient(native.Socket)
				}
				a.workspace = native.WorkspaceID
				a.nativeActor = commandActor{Role: native.RoleID, Generation: native.Generation}
			}
		}
		if err := a.selectWorkspace(ctx); err != nil {
			return err
		}
		switch command {
		case "top":
			return a.top(ctx, remaining)
		case "send":
			return a.send(ctx, remaining)
		case "task":
			return a.task(ctx, remaining)
		case "feishu":
			return a.feishu(ctx, remaining)
		case "worktree":
			return a.worktree(ctx, remaining)
		default:
			return a.prompt(ctx, remaining)
		}
	default:
		f.Usage()
		return fmt.Errorf("unknown command %q", command)
	}
}

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx, os.Args[1:]); err != nil {
		if err == flag.ErrHelp {
			return
		}
		fmt.Fprintln(os.Stderr, "agt:", err)
		os.Exit(1)
	}
}
