package hub

import (
	"context"
	"database/sql"
	"log"
	"time"

	"agent-teams/internal/adapter"
)

type discussionKey struct {
	workspace int64
	session   string
	step      int64
}

type discussionBatch struct {
	actor    Actor
	deadline time.Time
	turns    []adapter.DiscussionTurn
}

func (h *Hub) queueDiscussion(actor Actor, session string, turn adapter.DiscussionTurn) {
	h.discussionMu.Lock()
	defer h.discussionMu.Unlock()
	id := actor.WorkspaceID
	key := discussionKey{id, session, turn.StepIndex}
	if h.discussions == nil || h.discussionSeen[key] {
		return
	}
	h.discussionSeen[key] = true
	batch := h.discussions[id]
	if batch == nil {
		batch = &discussionBatch{}
		h.discussions[id] = batch
	}
	batch.actor = actor
	batch.turns = append(batch.turns, turn)
	if len(batch.turns) > 10 {
		batch.turns = batch.turns[1:]
	}
	batch.deadline = time.Now().Add(h.discussionDelay)
	// New deadlines can only move later. Recheck them when the first one fires.
	if h.discussionTimer == nil {
		h.discussionTimer = time.AfterFunc(h.discussionDelay, h.flushDiscussions)
	}
}

func (h *Hub) flushDiscussions() {
	h.discussionMu.Lock()
	if h.discussions == nil {
		h.discussionMu.Unlock()
		return
	}
	var due []*discussionBatch
	var next time.Time
	now := time.Now()
	for id, b := range h.discussions {
		if !b.deadline.After(now) {
			due = append(due, b)
			delete(h.discussions, id)
		} else if next.IsZero() || b.deadline.Before(next) {
			next = b.deadline
		}
	}
	if next.IsZero() {
		h.discussionTimer = nil
	} else {
		h.discussionTimer.Reset(time.Until(next))
	}
	h.discussionWrites.Add(1)
	h.discussionMu.Unlock()
	defer h.discussionWrites.Done()

	ctx := context.Background()
	for _, b := range due {
		// Share the text budget across all retained turns, keeping the 1:2 split.
		limit := 800 / len(b.turns)
		for i, t := range b.turns {
			user, lead := []rune(t.UserText), []rune(t.LeadText)
			b.turns[i].UserText = string(user[:min(limit, len(user))])
			b.turns[i].LeadText = string(lead[:min(2*limit, len(lead))])
		}
		data := map[string]any{"contract_version": 1, "turn_count": len(b.turns), "turns": b.turns}
		if err := h.store.Write(ctx, func(tx *sql.Tx) error {
			return event(ctx, tx, b.actor, "adapter", "lead.discussion", b.actor.WorkspaceID, "", currentTime(), data)
		}); err != nil {
			log.Printf("lead.discussion workspace %d: %v", b.actor.WorkspaceID, err)
		}
	}
}

// Close discards pending in-memory turns and waits for writes before store shutdown.
func (h *Hub) Close() {
	h.discussionMu.Lock()
	if h.discussionTimer != nil {
		h.discussionTimer.Stop()
		h.discussionTimer = nil
	}
	h.discussions = nil
	h.discussionSeen = nil
	h.discussionMu.Unlock()
	h.discussionWrites.Wait()
}
