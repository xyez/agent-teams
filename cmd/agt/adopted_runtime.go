package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"agent-teams/internal/adapter"
	"agent-teams/internal/hub"
	"agent-teams/internal/tmux"
	"golang.org/x/sys/unix"
)

func (a *app) runAdopted(ctx context.Context, args []string) error {
	if len(args) != 2 {
		return errors.New("adopted observer requires role and generation")
	}
	roleID, _ := strconv.ParseInt(args[0], 10, 64)
	generation, _ := strconv.ParseInt(args[1], 10, 64)
	binding := adapter.Binding{WorkspaceID: a.workspace, RoleID: roleID, Generation: generation, Socket: a.socket}
	if err := binding.Validate(); err != nil {
		return err
	}
	dir := a.instanceDir(binding.WorkspaceID, roleID, generation)
	lock, err := openLifecycleLock(filepath.Join(dir, "observer.lock"))
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil
		}
		return err
	}
	route := fmt.Sprintf("/v1/workspaces/%d/roles/%d", binding.WorkspaceID, roleID)
	var current currentInstance
	if err := a.client.call(ctx, http.MethodGet, route+"/instances/current", nil, &current); err != nil {
		return err
	}
	var process hub.AdoptedProcess
	if err := json.Unmarshal(current.Process, &process); err != nil {
		return err
	}
	if current.Generation != generation || !process.Adopted {
		return errors.New("adopted observer does not own the current generation")
	}
	var ws hub.Workspace
	if err := a.client.call(ctx, http.MethodGet, fmt.Sprintf("/v1/workspaces/%d", binding.WorkspaceID), nil, &ws); err != nil {
		return err
	}
	m, err := a.tmux(ws, current.Launch.CWD)
	if err != nil {
		return err
	}
	target := tmux.RoleTarget(binding.WorkspaceID, roleID)
	pane, err := m.Lookup(ctx, target)
	if err != nil {
		return err
	}
	if pane.Dead || pane.Pane != current.Pane || pane.PID != strconv.FormatInt(process.PanePID, 10) ||
		pane.Generation != tmux.GenerationBinding(binding.WorkspaceID, roleID, generation) {
		return errors.New("adopted observer pane has changed")
	}
	var recovery hub.Recovery
	if err := a.client.call(ctx, http.MethodGet, fmt.Sprintf("%s/recovery?generation=%d", route, generation), nil, &recovery); err != nil {
		return err
	}
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	resident := &resident{a: a, binding: binding, roleRoute: route, role: hub.Role{CLI: current.Adapter}, tmux: m,
		diagnostics: os.Stderr, adopted: &adoptedReminder{process: process, stop: stop}}
	resident.watch(ctx, recovery.EventSeq)
	return nil
}

type adoptedReminder struct {
	process hub.AdoptedProcess
	stop    context.CancelFunc
	frame   string
	since   time.Time
}

// A legacy client may have no AGT hooks. Require repeat stable native
// observation and no open prompt, then let tmux independently guard the send.
func (b *resident) adoptedReady(ctx context.Context, role string, pane tmux.Binding) (bool, error) {
	var prompts []hub.Prompt
	route := fmt.Sprintf("%s/prompts?generation=%d&limit=1", b.roleRoute, b.binding.Generation)
	if err := b.call(ctx, http.MethodGet, route, nil, &prompts); err != nil {
		return false, err
	}
	frame := ""
	if len(prompts) == 0 {
		frame = b.tmux.AdoptedIdleEvidence(ctx, role, pane, b.role.CLI)
	}
	now := time.Now()
	if frame != b.adopted.frame {
		b.adopted.frame, b.adopted.since = frame, now
	}
	if frame == "" || now.Sub(b.adopted.since) < activationDelay {
		b.schedule(now.Add(activationDelay))
		return false, nil
	}
	return true, nil
}

func (a *app) inbox(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("agt inbox", flag.ContinueOnError)
	ack := flags.Int64("ack", 0, "acknowledge one pulled message")
	act := flags.Int64("act", 0, "settle one pulled notification or terminal-task message")
	if err := parse(flags, args); err != nil {
		return err
	}
	var hasAck, hasAct bool
	flags.Visit(func(flag *flag.Flag) { hasAck = hasAck || flag.Name == "ack"; hasAct = hasAct || flag.Name == "act" })
	if hasAck && hasAct {
		return errors.New("use --ack or --act, not both")
	}
	if hasAct && *act < 1 {
		return errors.New("--act requires a positive message ID")
	}
	b, found, err := adapter.ResolveBinding(ctx)
	if err != nil {
		return err
	}
	if !found {
		return errors.New("agt inbox requires an AGT-bound pane or explicit role environment")
	}
	c := newClient(b.Socket)
	defer c.http.CloseIdleConnections()
	base := fmt.Sprintf("/v1/workspaces/%d", b.WorkspaceID)
	if hasAct {
		return c.call(ctx, http.MethodPost, base+"/messages/act", map[string]any{"role_id": b.RoleID, "generation": b.Generation, "ids": []int64{*act}}, nil)
	}
	if *ack != 0 {
		return c.call(ctx, http.MethodPost, base+"/messages/ack",
			map[string]any{"role_id": b.RoleID, "generation": b.Generation, "ids": []int64{*ack}}, nil)
	}
	var rows json.RawMessage
	if err := c.call(ctx, http.MethodGet, fmt.Sprintf("%s/roles/%d/inbox?generation=%d&limit=100", base, b.RoleID, b.Generation), nil, &rows); err != nil {
		return err
	}
	return a.print(rows)
}
