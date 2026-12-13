package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"agent-teams/internal/adapter"
	"agent-teams/internal/adapter/codex"
	"agent-teams/internal/hub"
	"agent-teams/internal/tmux"
)

func (a *app) runInstance(ctx context.Context, args []string, command string) error {
	if len(args) != 2 || a.workspace < 1 {
		return errors.New("a managed instance requires a workspace, role, and generation")
	}
	roleID, _ := strconv.ParseInt(args[0], 10, 64)
	generation, _ := strconv.ParseInt(args[1], 10, 64)
	binding := adapter.Binding{WorkspaceID: a.workspace, RoleID: roleID, Generation: generation, Socket: a.socket}
	if err := binding.Validate(); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGHUP)
	defer stop()

	roleRoute := fmt.Sprintf("/v1/workspaces/%d/roles/%d", binding.WorkspaceID, binding.RoleID)
	var ws hub.Workspace
	if err := a.client.call(ctx, http.MethodGet, fmt.Sprintf("/v1/workspaces/%d", binding.WorkspaceID), nil, &ws); err != nil {
		return err
	}
	var role hub.Role
	if err := a.client.call(ctx, http.MethodGet, roleRoute, nil, &role); err != nil {
		return err
	}
	staged := os.Getenv("AGT_STAGE_DIR") != ""
	if staged {
		var err error
		role, err = a.stageRole(ctx, binding, ws, role)
		if err != nil {
			return err
		}
	} else if role.CurrentGeneration != binding.Generation {
		return fmt.Errorf("role generation changed to %d", role.CurrentGeneration)
	}
	var config roleConfig
	if err := json.Unmarshal(role.Policy, &config); err != nil {
		return err
	}
	if err := config.ValidateModel(); err != nil {
		return err
	}
	if err := config.ValidateToolProfile(); err != nil {
		return err
	}
	if (command != "run-role") != (role.CLI == "codex") {
		return fmt.Errorf("invalid runtime for %s", role.CLI)
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	dir := a.instanceDir(ws.ID, role.ID, binding.Generation)
	launch := hub.LaunchContext{CWD: ws.Root}
	if raw, err := os.ReadFile(filepath.Join(dir, "launch-context.json")); err == nil {
		if err := json.Unmarshal(raw, &launch); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	} else if config.WorktreeRepo != "" {
		return err
	}
	var env []string
	for key, value := range config.Env {
		env = append(env, key+"="+value)
	}
	if staged {
		env = append(env, stageEnv+"="+os.Getenv(stageEnv))
	}
	if command == "run-tui" {
		for key, value := range binding.Env() {
			env = append(env, key+"="+value)
		}
		attached, err := a.codexAttachment(ctx, ws.ID, role.ID, binding.Generation)
		if err != nil {
			return err
		}
		if attached == nil {
			return errors.New("Codex controller unavailable; run agt up")
		}
		run := nativeCommand(ctx, attached.TUI.Executable, attached.TUI.Args, launch.CWD, append(env, attached.TUI.Env...))
		if !staged {
			return run.Run()
		}
		if err := run.Start(); err != nil {
			return err
		}
		if err := markStageTUIReady(); err != nil {
			stop()
			_ = run.Wait()
			return err
		}
		return run.Wait()
	}

	var managed adapter.Managed
	raw, err := os.ReadFile(filepath.Join(dir, "native-launch.json"))
	if err == nil {
		if err := json.Unmarshal(raw, &managed); err != nil {
			return err
		}
	} else if errors.Is(err, os.ErrNotExist) {
		// Existing generations predate the saved command.
		vendor := nativeHooks(role.CLI)
		if vendor == nil {
			return fmt.Errorf("unsupported CLI %q", role.CLI)
		}
		managed, err = vendor.Configure(adapter.LaunchSpec{
			Model: config.Model, ToolProfile: config.ToolProfile, ResumeSession: launch.ResumeSession, Commander: config.Commander, Binding: binding, ConfigDir: dir, WorkspaceDir: launch.CWD, PolicyPath: launchPolicyPath(launch), NativeProgram: config.Program, NativeHome: config.Env["HOME"],
			HookProgram: exe, HookArgs: []string{"hook"}, MCPProgram: filepath.Join(filepath.Dir(exe), "agt-mcp"),
		})
	}
	if err != nil {
		return err
	}
	for key, value := range managed.Env {
		env = append(env, key+"="+value)
	}
	codexArgs := config.Args
	if command == "run-codex" {
		codexArgs, env, err = codex.ManagedAccountLaunch(managed.Program, codexArgs, env, dir, managed.Args, managed.FinalArgs)
		if err != nil {
			return err
		}
	}

	nativeCallbacks := adapter.NewClient(binding)
	defer nativeCallbacks.Close()

	m, err := a.tmux(ws)
	if err != nil {
		return err
	}
	active := &resident{a: a, binding: binding, roleRoute: roleRoute, role: role, tmux: m, diagnostics: os.Stderr}
	if command == "run-role" {
		// AGT and the native TUI share a PTY. Diagnostics written to it can
		// overwrite the rendered composer while a reminder is being verified.
		log, err := os.OpenFile(filepath.Join(dir, "runtime.log"), os.O_WRONLY|os.O_CREATE|os.O_APPEND|syscall.O_NOFOLLOW, 0600)
		if err != nil {
			return fmt.Errorf("open runtime log: %w", err)
		}
		defer log.Close()
		active.diagnostics = log
	}
	var snapshot hub.Recovery
	readRecovery := func() error {
		return a.client.call(ctx, http.MethodGet, roleRoute+"/recovery?generation="+strconv.FormatInt(binding.Generation, 10), nil, &snapshot)
	}
	if !staged {
		if err := readRecovery(); err != nil {
			return err
		}
	}
	if command == "run-codex" {
		if !codex.IsAccountRun(codexArgs) {
			codexArgs = append(append([]string(nil), codexArgs...), managed.Args...)
			codexArgs = append(codexArgs, managed.FinalArgs...)
		}
		cmd := codex.Command{Executable: managed.Program, Args: codexArgs, Env: env, Dir: launch.CWD}
		return active.serveCodex(ctx, cmd, snapshot.EventSeq, nativeCallbacks, config.CodexNativeResponse, launch.ResumeSession)
	}
	committed := !staged
	defer func() {
		if committed {
			runtimeEnded(nativeCallbacks, role.CLI)
		}
	}()
	program := managed.Program
	params := nativeRoleArgs(managed, config.Args)
	run := nativeCommand(ctx, program, params, launch.CWD, env)
	if err := run.Start(); err != nil {
		return err
	}
	exited := make(chan error, 1)
	go func() { exited <- run.Wait() }()
	if staged {
		ready := make(chan error, 1)
		go func() { ready <- a.waitStageActivation(ctx, binding, active.diagnostics) }()
		select {
		case err := <-exited:
			if err == nil {
				err = errors.New("native CLI exited before activation")
			}
			return err
		case err := <-ready:
			if err != nil {
				stop()
				<-exited
				return err
			}
		}
		committed = true
		if err := readRecovery(); err != nil {
			stop()
			<-exited
			return err
		}
	}
	done := make(chan struct{})
	go func() { defer close(done); active.watch(ctx, snapshot.EventSeq) }()
	err = <-exited
	stop()
	<-done
	return err
}

func nativeCommand(ctx context.Context, program string, params []string, root string, env []string) *exec.Cmd {
	run := exec.CommandContext(ctx, program, params...)
	run.Dir = root
	run.Env = append(os.Environ(), env...)
	run.Stdin, run.Stdout, run.Stderr = os.Stdin, os.Stdout, os.Stderr
	return run
}

type reminderTerminal interface {
	Lookup(context.Context, string) (tmux.Binding, error)
	Remind(context.Context, string, string) (string, error)
	RemindAdopted(context.Context, string, string) (string, error)
	AdoptedIdleEvidence(context.Context, string, tmux.Binding, string) string
}

type resident struct {
	a           *app
	binding     adapter.Binding
	roleRoute   string
	role        hub.Role
	tmux        reminderTerminal
	codex       *codex.Client
	activation  reminderActivation
	retryAt     time.Time
	draftBatch  []int64
	draftDue    time.Time
	diagnostics io.Writer
	adopted     *adoptedReminder
}

type residentEvent struct {
	Seq        int64           `json:"seq"`
	RoleID     int64           `json:"role_id"`
	Generation int64           `json:"generation"`
	Type       string          `json:"type"`
	EntityID   int64           `json:"entity_id"`
	Data       json.RawMessage `json:"data"`
}

func (b *resident) watch(ctx context.Context, cursor int64) {
	// The subscription is state-free and resumes from the last processed seq if
	// the hub was restarted while the owned native process remained attached.
	for ctx.Err() == nil {
		b.remind(ctx)
		if err := b.watchEvents(ctx, &cursor); err != nil && ctx.Err() == nil {
			fmt.Fprintln(b.diagnostics, "agt event subscription:", err)
		}
		if b.adopted != nil {
			pane, err := b.tmux.Lookup(ctx, tmux.RoleTarget(b.binding.WorkspaceID, b.binding.RoleID))
			if errors.Is(err, tmux.ErrMissing) || err == nil && (pane.Dead || pane.PID != strconv.FormatInt(b.adopted.process.PanePID, 10)) {
				return
			}
		}
		timer := time.NewTimer(time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (b *resident) watchEvents(ctx context.Context, cursor *int64) error {
	route := fmt.Sprintf("/v1/workspaces/%d/events/subscribe?after=%d", b.binding.WorkspaceID, *cursor)
	streamCtx, stop := context.WithCancel(ctx)
	defer stop()
	alarm := time.AfterFunc(time.Hour, stop)
	alarm.Stop()
	defer alarm.Stop()
	armRetry := func() {
		if !b.retryAt.IsZero() {
			alarm.Reset(time.Until(b.retryAt))
		}
	}
	armRetry()
	req, err := http.NewRequestWithContext(streamCtx, http.MethodGet, "http://agt"+route, nil)
	if err != nil {
		return err
	}
	resp, err := b.a.client.http.Do(req)
	if err != nil {
		if streamCtx.Err() != nil && ctx.Err() == nil {
			return nil
		}
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("stream returned HTTP %d", resp.StatusCode)
	}
	lines := bufio.NewScanner(resp.Body)
	lines.Buffer(make([]byte, 4096), 2<<20)
	for lines.Scan() {
		data, ok := strings.CutPrefix(lines.Text(), "data: ")
		if !ok {
			continue
		}
		var event residentEvent
		if err := json.Unmarshal([]byte(data), &event); err != nil {
			return err
		}
		switch event.Type {
		case "message.queued":
			var queued struct {
				Recipient int64 `json:"recipient_role_id"`
			}
			if json.Unmarshal(event.Data, &queued) == nil && queued.Recipient == b.binding.RoleID {
				b.remind(ctx)
			}
		case "instance.callback":
			var change struct {
				Status string `json:"status"`
			}
			if event.RoleID == b.binding.RoleID && event.Generation == b.binding.Generation &&
				json.Unmarshal(event.Data, &change) == nil {
				if change.Status == "idle" {
					b.remind(ctx)
				} else if change.Status != "" {
					b.clearDraftRecheck()
				}
			}
		case "instance.pane_bound":
			if event.RoleID == b.binding.RoleID && event.Generation == b.binding.Generation {
				b.remind(ctx)
			}
		case "instance.observation_lost":
			if event.RoleID == b.binding.RoleID && event.Generation == b.binding.Generation {
				if b.codex != nil {
					if err := b.codex.RepublishStatus(ctx); err != nil {
						return err
					}
				} else {
					fmt.Fprintln(b.diagnostics, "agt: Hub restarted. Wait for a fresh native Stop, or after checking this pane is stopped, use agt recycle --role", b.binding.RoleID, "--confirm-stopped")
				}
			}
		case "prompt.responding":
			if event.RoleID == b.binding.RoleID && event.Generation == b.binding.Generation && b.codex != nil {
				if err := b.respond(ctx, event.EntityID); err != nil {
					return fmt.Errorf("native prompt #%d remains pending: %w", event.EntityID, err)
				}
			}
		}
		*cursor = event.Seq
		alarm.Stop()
		armRetry()
	}
	if streamCtx.Err() != nil && ctx.Err() == nil {
		return nil
	}
	return lines.Err()
}

const (
	activationDelay   = 2 * time.Second
	draftRecheckDelay = 5 * time.Second
)

type activationReceipt struct {
	message int64
	hub.Activation
}

type reminderActivation struct {
	receipts  []activationReceipt
	uncertain []int64
}

type reminderController interface {
	Remind(context.Context) (string, error)
	ReconcileReminder() (string, error, bool)
}

func (a *reminderActivation) codexReminder(ctx context.Context, native reminderController, pending []int64) {
	if len(a.uncertain) > 0 {
		turn, err, observed := native.ReconcileReminder()
		if !observed {
			return
		}
		if turn != "" && err == nil || errors.Is(err, codex.ErrReminderRejected) {
			a.record(a.uncertain, err)
			a.uncertain = nil
		}
		return
	}
	turn, err := native.Remind(ctx)
	if errors.Is(err, codex.ErrNotIdle) {
		return
	}
	if turn != "" && err == nil || errors.Is(err, codex.ErrReminderRejected) {
		a.record(pending, err)
		return
	}
	a.uncertain = pending
	fmt.Fprintln(os.Stderr, "agt reminder outcome unknown; waiting for native reconciliation:", err)
}

func (a *reminderActivation) record(messages []int64, err error) {
	now := time.Now()
	for _, id := range messages {
		receipt := activationReceipt{message: id, Activation: hub.Activation{Attempt: int(now.UnixNano())}}
		if err != nil {
			retry := now.Add(activationDelay)
			receipt.Error, receipt.RetryAt = err.Error(), &retry
		}
		a.receipts = append(a.receipts, receipt)
	}
}

func (a *reminderActivation) flush(write func(activationReceipt) error) error {
	for len(a.receipts) > 0 {
		if err := write(a.receipts[0]); err != nil {
			return err
		}
		a.receipts = a.receipts[1:]
	}
	return nil
}

func (b *resident) remind(ctx context.Context) {
	b.retryAt = time.Time{}
	if err := b.dispatchReminder(ctx); err != nil && ctx.Err() == nil {
		fmt.Fprintln(b.diagnostics, "agt reminder:", err)
		b.schedule(time.Now().Add(activationDelay))
	}
	b.armDraftRecheck(time.Now())
}

func (b *resident) schedule(when time.Time) {
	if b.retryAt.IsZero() || when.Before(b.retryAt) {
		b.retryAt = when
	}
}

// recheckDraft gives the same pending batch one delayed observation. An earlier
// event can observe it again without postponing or replenishing that reminder.
func (b *resident) recheckDraft(pending []int64, now time.Time) {
	if !slices.Equal(b.draftBatch, pending) {
		b.draftBatch = slices.Clone(pending)
		b.draftDue = now.Add(draftRecheckDelay)
	}
}

func (b *resident) armDraftRecheck(now time.Time) {
	if now.Before(b.draftDue) {
		b.schedule(b.draftDue)
	}
}

func (b *resident) clearDraftRecheck() {
	b.draftBatch = nil
	b.draftDue = time.Time{}
}

func (b *resident) call(ctx context.Context, method, path string, input, output any) error {
	budget, stop := context.WithTimeout(ctx, 3*time.Second)
	defer stop()
	return b.a.client.call(budget, method, path, input, output)
}

func (b *resident) dispatchReminder(ctx context.Context) error {
	lock, err := lockLifecycle(ctx, b.a.lifecycleLock())
	if err != nil {
		return err
	}
	defer lock.Close()
	flush := func() error {
		return b.activation.flush(func(receipt activationReceipt) error {
			path := fmt.Sprintf("/v1/workspaces/%d/messages/%d/activation", b.binding.WorkspaceID, receipt.message)
			body := struct {
				RoleID     int64 `json:"role_id"`
				Generation int64 `json:"generation"`
				hub.Activation
			}{b.binding.RoleID, b.binding.Generation, receipt.Activation}
			if receipt.RetryAt != nil {
				b.schedule(*receipt.RetryAt)
			}
			return b.call(ctx, http.MethodPost, path, body, nil)
		})
	}
	if err := flush(); err != nil {
		return err
	}
	if len(b.activation.uncertain) > 0 {
		b.activation.codexReminder(ctx, b.codex, nil)
		if err := flush(); err != nil {
			return err
		}
		if len(b.activation.uncertain) > 0 {
			waiting, err := b.pendingMessages(ctx)
			if err != nil {
				return err
			}
			for _, id := range b.activation.uncertain {
				if slices.Contains(waiting, id) {
					b.schedule(time.Now().Add(activationDelay))
					return nil
				}
			}
			b.activation.uncertain = nil // The relevant inbox work was pulled or acted.
		}
	}
	var current currentInstance
	if err := b.call(ctx, http.MethodGet, b.roleRoute+"/instances/current", nil, &current); err != nil {
		return err
	}
	if current.Generation != b.binding.Generation || current.Pane == "" || current.Status == "offline" {
		if b.adopted != nil {
			b.adopted.stop()
		}
		b.clearDraftRecheck()
		return nil
	}
	if current.Status != "idle" && (b.adopted == nil || current.Status != "unknown" && current.Status != "busy") {
		b.clearDraftRecheck()
		return nil
	}
	role := tmux.RoleTarget(b.binding.WorkspaceID, b.binding.RoleID)
	pane, err := b.tmux.Lookup(ctx, role)
	if err != nil || pane.Dead || pane.Pane != current.Pane ||
		pane.Generation != tmux.GenerationBinding(b.binding.WorkspaceID, b.binding.RoleID, b.binding.Generation) ||
		b.adopted != nil && pane.PID != strconv.FormatInt(b.adopted.process.PanePID, 10) {
		if b.adopted != nil && (errors.Is(err, tmux.ErrMissing) || err == nil) {
			b.adopted.stop()
		}
		return nil
	}
	pending, err := b.pendingMessages(ctx)
	if err != nil {
		return err
	}
	if len(pending) == 0 {
		b.clearDraftRecheck()
		return nil
	}
	if b.codex != nil {
		budget, stop := context.WithTimeout(ctx, 3*time.Second)
		b.activation.codexReminder(budget, b.codex, pending)
		stop()
		if len(b.activation.uncertain) > 0 {
			b.schedule(time.Now().Add(activationDelay))
		}
	} else {
		var result string
		if b.adopted != nil {
			ready, readyErr := b.adoptedReady(ctx, role, pane)
			if readyErr != nil || !ready {
				return readyErr
			}
			result, err = b.tmux.RemindAdopted(ctx, role, b.role.CLI)
		} else {
			result, err = b.tmux.Remind(ctx, role, b.role.CLI)
		}
		if err != nil {
			return err
		}
		if result == tmux.ReminderDraft || (result == tmux.ReminderAmbiguous && current.Status == "idle" && b.role.CLI != "codex") {
			b.recheckDraft(pending, time.Now())
		}
		if result != tmux.ReminderSent {
			return nil
		}
		if b.adopted != nil {
			b.adopted.frame = ""
		}
		b.clearDraftRecheck()
		b.activation.record(pending, nil)
	}
	return flush()
}

func (b *resident) pendingMessages(ctx context.Context) ([]int64, error) {
	var pending []int64
	var after int64
	now := time.Now()
	const limit = 100
	for {
		var page []struct {
			ID                 int64     `json:"id"`
			State              string    `json:"state"`
			NotifiedGeneration int64     `json:"notified_generation"`
			RetryAt            time.Time `json:"retry_at"`
		}
		path := fmt.Sprintf("%s/inbox?generation=%d&after=%d&limit=%d", b.roleRoute, b.binding.Generation, after, limit)
		if err := b.call(ctx, http.MethodGet, path, nil, &page); err != nil {
			return nil, err
		}
		for _, message := range page {
			if message.State == "queued" || message.State == "notified" && message.NotifiedGeneration != b.binding.Generation {
				if !message.RetryAt.After(now) || len(b.activation.uncertain) > 0 {
					pending = append(pending, message.ID)
				} else {
					b.schedule(message.RetryAt)
				}
			}
			after = message.ID
		}
		if len(page) < limit {
			return pending, nil
		}
	}
}

func (b *resident) respond(ctx context.Context, id int64) error {
	var prompts []hub.Prompt
	path := fmt.Sprintf("%s/prompts?generation=%d&after=%d&limit=1", b.roleRoute, b.binding.Generation, id-1)
	if err := b.call(ctx, http.MethodGet, path, nil, &prompts); err != nil {
		return err
	}
	if len(prompts) != 1 || prompts[0].ID != id || prompts[0].State != "responding" || prompts[0].ManualOnly {
		return nil
	}
	prompt := prompts[0]
	var answer struct {
		Decision string              `json:"decision"`
		Answers  map[string][]string `json:"answers"`
	}
	if err := json.Unmarshal(prompt.Answer, &answer); err != nil {
		return err
	}
	for _, native := range b.codex.Snapshot().Pending {
		if native.ConnectionID == prompt.NativeScope && native.RequestID == prompt.NativeID {
			if native.Submitted {
				return errors.New("native response awaits confirmation; it will not be sent again")
			}
			if err := b.codex.ResolvePrompt(ctx, native, answer.Decision, answer.Answers); err != nil {
				return err
			}
			return errors.New("native response sent; waiting for confirmation")
		}
	}
	reconciled, err := b.codex.ReconcilePrompt(ctx, prompt.NativeScope, prompt.NativeID)
	if err != nil {
		return err
	}
	if reconciled {
		return nil
	}
	return errors.New("request is no longer pending on the bound native connection; verify it in the native terminal")
}

func runtimeEnded(client *adapter.Client, vendor string) {
	grace, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := client.Apply(grace, adapter.Callback{Adapter: vendor, Event: "RuntimeEnded", Status: "offline"}); err != nil {
		fmt.Fprintln(os.Stderr, "agt runtime exit status:", err)
	}
}

// Native restrictions follow user arguments; ordinary argument order is unchanged.
func nativeRoleArgs(managed adapter.Managed, args []string) []string {
	params := append([]string(nil), managed.Args...)
	params = append(params, args...)
	return append(params, managed.FinalArgs...)
}
