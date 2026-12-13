// Package codex owns one native Codex app-server and its controller connection.
package codex

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"agent-teams/internal/adapter"
	"github.com/gorilla/websocket"
)

const Reminder = adapter.FixedReminder

var ErrNotIdle = errors.New("codex: thread is not quiescent")

// Command describes an executable and argument prefix, including wrappers such as codex account run.
type Command struct {
	Executable string
	Args       []string
	Env        []string
	Dir        string
}

// Options configures an instance and its distinct native TUI attachment.
type Options struct {
	Server               Command
	TUI                  Command
	ThreadID             string // When empty, start a new thread.
	Stderr               io.Writer
	ObservationSink      func(context.Context, adapter.Callback) (adapter.Result, error)
	AllowNativeResponses bool
	EnsureRollout        bool // Materialize a fresh thread before exposing its native TUI.
}

type wireMessage struct {
	JSONRPC     string          `json:"jsonrpc,omitempty"`
	ID          json.RawMessage `json:"id,omitempty"`
	Method      string          `json:"method,omitempty"`
	Params      json.RawMessage `json:"params,omitempty"`
	Result      json.RawMessage `json:"result,omitempty"`
	Error       *rpcError       `json:"error,omitempty"`
	attachError error
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string { return fmt.Sprintf("codex RPC %d: %s", e.Code, e.Message) }

type pendingResponse struct {
	reply          chan wireMessage
	attachesThread bool
}

type Client struct {
	conn           *websocket.Conn
	process        *exec.Cmd
	processDone    chan struct{}
	writeMu        sync.Mutex
	mu             sync.Mutex
	responses      map[string]pendingResponse
	expectedThread string
	nextID         uint64
	connectionID   string
	endpoint       string
	tui            Command
	closed         chan struct{}
	closeOnce      sync.Once
	disconnectOnce sync.Once
	changes        chan struct{}
	state          nativeState
	sink           func(context.Context, adapter.Callback) (adapter.Result, error)
	allowResponses bool
}

// Start launches a local-only app-server and initializes and attaches one controller.
// The caller supplies the startup deadline; this context does not become the lifetime of the returned instance.
func Start(ctx context.Context, options Options) (*Client, error) {
	server := options.Server
	if server.Executable == "" {
		server.Executable = "codex"
	}
	tui := options.TUI
	if tui.Executable == "" {
		tui = server
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	probe, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("codex: allocate loopback endpoint: %w", err)
	}
	endpoint := "ws://" + probe.Addr().String()
	if err := probe.Close(); err != nil {
		return nil, err
	}

	args := append(append([]string(nil), server.Args...), "app-server", "--listen", endpoint)
	process := exec.Command(server.Executable, args...)
	process.Dir = server.Dir
	process.Env = append(os.Environ(), server.Env...)
	process.Stderr = options.Stderr
	process.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := process.Start(); err != nil {
		return nil, fmt.Errorf("codex: start app-server: %w", err)
	}

	c := &Client{
		process: process, processDone: make(chan struct{}), endpoint: endpoint, tui: tui,
		responses: map[string]pendingResponse{}, expectedThread: options.ThreadID, closed: make(chan struct{}), changes: make(chan struct{}, 1),
		sink: options.ObservationSink, allowResponses: options.AllowNativeResponses,
	}
	var key [16]byte
	rand.Read(key[:])
	c.connectionID = hex.EncodeToString(key[:])
	startup, appExited := context.WithCancelCause(ctx)
	defer appExited(nil)
	go func() {
		err := process.Wait()
		if err != nil {
			appExited(fmt.Errorf("codex: app-server exited during startup: %w", err))
		} else {
			appExited(errors.New("codex: app-server exited during startup"))
		}
		close(c.processDone)
	}()
	if err := c.start(startup, server, options.EnsureRollout); err != nil {
		c.Close()
		return nil, err
	}
	go func() { <-c.processDone; c.disconnect() }()
	return c, nil
}

func (c *Client) start(ctx context.Context, server Command, ensureRollout bool) error {
	dialer := websocket.Dialer{}
	retry := time.NewTicker(30 * time.Millisecond)
	defer retry.Stop()
	for {
		conn, response, err := dialer.DialContext(ctx, c.endpoint, nil)
		if response != nil && response.Body != nil {
			response.Body.Close()
		}
		if err == nil {
			c.conn = conn
			break
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("codex: wait for app-server: %w", context.Cause(ctx))
		case <-retry.C:
		}
	}
	c.conn.SetReadLimit(8 << 20)
	go c.readLoop()
	var initialized struct {
		CodexHome string `json:"codexHome"`
	}
	if err := c.request(ctx, "initialize", map[string]any{
		"clientInfo":   map[string]string{"name": "agent-teams", "version": "0.1.0"},
		"capabilities": map[string]bool{"experimentalApi": true},
	}, &initialized); err != nil {
		return err
	}
	tui, err := accountAttachment(server, c.tui, initialized.CodexHome)
	if err != nil {
		return err
	}
	c.tui = tui
	if err := c.write(wireMessage{Method: "initialized"}); err != nil {
		return err
	}

	method := "thread/start"
	params := map[string]any{}
	if server.Dir != "" {
		params["cwd"] = server.Dir
	}
	if c.expectedThread != "" {
		method = "thread/resume"
		params["threadId"] = c.expectedThread
	}
	if err := c.request(ctx, method, params, nil); err != nil {
		return err
	}
	if ensureRollout && method == "thread/start" {
		if err := c.ensureRollout(ctx); err != nil {
			return err
		}
	}
	// Publish the native attachment snapshot so the resident can dispatch unread work.
	if err := c.RepublishStatus(ctx); err != nil {
		c.mu.Lock()
		c.state.observationError = err.Error()
		c.mu.Unlock()
	}
	c.signal()
	return context.Cause(ctx)
}

// TUI returns the launch specification for a native Codex interface on this same thread.
func (c *Client) TUI() Command {
	c.mu.Lock()
	defer c.mu.Unlock()
	cmd := c.tui
	cmd.Env = append([]string(nil), cmd.Env...)
	cmd.Args = append(append([]string(nil), cmd.Args...), "resume", "--remote", c.endpoint, c.state.threadID)
	return cmd
}

func (c *Client) write(message wireMessage) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	select {
	case <-c.closed:
		return net.ErrClosed
	default:
	}
	message.JSONRPC = "2.0"
	c.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if err := c.conn.WriteJSON(message); err != nil {
		c.disconnect()
		return fmt.Errorf("codex: write RPC: %w", err)
	}
	return nil
}

func (c *Client) request(ctx context.Context, method string, params any, output any) error {
	return c.requestWithLateReply(ctx, method, params, output, nil)
}

func (c *Client) requestWithLateReply(ctx context.Context, method string, params any, output any, late *<-chan wireMessage) error {
	if err := ctx.Err(); err != nil {
		return context.Cause(ctx)
	}
	payload, err := json.Marshal(params)
	if err != nil {
		return err
	}
	wait := make(chan wireMessage, 1)
	c.mu.Lock()
	c.nextID++
	id := fmt.Sprintf("%d", c.nextID)
	c.responses[id] = pendingResponse{reply: wait, attachesThread: method == "thread/start" || method == "thread/resume"}
	c.mu.Unlock()
	keep := false
	defer func() {
		if !keep {
			c.mu.Lock()
			delete(c.responses, id)
			c.mu.Unlock()
		}
	}()
	if err := c.write(wireMessage{ID: json.RawMessage(id), Method: method, Params: payload}); err != nil {
		return err
	}
	select {
	case reply := <-wait:
		if reply.Error != nil {
			return reply.Error
		}
		if reply.attachError != nil {
			return reply.attachError
		}
		if output != nil {
			return json.Unmarshal(reply.Result, output)
		}
		return nil
	case <-ctx.Done():
		if late != nil {
			*late = wait
			keep = true // The reader removes the exact outstanding request on reply.
		}
		return context.Cause(ctx)
	case <-c.closed:
		return net.ErrClosed
	}
}

func (c *Client) readLoop() {
	defer c.readerClosed()
	for {
		var message wireMessage
		if err := c.conn.ReadJSON(&message); err != nil {
			return
		}
		if message.Method != "" {
			c.applyNative(message)
			continue
		}
		c.mu.Lock()
		wait := c.responses[string(message.ID)]
		delete(c.responses, string(message.ID))
		c.mu.Unlock()
		if wait.reply != nil {
			// Install the exact thread before reading notifications posted after the reply.
			if wait.attachesThread && message.Error == nil {
				message.attachError = c.attach(message.Result)
			}
			select {
			case wait.reply <- message:
			default:
			}
		}
	}
}

func (c *Client) readerClosed() {
	c.disconnect()
	c.mu.Lock()
	s := &c.state
	if s.threadID == "" || s.reportedStatus == "unknown" {
		c.mu.Unlock()
		return
	}
	s.sequence++
	event := adapter.Callback{Adapter: "codex", Event: "TransportClosed", SessionID: s.threadID, Status: "unknown",
		EventID: fmt.Sprintf("codex:%s:%d", c.connectionID, s.sequence)}
	c.mu.Unlock()
	c.observe(event)
}

func (c *Client) disconnect() {
	c.disconnectOnce.Do(func() {
		close(c.closed)
		if c.conn != nil {
			_ = c.conn.Close()
		}
		c.mu.Lock()
		c.state.disconnected = true
		c.state.prompts = nil
		c.mu.Unlock()
		c.signal()
	})
}

// Close terminates only the app-server process group started by this client.
func (c *Client) Close() {
	c.closeOnce.Do(func() {
		c.disconnect()
		select {
		case <-c.processDone:
			return
		default:
		}
		pid := c.process.Process.Pid
		_ = syscall.Kill(-pid, syscall.SIGTERM)
		timer := time.NewTimer(time.Second)
		defer timer.Stop()
		select {
		case <-c.processDone:
		case <-timer.C:
			_ = syscall.Kill(-pid, syscall.SIGKILL)
			<-c.processDone
		}
	})
}

// Changes coalesces snapshot notifications, leaving the latest native state available.
func (c *Client) Changes() <-chan struct{} { return c.changes }

// Done closes when the controller loses its app-server connection.
func (c *Client) Done() <-chan struct{} { return c.closed }

func (c *Client) signal() {
	select {
	case c.changes <- struct{}{}:
	default:
	}
}
