package hub

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"agent-teams/internal/store"
	"golang.org/x/sys/unix"
)

type listenerAddress struct{}

type ServerConfig struct {
	Database          string
	Socket            string
	Loopback          string
	Worker            func(context.Context, *Hub)
	AGYIdleProbe      AGYIdleProbe
	FeishuCreateGroup FeishuGroupCreator
	RoleLifecycle     RoleLifecycle
}

// Serve holds leases for both the database and the socket path. All processes
// share the database lease even if they choose different socket names.
func Serve(ctx context.Context, config ServerConfig) error {
	if config.Database == "" || config.Socket == "" {
		return fmt.Errorf("database and Unix socket paths are required")
	}
	if config.Loopback != "" {
		host, _, err := net.SplitHostPort(config.Loopback)
		if err != nil || !net.ParseIP(host).IsLoopback() {
			return fmt.Errorf("HTTP address must use an explicit loopback IP")
		}
	}
	database, err := canonicalPath(config.Database)
	if err != nil {
		return err
	}
	socket, err := canonicalPath(config.Socket)
	if err != nil {
		return err
	}
	dbLease, err := lease(database + ".lock")
	if err != nil {
		return fmt.Errorf("database lease: %w", err)
	}
	defer dbLease.Close()
	socketLease, err := lease(socket + ".lock")
	if err != nil {
		return fmt.Errorf("socket lease: %w", err)
	}
	defer socketLease.Close()
	if err := removeStaleSocket(socket); err != nil {
		return err
	}
	db, err := store.Open(ctx, database)
	if err != nil {
		return err
	}
	defer db.Close()
	h := New(db, config.FeishuCreateGroup)
	defer h.Close()
	h.roleLifecycle = config.RoleLifecycle
	if err := h.ReconcileStartup(ctx); err != nil {
		return err
	}

	local, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		return err
	}
	defer local.Close()
	if err := os.Chmod(socket, 0600); err != nil {
		return err
	}
	listeners := []net.Listener{local}
	if config.Loopback != "" {
		tcp, err := net.Listen("tcp", config.Loopback)
		if err != nil {
			return err
		}
		defer tcp.Close()
		listeners = append(listeners, tcp)
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	mux := http.NewServeMux()
	mux.Handle("/", NewHTTPHandler(h))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "database": database, "pid": os.Getpid()})
	})
	mux.HandleFunc("POST /v1/shutdown", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := r.Context().Value(listenerAddress{}).(*net.UnixAddr); !ok {
			http.NotFound(w, r)
			return
		}
		var input struct {
			Database string `json:"database"`
		}
		if err := decode(w, r, &input); err != nil {
			reply(w, 0, nil, err)
			return
		}
		expected, err := canonicalPath(input.Database)
		if input.Database == "" || err != nil || expected != database {
			reply(w, 0, nil, fmt.Errorf("%w: socket belongs to a different database", ErrConflict))
			return
		}
		success(w, nil)
		cancel()
	})
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second,
		BaseContext: func(listener net.Listener) context.Context {
			return context.WithValue(ctx, listenerAddress{}, listener.Addr())
		}}
	var autoSpawnAfter int64
	if config.RoleLifecycle != nil {
		autoSpawnAfter, err = h.autoSpawnCursor(ctx)
		if err != nil {
			return err
		}
	}
	var workers sync.WaitGroup
	failures := make(chan error, len(listeners)+1)
	for _, listener := range listeners {
		workers.Add(1)
		go func() {
			defer workers.Done()
			if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
				failures <- err
			}
		}()
	}
	workers.Add(1)
	go func() {
		defer workers.Done()
		if err := h.RunDeadlines(ctx); err != nil && !errors.Is(err, context.Canceled) {
			failures <- err
		}
	}()

	if config.RoleLifecycle != nil {
		workers.Add(1)
		go func() {
			defer workers.Done()
			if err := h.RunAutoSpawn(ctx, autoSpawnAfter); err != nil && ctx.Err() == nil {
				log.Printf("auto-spawn observer ended: %v", err)
			}
		}()
	}

	if config.AGYIdleProbe != nil {
		workers.Add(1)
		go func() {
			defer workers.Done()
			if err := h.runAGYIdleRecovery(ctx, config.AGYIdleProbe); err != nil && ctx.Err() == nil {
				log.Printf("AGY idle observer ended: %v", err)
			}
		}()
	}

	if config.Worker != nil {
		workers.Add(1)
		go func() {
			defer workers.Done()
			config.Worker(ctx, h)
		}()
	}

	var failure error
	select {
	case <-ctx.Done():
	case failure = <-failures:
	}
	cancel()
	shutdown, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	err = server.Shutdown(shutdown)
	if err != nil {
		_ = server.Close()
	}
	workers.Wait()
	return errors.Join(failure, err)
}

func canonicalPath(path string) (string, error) {
	full, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if info, err := os.Lstat(full); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("socket or database path is a symlink: %s", full)
	}
	resolved, err := filepath.EvalSymlinks(full)
	if err == nil {
		return resolved, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	dir, err := filepath.EvalSymlinks(filepath.Dir(full))
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, filepath.Base(full)), nil
}

func lease(path string) (*os.File, error) {
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_CREAT|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), path)
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("another instance holds %s: %w", path, err)
	}
	return file, nil
}

func removeStaleSocket(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("refusing to replace non-socket path %s", path)
	}
	conn, err := net.DialTimeout("unix", path, time.Second)
	if err == nil {
		_ = conn.Close()
		return fmt.Errorf("socket is already active: %s", path)
	}
	if !errors.Is(err, unix.ECONNREFUSED) && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("check existing socket: %w", err)
	}
	return os.Remove(path)
}
