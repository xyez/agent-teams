package codex

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

func (c *Client) ensureRollout(ctx context.Context) error {
	c.mu.Lock()
	path, id, status := c.state.rolloutPath, c.state.threadID, c.state.status()
	c.mu.Unlock()
	if !filepath.IsAbs(path) {
		return errors.New("codex: fresh thread did not provide a local rollout path")
	}
	if _, err := os.Stat(path); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("codex: inspect rollout: %w", err)
	}
	if status != "idle" {
		return fmt.Errorf("codex: cannot initialize the rollout of a fresh %s thread", status)
	}
	// Native inject_items persists a context entry without issuing a model turn.
	item := map[string]any{"type": "message", "role": "developer", "content": []map[string]string{{"type": "input_text", "text": "AGT managed session."}}}
	if err := c.request(ctx, "thread/inject_items", map[string]any{"threadId": id, "items": []any{item}}, nil); err != nil {
		return fmt.Errorf("codex: persist fresh thread: %w", err)
	}
	if _, err := os.Stat(path); err != nil {
		return fmt.Errorf("codex: verify fresh rollout: %w", err)
	}
	return nil
}
