package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agent-teams/internal/adapter"
	"agent-teams/internal/adapter/codex"
	"agent-teams/internal/hub"
	"agent-teams/internal/store"
	"agent-teams/internal/tmux"
)

type scriptedReminder struct {
	calls int
	turn  string
	err   error
	late  bool
}

func (s *scriptedReminder) Remind(context.Context) (string, error) {
	s.calls++
	return s.turn, s.err
}

func (s *scriptedReminder) ReconcileReminder() (string, error, bool) {
	return s.turn, s.err, s.late
}

func TestReminderRejectionRemainsRetryable(t *testing.T) {
	activation := reminderActivation{}
	native := scriptedReminder{err: codex.ErrReminderRejected}
	activation.codexReminder(context.Background(), &native, []int64{19})
	if native.calls != 1 || len(activation.uncertain) != 0 || len(activation.receipts) != 1 {
		t.Fatalf("unexpected rejected reminder state: %+v %+v", native, activation)
	}
	first := activation.receipts[0]
	if first.RetryAt == nil || first.Error == "" || first.message != 19 {
		t.Fatalf("rejection must have a failure/due receipt: %+v", first)
	}
	if err := activation.flush(func(activationReceipt) error { return nil }); err != nil {
		t.Fatal(err)
	}
	native.turn, native.err = "accepted", nil
	activation.codexReminder(context.Background(), &native, []int64{19})
	if native.calls != 2 || len(activation.receipts) != 1 || activation.receipts[0].Error != "" {
		t.Fatalf("retry did not confirm the original queued message: %+v %+v", native, activation)
	}
}

func TestReminderDisconnectAndReceiptRecoveryDoNotResubmit(t *testing.T) {
	activation := reminderActivation{}
	native := scriptedReminder{err: io.ErrUnexpectedEOF}
	activation.codexReminder(context.Background(), &native, []int64{23})
	activation.codexReminder(context.Background(), &native, []int64{23})
	if native.calls != 1 || len(activation.uncertain) != 1 || len(activation.receipts) != 0 {
		t.Fatalf("ambiguous disconnect must remain unconfirmed: %+v %+v", native, activation)
	}
	native.turn, native.err, native.late = "confirmed-turn", nil, true
	activation.codexReminder(context.Background(), &native, []int64{23})
	if native.calls != 1 || len(activation.uncertain) != 0 || len(activation.receipts) != 1 {
		t.Fatalf("late confirmation did not reconcile without replay: %+v %+v", native, activation)
	}
	first := activation.receipts[0]
	if err := activation.flush(func(activationReceipt) error { return errors.New("hub receipt connection lost") }); err == nil {
		t.Fatal("failed receipt reported success")
	}
	if err := activation.flush(func(retry activationReceipt) error {
		if retry.message != first.message || retry.Attempt != first.Attempt {
			return errors.New("receipt was not idempotent")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if native.calls != 1 || len(activation.receipts) != 0 {
		t.Fatalf("receipt retry resubmitted native work: %+v %+v", native, activation)
	}
}

type residentTransport func(*http.Request) (*http.Response, error)

func (f residentTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestPromptReadFailureDoesNotAdvanceCursor(t *testing.T) {
	event := `data: {"seq":41,"role_id":2,"generation":1,"type":"prompt.responding","entity_id":3}` + "\n"
	transport := residentTransport(func(r *http.Request) (*http.Response, error) {
		payload, status := event, http.StatusOK
		if !strings.Contains(r.URL.Path, "events/subscribe") {
			payload, status = `{"error":"hub unavailable"}`, http.StatusServiceUnavailable
		}
		return &http.Response{StatusCode: status, Status: fmt.Sprint(status), Body: io.NopCloser(strings.NewReader(payload)), Header: make(http.Header)}, nil
	})
	resident := resident{a: &app{client: &client{http: &http.Client{Transport: transport}}}, binding: adapter.Binding{WorkspaceID: 4, RoleID: 2, Generation: 1}, roleRoute: "/v1/workspaces/4/roles/2", codex: &codex.Client{}}
	cursor := int64(40)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := resident.watchEvents(ctx, &cursor); err == nil || !strings.Contains(err.Error(), "prompt #3") {
		t.Fatalf("prompt failure not visible: %v", err)
	}
	if cursor != 40 {
		t.Fatalf("failed prompt response advanced cursor to %d", cursor)
	}
}

func TestDraftRecheckUsesOneDeadlinePerPendingBatch(t *testing.T) {
	var b resident
	now := time.Unix(100, 0)
	batch := []int64{11, 12}
	due := now.Add(draftRecheckDelay)
	if due.Sub(now) <= activationDelay {
		t.Fatalf("draft recheck is not gentler than receipt retry: %v", due.Sub(now))
	}
	b.recheckDraft(batch, now)
	b.armDraftRecheck(now)
	if !b.retryAt.Equal(due) {
		t.Fatalf("initial draft recheck = %v, want %v", b.retryAt, due)
	}

	b.retryAt = time.Time{} // An unrelated wake starts another dispatch.
	b.recheckDraft(batch, now.Add(time.Second))
	b.armDraftRecheck(now.Add(time.Second))
	if !b.retryAt.Equal(due) {
		t.Fatalf("same batch changed its deadline: %v, want %v", b.retryAt, due)
	}

	// A transient capture can end the dispatch without classifying the
	// composer. It still must preserve the previous one-shot deadline.
	b.retryAt = time.Time{}
	b.armDraftRecheck(now.Add(time.Second))
	if !b.retryAt.Equal(due) {
		t.Fatalf("ambiguous wake lost the draft deadline: %v, want %v", b.retryAt, due)
	}

	receipt := now.Add(activationDelay)
	b.schedule(receipt)
	b.recheckDraft(batch, now.Add(time.Second))
	b.armDraftRecheck(now.Add(time.Second))
	if !b.retryAt.Equal(receipt) {
		t.Fatalf("draft postponed earlier receipt retry: %v, want %v", b.retryAt, receipt)
	}

	b.retryAt = time.Time{}
	b.recheckDraft(batch, due)
	b.recheckDraft(batch, due.Add(time.Second))
	b.armDraftRecheck(due.Add(time.Second))
	if !b.retryAt.IsZero() || len(b.activation.receipts) != 0 {
		t.Fatalf("spent draft recheck rescheduled or wrote a receipt: %+v", b)
	}

	b.recheckDraft([]int64{11, 12, 13}, due)
	b.armDraftRecheck(due)
	want := due.Add(draftRecheckDelay)
	if !b.retryAt.Equal(want) {
		t.Fatalf("new batch recheck = %v, want %v", b.retryAt, want)
	}

	b.clearDraftRecheck()
	b.retryAt = time.Time{}
	b.recheckDraft(batch, want)
	b.armDraftRecheck(want)
	if !b.retryAt.Equal(want.Add(draftRecheckDelay)) {
		t.Fatalf("a new observation could not recheck: %v", b.retryAt)
	}
}

type repaintingTerminal struct {
	*tmux.Manager
	pane  tmux.Binding
	calls int
}

func (m *repaintingTerminal) Lookup(context.Context, string) (tmux.Binding, error) {
	return m.pane, nil
}
func (m *repaintingTerminal) Remind(context.Context, string, string) (string, error) {
	m.calls++
	if m.calls == 1 {
		return tmux.ReminderAmbiguous, nil
	}
	return tmux.ReminderSent, nil
}

func TestReminderAmbiguousRechecksAfterRepaint(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	a := app{db: filepath.Join(dir, "db")}
	db, err := store.Open(ctx, a.db)
	requireCLI(t, err)
	defer db.Close()
	h := hub.New(db)
	defer h.Close()
	handler := hub.NewHTTPHandler(h)
	a.client = &client{http: &http.Client{Transport: residentTransport(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w.Result(), nil
	})}}
	ws, err := h.CreateWorkspace(ctx, "test", dir, nil)
	requireCLI(t, err)
	role, err := h.CreateRole(ctx, ws, "lead", "agy", "")
	requireCLI(t, err)
	actor, err := h.Activate(ctx, hub.Actor{WorkspaceID: ws, RoleID: role}, hub.InstanceSpec{Adapter: "agy", Pane: "%1", Status: "idle"}, nil)
	requireCLI(t, err)
	_, err = h.Send(ctx, hub.Actor{WorkspaceID: ws}, hub.MessageSpec{RecipientRoleID: role, Key: "wake", Payload: []byte(`{"body":"wake"}`)})
	requireCLI(t, err)
	terminal := &repaintingTerminal{pane: tmux.Binding{Pane: "%1", Generation: tmux.GenerationBinding(ws, role, actor.Generation)}}
	b := resident{a: &a, tmux: terminal, role: hub.Role{CLI: "agy"}, diagnostics: io.Discard,
		binding:   adapter.Binding{WorkspaceID: ws, RoleID: role, Generation: actor.Generation},
		roleRoute: fmt.Sprintf("/v1/workspaces/%d/roles/%d", ws, role)}
	b.remind(ctx)
	if terminal.calls != 1 || b.retryAt.IsZero() || !b.retryAt.Equal(b.draftDue) {
		t.Fatalf("ambiguous: calls=%d retry=%v", terminal.calls, b.retryAt)
	}
	b.remind(ctx)
	inbox, err := h.Inbox(ctx, ws, role, 0, 10)
	requireCLI(t, err)
	if terminal.calls != 2 || !b.retryAt.IsZero() || len(inbox) != 1 || inbox[0].State != "notified" {
		t.Fatalf("after repaint: calls=%d retry=%v inbox=%+v", terminal.calls, b.retryAt, inbox)
	}
}
