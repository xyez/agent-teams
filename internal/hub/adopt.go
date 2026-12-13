package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
)

var nativePaneID = regexp.MustCompile(`^%[0-9]+$`)

// AdoptedProcess records the native pane identity observed at adoption time.
type AdoptedProcess struct {
	Adopted       bool  `json:"adopted"`
	TmuxServerPID int64 `json:"tmux_server_pid"`
	PanePID       int64 `json:"pane_pid"`
}

func (h *Hub) adoptInstance(ctx context.Context, previous Actor, spec InstanceSpec, activation InstanceActivation) (Actor, error) {
	var process AdoptedProcess
	if !nativePaneID.MatchString(spec.Pane) || !filepath.IsAbs(spec.Launch.CWD) ||
		json.Unmarshal(spec.Process, &process) != nil || process.TmuxServerPID < 1 || process.PanePID < 1 {
		return Actor{}, fmt.Errorf("%w: a live native pane, absolute directory and process identity are required", ErrInvalid)
	}
	switch spec.Adapter {
	case "codex", "claude", "agy":
	default:
		return Actor{}, fmt.Errorf("%w: unsupported native adapter %q", ErrInvalid, spec.Adapter)
	}
	process.Adopted = true
	spec.Process, _ = json.Marshal(process)
	spec.Status = "unknown"
	spec.CLISession = ""
	activation.Role = nil
	activation.ConfirmedStopped = false
	activation.adopted = true

	var handoff json.RawMessage
	if previous.Generation > 0 {
		handoff = json.RawMessage(`{"reason":"native_pane_adopted"}`)
	}
	return h.activate(ctx, previous, spec, handoff, activation)
}
