package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"agent-teams/internal/adapter"
	"agent-teams/internal/adapter/codex"
	"agent-teams/internal/hub"
	"golang.org/x/sys/unix"
)

type codexAttachment struct {
	Hub        string        `json:"hub"`
	TUI        codex.Command `json:"tui"`
	Status     string        `json:"status"`
	ThreadID   string        `json:"thread_id"`
	CLIVersion string        `json:"cli_version"`
	Stage      string        `json:"stage,omitempty"`
}

func (a *app) codexSocket(workspace, role, generation int64) string {
	return filepath.Join(a.stateDir(), codexSocketName(workspace, role, generation))
}

func codexSocketName(workspace, role, generation int64) string {
	return fmt.Sprintf("c%d-%d-%d.sock", workspace, role, generation)
}

var errForeignController = errors.New("Codex controller belongs to a different hub")

func (a *app) codexAttachment(ctx context.Context, workspace, role, generation int64) (*codexAttachment, error) {
	socket := a.codexSocket(workspace, role, generation)
	control := newClient(socket)
	defer control.http.CloseIdleConnections()
	var attached codexAttachment
	err := control.call(ctx, http.MethodGet, "/attach", nil, &attached)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ECONNREFUSED) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if attached.Hub != a.socket {
		return nil, errForeignController
	}
	return &attached, nil
}

func (a *app) startCodex(ctx context.Context, workspace, role, generation int64, stage string, command []string) (*codexAttachment, error) {
	log := strings.TrimSuffix(a.codexSocket(workspace, role, generation), ".sock") + ".log"
	exited, err := startDetached(log, command)
	if err != nil {
		return nil, err
	}
	ticker := time.NewTicker(30 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case err := <-exited:
			return nil, fmt.Errorf("Codex controller exited (%v), see %s", err, log)
		case <-ctx.Done():
			return nil, fmt.Errorf("start Codex controller: %w, see %s", ctx.Err(), log)
		case <-ticker.C:
			attached, err := a.codexAttachment(ctx, workspace, role, generation)
			if attached != nil {
				if attached.Stage != stage {
					return nil, errors.New("Codex controller belongs to a previous staged launch; rerun agt up")
				}
				return attached, nil
			}
			if err != nil {
				return nil, err
			}
		}
	}
}

func (a *app) stopCodex(ctx context.Context, workspace, role, generation int64) error {
	attached, err := a.codexAttachment(ctx, workspace, role, generation)
	if attached == nil || err != nil {
		return err
	}
	socket := a.codexSocket(workspace, role, generation)
	control := newClient(socket)
	defer control.http.CloseIdleConnections()
	if err := control.call(ctx, http.MethodPost, "/down", nil, nil); err != nil {
		return err
	}
	lock, err := lockLifecycle(ctx, socket+".lock")
	if err == nil {
		err = lock.Close()
	}
	return err
}

func (a *app) codexControllers() ([]hub.Actor, error) {
	entries, err := os.ReadDir(a.stateDir())
	if err != nil {
		return nil, err
	}
	var controllers []hub.Actor
	for _, entry := range entries {
		if entry.Type()&os.ModeSocket == 0 {
			continue
		}
		var workspace, role, generation int64
		count, _ := fmt.Sscanf(entry.Name(), "c%d-%d-%d.sock", &workspace, &role, &generation)
		if count != 3 || workspace <= 0 || role <= 0 || generation <= 0 || entry.Name() != codexSocketName(workspace, role, generation) {
			continue
		}
		controllers = append(controllers, hub.Actor{WorkspaceID: workspace, RoleID: role, Generation: generation})
	}
	return controllers, nil
}

func (a *app) stopCodexControllers(ctx context.Context, workspace int64) error {
	controllers, err := a.codexControllers()
	if err != nil {
		return err
	}
	var failures []error
	for _, actor := range controllers {
		if actor.WorkspaceID != workspace {
			continue
		}
		if err := a.stopCodex(ctx, actor.WorkspaceID, actor.RoleID, actor.Generation); err != nil && !errors.Is(err, errForeignController) {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func (b *resident) serveCodex(ctx context.Context, cmd codex.Command, cursor int64, callbacks *adapter.Client, allowResponse bool, resumeSession string) error {
	binding := b.binding
	socket := b.a.codexSocket(binding.WorkspaceID, binding.RoleID, binding.Generation)
	lock, err := openLifecycleLock(socket + ".lock")
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return fmt.Errorf("another Codex controller owns the instance: %w", err)
	}

	if found, err := os.Lstat(socket); err == nil {
		if found.Mode()&os.ModeSocket == 0 {
			return errors.New("Codex controller path is not a Unix socket")
		}
		if err := os.Remove(socket); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var committed atomic.Bool
	stagePath := os.Getenv(stageEnv)
	deadline := time.Now().Add(10 * time.Second)
	if stagePath != "" {
		stage, err := readStage(stagePath, binding)
		if err != nil {
			return err
		}
		deadline = stage.Deadline
	} else {
		committed.Store(true)
	}
	defer func() {
		if committed.Load() {
			runtimeEnded(callbacks, "codex")
		}
	}()
	tui := cmd
	tui.Env = nil
	startup, cancelStartup := context.WithDeadline(ctx, deadline)
	native, err := codex.Start(startup, codex.Options{
		Server: cmd, TUI: tui, Stderr: os.Stderr, ThreadID: resumeSession,
		EnsureRollout: true,
		ObservationSink: func(ctx context.Context, cb adapter.Callback) (adapter.Result, error) {
			if !committed.Load() {
				return adapter.Result{Status: cb.Status}, nil
			}
			return callbacks.Apply(ctx, cb)
		},
		AllowNativeResponses: allowResponse,
	})
	cancelStartup()
	if err != nil {
		return err
	}
	defer native.Close()
	b.codex = native

	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		return err
	}
	defer listener.Close()
	if err := os.Chmod(socket, 0600); err != nil {
		return err
	}

	ctx, stop := context.WithCancel(ctx)
	defer stop()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /attach", func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-native.Done():
			http.Error(w, "native connection ended", http.StatusServiceUnavailable)
			return
		default:
		}
		w.Header().Set("Content-Type", "application/json")
		tui := native.TUI()
		snapshot := native.Snapshot()
		_ = json.NewEncoder(w).Encode(codexAttachment{Hub: binding.Socket, TUI: tui, Status: snapshot.Status, ThreadID: snapshot.ThreadID, CLIVersion: snapshot.CLIVersion, Stage: stagePath})
	})
	mux.HandleFunc("POST /down", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
		stop()
	})
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 2 * time.Second}
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	watchDone := make(chan error, 1)
	go func() {
		if stagePath != "" {
			if err := b.a.waitStageActivation(ctx, binding, os.Stderr); err != nil {
				watchDone <- err
				return
			}
			committed.Store(true)
			var snapshot hub.Recovery
			route := fmt.Sprintf("%s/recovery?generation=%d", b.roleRoute, binding.Generation)
			if err := b.a.client.call(ctx, http.MethodGet, route, nil, &snapshot); err != nil {
				watchDone <- err
				return
			}
			cursor = snapshot.EventSeq
		}
		snapshot := native.Snapshot()
		if _, err := callbacks.Apply(ctx, adapter.Callback{
			Adapter: "codex", Event: "RuntimeStarted", SessionID: snapshot.ThreadID,
			Capabilities: codex.Capabilities(snapshot.CLIVersion),
		}); err != nil {
			watchDone <- err
			return
		}
		// Publish authoritative native observations missed prior to commit.
		if err := native.RepublishStatus(ctx); err != nil {
			fmt.Fprintln(os.Stderr, "agt initial Codex observation:", err)
		}
		b.watch(ctx, cursor)
		watchDone <- nil
	}()
	var result error
	select {
	case <-ctx.Done():
	case <-native.Done():
	case err := <-serverDone:
		if !errors.Is(err, http.ErrServerClosed) {
			result = err
		}
	case err := <-watchDone:
		result = err
		watchDone = nil
	}
	stop()
	if watchDone != nil {
		<-watchDone
	}

	grace, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	return errors.Join(result, server.Shutdown(grace))
}
