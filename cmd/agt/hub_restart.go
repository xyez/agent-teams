package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
)

// restartHub serializes replacement with up/down and only operates on the
// control-plane process. Resident CLI processes reconnect on the same socket.
func (a *app) restartHub(ctx context.Context, args []string) error {
	if len(args) != 0 {
		return errors.New("usage: agt restart-hub")
	}
	lock, err := lockLifecycle(ctx, a.lifecycleLock())
	if err != nil {
		return err
	}
	defer lock.Close()

	stop, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := a.checkHub(stop); err != nil {
		return fmt.Errorf("check running hub: %w", err)
	}
	if err := a.shutdownHub(stop); err != nil {
		return err
	}
	if err := a.ensureHub(ctx); err != nil {
		return err
	}
	fmt.Fprintln(a.out, "hub: restarted")
	return nil
}

func (a *app) shutdownHub(ctx context.Context) error {
	db, err := filepath.EvalSymlinks(a.db)
	if err != nil {
		return err
	}
	if err := a.client.call(ctx, http.MethodPost, "/v1/shutdown", map[string]string{"database": db}, nil); err != nil {
		return fmt.Errorf("hub shutdown: %w", err)
	}
	fmt.Fprintln(a.out, "hub: shutdown acknowledged, waiting for lease")
	// Wait for the instance lease to be released, so the next up can start immediately.
	fd, err := unix.Open(db+".lock", unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	ticker := time.NewTicker(30 * time.Millisecond)
	defer ticker.Stop()
	for {
		err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			fmt.Fprintln(a.out, "hub: stopped")
			return nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}
