package hub_test

import (
	"agent-teams/internal/hub"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRetireReservationAndCompletion(t *testing.T) {
	f := setup(t)
	ok(t, f.hub.SetInstanceStatus(f.ctx, f.actor, "idle"))
	conflict(t, f.hub.BeginRetire(f.ctx, f.actor, "wrong", false))
	ok(t, f.hub.BeginRetire(f.ctx, f.actor, "", false))
	ok(t, f.hub.BeginRetire(f.ctx, f.actor, "", false))
	if countEvents(t, f, "instance.retire_requested", 1) != 1 {
		t.Fatal("reservation must be idempotent")
	}
	ok(t, f.hub.FinishRetire(f.ctx, f.actor, ""))
	ok(t, f.hub.FinishRetire(f.ctx, f.actor, ""))
	_, err := f.hub.Recover(f.ctx, f.actor)
	ok(t, err)
	_, err = f.hub.Activate(f.ctx, f.actor, hub.InstanceSpec{Adapter: "fixture"}, []byte(`{}`))
	ok(t, err)
	conflict(t, f.hub.BeginRetire(f.ctx, f.actor, "", true))
}

func TestRetireRequiresIdleOrConfirmation(t *testing.T) {
	for _, state := range []string{"busy", "waiting", "unknown"} {
		t.Run(state, func(t *testing.T) {
			f := setup(t)
			if state != "unknown" {
				ok(t, f.hub.SetInstanceStatus(f.ctx, f.actor, state))
			}
			conflict(t, f.hub.BeginRetire(f.ctx, f.actor, "", false))
			ok(t, f.hub.BeginRetire(f.ctx, f.actor, "", true))
			ok(t, f.hub.FinishRetire(f.ctx, f.actor, ""))
		})
	}
}

func TestRetireCannotResumeUnrelatedDraining(t *testing.T) {
	f := setup(t)
	ok(t, f.hub.SetInstanceStatus(f.ctx, f.actor, "idle"))
	ok(t, f.hub.SetInstanceStatus(f.ctx, f.actor, "draining"))
	conflict(t, f.hub.BeginRetire(f.ctx, f.actor, "", true))
	conflict(t, f.hub.FinishRetire(f.ctx, f.actor, ""))
}

func TestRetirePromptsBecomeStaleNotResolved(t *testing.T) {
	for _, endedFirst := range []bool{false, true} {
		t.Run(fmt.Sprint(endedFirst), func(t *testing.T) {
			f := setup(t)
			ok(t, f.hub.SetInstanceStatus(f.ctx, f.actor, "idle"))
			id, err := f.hub.OpenPrompt(f.ctx, f.actor, hub.PromptSpec{NativeScope: "turn1", NativeID: "approval", Kind: "command_confirmation"})
			ok(t, err)
			conflict(t, f.hub.BeginRetire(f.ctx, f.actor, "", false))
			ok(t, f.hub.BeginRetire(f.ctx, f.actor, "", true))
			if endedFirst {
				ok(t, f.hub.SetInstanceStatus(f.ctx, f.actor, "offline"))
			}
			ok(t, f.hub.FinishRetire(f.ctx, f.actor, ""))

			var state string
			var answer sql.NullString
			ok(t, f.store.Reader().QueryRowContext(f.ctx, "SELECT state,answer_json FROM pending_prompts WHERE id=?", id).Scan(&state, &answer))
			if state != "stale" || answer.Valid {
				t.Fatalf("fake resolved: %s %+v", state, answer)
			}
		})
	}
}

func TestRetireRejectsAdoptedEvenConfirmed(t *testing.T) {
	f := setup(t)
	ok(t, f.store.Write(f.ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(f.ctx, `UPDATE instances SET process_json='{"adopted":true}' WHERE role_id=?`, f.actor.RoleID)
		return err
	}))
	conflict(t, f.hub.BeginRetire(f.ctx, f.actor, "", true))
	conflict(t, f.hub.FinishRetire(f.ctx, f.actor, ""))
}

func TestRetireReservationRollbackAndExistingGenerationBoundary(t *testing.T) {
	f := setup(t)
	ok(t, f.hub.SetInstanceStatus(f.ctx, f.actor, "idle"))
	ok(t, f.store.Write(f.ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(f.ctx, `CREATE TRIGGER reject_retire BEFORE INSERT ON events WHEN NEW.type='instance.retire_requested' BEGIN SELECT RAISE(ABORT,'fixture rollback'); END`)
		return err
	}))
	if err := f.hub.BeginRetire(f.ctx, f.actor, "", false); err == nil {
		t.Fatal("missing fixture failure")
	}
	dashboard, err := f.hub.Dashboard(f.ctx, f.actor.WorkspaceID)
	ok(t, err)
	if dashboard.Roles[0].Instance.Status != "idle" {
		t.Fatal("non-atomic reservation")
	}
	ok(t, f.store.Write(f.ctx, func(tx *sql.Tx) error { _, err := tx.ExecContext(f.ctx, `DROP TRIGGER reject_retire`); return err }))
	task := f.task(t)
	ok(t, f.hub.BeginRetire(f.ctx, f.actor, "", false))
	// Retirement is a stop reservation, not a new task-write fence.
	ok(t, f.hub.Claim(f.ctx, f.actor, task, 1))
	ok(t, f.hub.FinishRetire(f.ctx, f.actor, ""))
	_, err = f.hub.Recover(f.ctx, f.actor)
	ok(t, err)
	_, err = f.hub.Activate(f.ctx, f.actor, hub.InstanceSpec{Adapter: "fixture"}, []byte(`{}`))
	ok(t, err)
	conflict(t, f.hub.Deliver(f.ctx, f.actor, task, 1, "late artifact"))
}

func TestRetireHTTPDoesNotExpandOtherActions(t *testing.T) {
	f := setup(t)
	handler := hub.NewHTTPHandler(f.hub)
	base := fmt.Sprintf("/v1/workspaces/%d/roles/%d/instances/", f.actor.WorkspaceID, f.actor.RoleID)
	for _, test := range []struct {
		action, body string
		code         int
	}{
		{"status", `{"generation":1,"status":"idle","confirm_stopped":true}`, 400},
		{"bind", `{"generation":1,"pane":"%1","confirm_stopped":true}`, 400},
		{"retire", `{"generation":1,"pane":"","confirm_stopped":true}`, 200},
		{"retired", `{"generation":1,"pane":""}`, 200},
		{"retire", `{"generation":2,"pane":"","confirm_stopped":true}`, 409},
	} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, base+test.action, strings.NewReader(test.body)))
		if rec.Code != test.code {
			t.Fatalf("%s: %d %s", test.action, rec.Code, rec.Body.String())
		}
	}
}

func TestRetireNaturalOfflineIsNoOpNotFakeAudit(t *testing.T) {
	f := setup(t)
	ok(t, f.hub.SetInstanceStatus(f.ctx, f.actor, "offline"))
	id, err := f.hub.OpenPrompt(f.ctx, f.actor, hub.PromptSpec{NativeScope: "fixture", NativeID: "not-a-retirement", Kind: "command_confirmation"})
	ok(t, err)
	ok(t, f.hub.FinishRetire(f.ctx, f.actor, ""))
	if countEvents(t, f, "instance.retired", 1) != 0 {
		t.Fatal("invented retirement audit")
	}
	var state string
	ok(t, f.store.Reader().QueryRowContext(f.ctx, "SELECT state FROM pending_prompts WHERE id=?", id).Scan(&state))
	if state != "open" {
		t.Fatal("natural offline no-op changed prompt")
	}
	conflict(t, f.hub.FinishRetire(f.ctx, f.actor, "wrong-pane"))
	_, err = f.hub.Activate(f.ctx, f.actor, hub.InstanceSpec{Adapter: "fixture"}, []byte(`{}`))
	ok(t, err)
	conflict(t, f.hub.FinishRetire(f.ctx, f.actor, ""))
}

func TestResumeRetireConfirmation(t *testing.T) {
	for _, state := range []string{"unknown", "busy", "prompt"} {
		t.Run(state, func(t *testing.T) {
			f := setup(t)
			want := http.StatusConflict
			switch state {
			case "unknown":
				want = http.StatusOK
			case "busy":
				ok(t, f.hub.SetInstanceStatus(f.ctx, f.actor, "busy"))
			case "prompt":
				_, err := f.hub.OpenPrompt(f.ctx, f.actor, hub.PromptSpec{NativeScope: "turn", NativeID: "approval", Kind: "permission"})
				ok(t, err)
			}
			path := fmt.Sprintf("/v1/workspaces/%d/roles/%d/instances/retire", f.actor.WorkspaceID, f.actor.RoleID)
			rec := httptest.NewRecorder()
			hub.NewHTTPHandler(f.hub).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"generation":1,"confirm_stopped":true,"resume":true}`)))
			if rec.Code != want {
				t.Fatalf("got %d: %s", rec.Code, rec.Body.String())
			}
		})
	}
}
