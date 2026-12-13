package hub

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"agent-teams/internal/adapter"
)

func TestLeadDiscussionBatch(t *testing.T) {
	ctx := context.Background()
	h, ws, _, _ := roleLifecycleFixture(t)
	defer h.Close()
	h.discussionDelay = 100 * time.Millisecond
	docs, err := h.PutRole(ctx, Role{WorkspaceID: ws.ID, Name: "docs", CLI: "agy", Subscriptions: json.RawMessage(`{"events":["lead.discussion"]}`)})
	mustAuto(t, err)
	activate := func(id int64) Actor {
		a, err := h.Activate(ctx, Actor{WorkspaceID: ws.ID, RoleID: id}, InstanceSpec{Adapter: "agy", Status: "busy"}, nil)
		mustAuto(t, err)
		return a
	}
	id, err := h.PutRole(ctx, Role{WorkspaceID: ws.ID, Name: "commander", CLI: "agy", Policy: json.RawMessage(`{"commander":true}`)})
	mustAuto(t, err)
	lead := activate(id)
	send := func(a Actor, i int64) {
		_, err := h.ApplyCallback(ctx, a, adapter.Callback{
			Adapter: "agy", Event: "Stop", SessionID: "s", Stop: true, FullyIdle: true,
			DiscussionTurn: &adapter.DiscussionTurn{StepIndex: i, UserText: strings.Repeat("问", 300), LeadText: strings.Repeat("答", 600)},
		})
		mustAuto(t, err)
	}
	reader := activate(docs)
	var lastTurn time.Time
	for i := int64(1); i <= 11; i++ {
		lastTurn = time.Now()
		send(lead, i)
	}
	send(lead, 11)
	send(reader, 99)
	select {
	case <-h.store.Changed():
		if time.Since(lastTurn) < h.discussionDelay {
			t.Fatal("flushed before quiet period")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no discussion event")
	}
	inbox, err := h.Inbox(ctx, ws.ID, docs, 0, 10)
	mustAuto(t, err)
	if len(inbox) != 1 {
		t.Fatalf("inbox size %d", len(inbox))
	}
	var msg struct {
		Type string
		Data struct {
			Version int `json:"contract_version"`
			Count   int `json:"turn_count"`
			Turns   []adapter.DiscussionTurn
		}
	}
	mustAuto(t, json.Unmarshal(inbox[0].Payload, &msg))
	d := msg.Data
	if msg.Type != "lead.discussion" || d.Version != 1 || d.Count != 10 || len(d.Turns) != 10 {
		t.Fatalf("batch %s v%d %d/%d", msg.Type, d.Version, d.Count, len(d.Turns))
	}
	total := 0
	for i, turn := range d.Turns {
		if turn.StepIndex != int64(i+2) || turn.UserText == "" || turn.LeadText == "" {
			t.Fatalf("turn %d: %+v", i, turn)
		}
		total += utf8.RuneCountInString(turn.UserText + turn.LeadText)
	}
	if total > 2400 {
		t.Fatal(total)
	}
	send(lead, 11)
	if len(h.discussions) != 0 {
		t.Fatal("replayed turn after flush")
	}
	send(lead, 12)
	h.Close()
	if h.discussionTimer != nil || len(h.discussions) != 0 {
		t.Fatal("pending after Close")
	}
}
