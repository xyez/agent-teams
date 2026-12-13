package hub_test

import (
	"agent-teams/internal/policy"
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"agent-teams/internal/hub"
)

func TestHTTPTaskAmendRevisesOpenTask(t *testing.T) {
	f := setup(t)
	id := f.task(t)
	response := httptest.NewRecorder()
	hub.NewHTTPHandler(f.hub).ServeHTTP(response, httptest.NewRequest(http.MethodPost, fmt.Sprintf("/v1/workspaces/%d/tasks/%d/amend", f.actor.WorkspaceID, id), bytes.NewBufferString(`{"contract_version":1,"handoff":{"goal":"revised"}}`)))
	if response.Code != http.StatusOK {
		t.Fatalf("HTTP %d: %s", response.Code, response.Body.String())
	}
	task, err := f.hub.Task(f.ctx, f.actor.WorkspaceID, id)
	ok(t, err)
	if task.ContractVersion != 2 || string(task.Handoff) != `{"goal":"revised"}` {
		t.Fatal(task)
	}
}

func nextOwner(t *testing.T, f fixture) hub.Actor {
	t.Helper()
	role, err := f.hub.CreateRole(f.ctx, f.actor.WorkspaceID, "next", "codex", "")
	ok(t, err)
	actor, err := f.hub.Activate(f.ctx, hub.Actor{WorkspaceID: f.actor.WorkspaceID, RoleID: role}, hub.InstanceSpec{Adapter: "fixture"}, nil)
	ok(t, err)
	return actor
}

func amendmentTask(t *testing.T, f fixture, state string) (int64, int64) {
	t.Helper()
	prerequisite := int64(0)
	var deps []int64
	if state == "dependency blocked" {
		prerequisite = f.task(t)
		deps = []int64{prerequisite}
	}
	id, err := f.hub.CreateTask(f.ctx, f.actor.WorkspaceID, hub.TaskSpec{OwnerRoleID: f.actor.RoleID, Handoff: json.RawMessage(`{"title":"original","unknown":{"n":9007199254740993}}`), Prerequisites: deps})
	ok(t, err)
	if state != "open" && state != "dependency blocked" && state != "cancelled" {
		ok(t, f.hub.Claim(f.ctx, f.actor, id, 1))
	}
	switch state {
	case "blocked":
		ok(t, f.hub.Block(f.ctx, f.actor, id, 1, "manual blocker"))
	case "delivered", "closed":
		ok(t, f.hub.Deliver(f.ctx, f.actor, id, 1, "old artifact"))
		if state == "closed" {
			ok(t, f.hub.CloseTask(f.ctx, f.actor.WorkspaceID, id, 1))
		}
	case "cancelled":
		ok(t, f.hub.Cancel(f.ctx, f.actor.WorkspaceID, id, 1, ""))
	}
	return id, prerequisite
}

func amendmentMessages(t *testing.T, f fixture, role int64) []hub.Message {
	t.Helper()
	messages, err := f.hub.Inbox(f.ctx, f.actor.WorkspaceID, role, 0, 100)
	ok(t, err)
	var out []hub.Message
	for _, message := range messages {
		var payload struct {
			Type string `json:"type"`
		}
		ok(t, json.Unmarshal(message.Payload, &payload))
		if payload.Type == "task.amended" {
			out = append(out, message)
		}
	}
	return out
}

func TestAmendSameOwnerPreservesClaimsOrReopensDelivery(t *testing.T) {
	for _, state := range []string{"open", "claimed", "blocked", "dependency blocked", "delivered", "closed", "cancelled"} {
		t.Run(state, func(t *testing.T) {
			f := setup(t)
			id, prerequisite := amendmentTask(t, f, state)
			before, err := f.hub.Task(f.ctx, f.actor.WorkspaceID, id)
			ok(t, err)
			err = f.hub.Amend(f.ctx, f.actor.WorkspaceID, id, 1, hub.TaskAmendment{Handoff: json.RawMessage(`{"goal":"revised","unknown":{"n":9007199254740993}}`)})
			if state == "closed" || state == "cancelled" {
				conflict(t, err)
				after, err := f.hub.Task(f.ctx, f.actor.WorkspaceID, id)
				ok(t, err)
				if !reflect.DeepEqual(before, after) || countEvents(t, f, "task.amended", id) != 0 || len(amendmentMessages(t, f, f.actor.RoleID)) != 0 {
					t.Fatalf("terminal task changed %+v", after)
				}
				return
			}
			ok(t, err)
			after, err := f.hub.Task(f.ctx, f.actor.WorkspaceID, id)
			ok(t, err)
			wantState := state
			if state == "dependency blocked" {
				wantState = "blocked"
			}
			if state == "delivered" {
				wantState = "open"
			}
			if after.ContractVersion != 2 || after.OwnerRoleID != before.OwnerRoleID || after.State != wantState || !reflect.DeepEqual(after.Policy, before.Policy) || !strings.Contains(string(after.Handoff), "9007199254740993") {
				t.Fatalf("amendment %+v", after)
			}
			if state == "claimed" || state == "blocked" {
				if after.ClaimGeneration != before.ClaimGeneration || after.ClaimedAt != before.ClaimedAt || after.BlockReason != before.BlockReason {
					t.Fatalf("claim/block lost %+v", after)
				}
			} else if after.ClaimGeneration.Valid || after.ClaimedAt.Valid || after.DeliveryRef.Valid || after.ReviewerRoleID != 0 {
				t.Fatalf("stale claim/delivery %+v", after)
			}
			if prerequisite != 0 && (!after.BlockedBy.Valid || after.BlockedBy.Int64 != prerequisite) {
				t.Fatal(after)
			}
			if countEvents(t, f, "task.amended", id) != 1 || len(amendmentMessages(t, f, f.actor.RoleID)) != 1 {
				t.Fatal("missing committed event/notice")
			}
			conflict(t, f.hub.Claim(f.ctx, f.actor, id, 1))
			conflict(t, f.hub.Deliver(f.ctx, f.actor, id, 1, "stale artifact"))
			conflict(t, f.hub.CloseTask(f.ctx, f.actor.WorkspaceID, id, 1))
			conflict(t, f.hub.Amend(f.ctx, f.actor.WorkspaceID, id, 1, hub.TaskAmendment{Handoff: json.RawMessage(`{}`)}))
		})
	}
}

func TestAmendReassignmentClearsClaimAndNotifiesBothOwners(t *testing.T) {
	for _, state := range []string{"open", "claimed", "blocked", "dependency blocked", "delivered"} {
		t.Run(state, func(t *testing.T) {
			f := setup(t)
			id, prerequisite := amendmentTask(t, f, state)
			next := nextOwner(t, f)
			before, err := f.hub.Task(f.ctx, f.actor.WorkspaceID, id)
			ok(t, err)
			ok(t, f.hub.Amend(f.ctx, f.actor.WorkspaceID, id, 1, hub.TaskAmendment{OwnerRoleID: &next.RoleID}))
			after, err := f.hub.Task(f.ctx, f.actor.WorkspaceID, id)
			ok(t, err)
			wantState := "open"
			if prerequisite != 0 {
				wantState = "blocked"
			}
			if after.OwnerRoleID != next.RoleID || after.ContractVersion != 2 || after.State != wantState || after.ClaimGeneration.Valid || after.ClaimedAt.Valid || after.DeliveryRef.Valid || after.BlockReason.Valid || after.ReviewerRoleID != 0 || after.ReviewVersion != 0 || !bytes.Equal(after.Handoff, before.Handoff) {
				t.Fatalf("reassignment %+v", after)
			}
			conflict(t, f.hub.Deliver(f.ctx, f.actor, id, 1, "old version"))
			conflict(t, f.hub.Deliver(f.ctx, f.actor, id, 2, "old owner"))
			conflict(t, f.hub.Claim(f.ctx, f.actor, id, 2))
			conflict(t, f.hub.Claim(f.ctx, next, id, 1))
			oldMessages, newMessages := amendmentMessages(t, f, f.actor.RoleID), amendmentMessages(t, f, next.RoleID)
			if len(oldMessages) != 1 || len(newMessages) != 1 || oldMessages[0].State != "queued" || newMessages[0].State != "queued" || !strings.Contains(string(oldMessages[0].Payload), "请停止按旧合同") || !strings.Contains(string(newMessages[0].Payload), "旧合同 v1 已失效") {
				t.Fatalf("notices old=%+v new=%+v", oldMessages, newMessages)
			}
			if state == "delivered" && !strings.Contains(string(oldMessages[0].Payload), "旧交付及其复核已失效") {
				t.Fatal(string(oldMessages[0].Payload))
			}
			if prerequisite != 0 {
				conflict(t, f.hub.Claim(f.ctx, next, id, 2))
				ok(t, f.hub.Claim(f.ctx, f.actor, prerequisite, 1))
				ok(t, f.hub.Deliver(f.ctx, f.actor, prerequisite, 1, "dependency ready"))
			}
			ok(t, f.hub.Claim(f.ctx, next, id, 2))
			ok(t, f.hub.Deliver(f.ctx, next, id, 2, "new owner artifact"))
		})
	}
}

func TestAmendPreservesOnlySameOwnerCancellationIntent(t *testing.T) {
	for _, reassign := range []bool{false, true} {
		for _, blocked := range []bool{false, true} {
			t.Run(fmt.Sprintf("reassign=%v/blocked=%v", reassign, blocked), func(t *testing.T) {
				f := setup(t)
				state := "claimed"
				if blocked {
					state = "blocked"
				}
				id, _ := amendmentTask(t, f, state)
				next := nextOwner(t, f)
				ok(t, f.hub.RequestCancellation(f.ctx, f.actor.WorkspaceID, id, 1))
				spec := hub.TaskAmendment{Handoff: json.RawMessage(`{"goal":"new"}`)}
				if reassign {
					spec.OwnerRoleID = &next.RoleID
				}
				ok(t, f.hub.Amend(f.ctx, f.actor.WorkspaceID, id, 1, spec))
				dashboard, err := f.hub.Dashboard(f.ctx, f.actor.WorkspaceID)
				ok(t, err)
				if len(dashboard.Tasks) != 1 || dashboard.Tasks[0].CancellationRequested == reassign {
					t.Fatalf("cancel intent %+v", dashboard.Tasks)
				}
				wantEvents := 2
				if reassign {
					wantEvents = 1
				}
				if countEvents(t, f, "task.cancellation_requested", id) != wantEvents {
					t.Fatal("cancel intent audit mismatch")
				}
				if !reassign {
					messages := amendmentMessages(t, f, f.actor.RoleID)
					if len(messages) != 1 || !strings.Contains(string(messages[0].Payload), `"cancellation_requested":true`) || !strings.Contains(string(messages[0].Payload), "原停止请求仍有效") {
						t.Fatalf("cancel intent missing from owner notice %+v", messages)
					}
				}
				if reassign {
					ok(t, f.hub.Claim(f.ctx, next, id, 2))
					conflict(t, f.hub.Cancel(f.ctx, f.actor.WorkspaceID, id, 2, "not authorized by old intent"))
				} else {
					ok(t, f.hub.Cancel(f.ctx, f.actor.WorkspaceID, id, 2, "verified stopped"))
				}
			})
		}
	}
}

func TestAmendInvalidatesReviewAndReblocksOnlyOpenDependents(t *testing.T) {
	for _, reviewed := range []bool{false, true} {
		t.Run(fmt.Sprint(reviewed), func(t *testing.T) {
			f := setup(t)
			var reviewer hub.Actor
			if reviewed {
				role, err := f.hub.CreateRole(f.ctx, f.actor.WorkspaceID, "review", "codex", "")
				ok(t, err)
				reviewer, err = f.hub.Activate(f.ctx, hub.Actor{WorkspaceID: f.actor.WorkspaceID, RoleID: role}, hub.InstanceSpec{Adapter: "fixture"}, nil)
				ok(t, err)
				owner, err := f.hub.Role(f.ctx, f.actor.WorkspaceID, f.actor.RoleID)
				ok(t, err)
				owner.Policy = json.RawMessage(`{"review_role":"review"}`)
				_, err = f.hub.PutRole(f.ctx, owner)
				ok(t, err)
			}
			id, _ := amendmentTask(t, f, "delivered")
			dependent := f.task(t, id)
			running := int64(0)
			if !reviewed {
				running = f.task(t, id)
				ok(t, f.hub.Claim(f.ctx, f.actor, running, 1))
			}
			ok(t, f.hub.Amend(f.ctx, f.actor.WorkspaceID, id, 1, hub.TaskAmendment{Handoff: json.RawMessage(`{"goal":"new contract"}`)}))
			amended, err := f.hub.Task(f.ctx, f.actor.WorkspaceID, id)
			ok(t, err)
			if amended.State != "open" || amended.ReviewerRoleID != 0 || amended.ReviewVersion != 0 || amended.DeliveryRef.Valid || amended.ClaimGeneration.Valid {
				t.Fatal(amended)
			}
			child, err := f.hub.Task(f.ctx, f.actor.WorkspaceID, dependent)
			ok(t, err)
			if child.State != "blocked" || child.BlockedBy.Int64 != id || child.ContractVersion != 1 {
				t.Fatal(child)
			}
			if running != 0 {
				task, err := f.hub.Task(f.ctx, f.actor.WorkspaceID, running)
				ok(t, err)
				if task.State != "claimed" || !task.ClaimGeneration.Valid || task.ContractVersion != 1 {
					t.Fatal(task)
				}
			}
			if reviewed {
				conflict(t, f.hub.CloseWithMessage(f.ctx, reviewer, id, 1, 0))
				conflict(t, f.hub.ReturnTask(f.ctx, reviewer, id, 1, 0, "stale review"))
				messages, err := f.hub.Inbox(f.ctx, f.actor.WorkspaceID, reviewer.RoleID, 0, 10)
				ok(t, err)
				if len(messages) != 1 || messages[0].State != "queued" || !strings.Contains(string(messages[0].Payload), `"contract_version":1`) {
					t.Fatalf("old review evidence was rewritten %+v", messages)
				}
			}
		})
	}
}

func TestHTTPTaskAmendValidatesOperatorVersionAndRoleScope(t *testing.T) {
	for _, name := range []string{"operator", "instance", "generation without role", "wrong version", "missing amendment", "invalid owner", "foreign owner", "deleted owner", "same owner explicit", "same value explicit"} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			id, _ := amendmentTask(t, f, "claimed")
			input := map[string]any{"contract_version": 1, "handoff": map[string]string{"goal": "new"}}
			want := http.StatusOK
			switch name {
			case "instance":
				input["role_id"] = f.actor.RoleID
				input["generation"] = f.actor.Generation
				want = http.StatusConflict
			case "generation without role":
				input["generation"] = 1
				want = http.StatusBadRequest
			case "wrong version":
				input["contract_version"] = 2
				want = http.StatusConflict
			case "missing amendment":
				delete(input, "handoff")
				want = http.StatusBadRequest
			case "invalid owner":
				input["owner_role_id"] = 0
				want = http.StatusBadRequest
			case "foreign owner":
				workspace, err := f.hub.CreateWorkspace(f.ctx, "other", t.TempDir(), nil)
				ok(t, err)
				owner, err := f.hub.CreateRole(f.ctx, workspace, "other", "codex", "")
				ok(t, err)
				input["owner_role_id"] = owner
				want = http.StatusNotFound
			case "deleted owner":
				owner, err := f.hub.CreateRole(f.ctx, f.actor.WorkspaceID, "deleted", "codex", "")
				ok(t, err)
				ok(t, f.hub.DeleteRole(f.ctx, f.actor.WorkspaceID, owner))
				input["owner_role_id"] = owner
				want = http.StatusNotFound
			case "same owner explicit":
				delete(input, "handoff")
				input["owner_role_id"] = f.actor.RoleID
			case "same value explicit":
				before, err := f.hub.Task(f.ctx, f.actor.WorkspaceID, id)
				ok(t, err)
				input["handoff"] = before.Handoff
			}
			raw, err := json.Marshal(input)
			ok(t, err)
			response := httptest.NewRecorder()
			hub.NewHTTPHandler(f.hub).ServeHTTP(response, httptest.NewRequest(http.MethodPost, fmt.Sprintf("/v1/workspaces/%d/tasks/%d/amend", f.actor.WorkspaceID, id), bytes.NewReader(raw)))
			if response.Code != want {
				t.Fatalf("HTTP %d, want %d: %s", response.Code, want, response.Body.String())
			}
			task, err := f.hub.Task(f.ctx, f.actor.WorkspaceID, id)
			ok(t, err)
			version := int64(1)
			if want == http.StatusOK {
				version = 2
			}
			if task.ContractVersion != version || task.OwnerRoleID != f.actor.RoleID || task.State != "claimed" || !task.ClaimGeneration.Valid {
				t.Fatal(task)
			}
			messages := amendmentMessages(t, f, f.actor.RoleID)
			if (len(messages) == 1) != (want == http.StatusOK) {
				t.Fatalf("unexpected notices %+v", messages)
			}
		})
	}
}

func TestConcurrentAmendmentsHaveOneVersionWinner(t *testing.T) {
	f := setup(t)
	id, _ := amendmentTask(t, f, "claimed")
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, goal := range []string{"one", "two"} {
		go func() {
			<-start
			payload, _ := json.Marshal(map[string]string{"goal": goal})
			results <- f.hub.Amend(f.ctx, f.actor.WorkspaceID, id, 1, hub.TaskAmendment{Handoff: payload})
		}()
	}
	close(start)
	var winners, conflicts int
	for range 2 {
		err := <-results
		if err == nil {
			winners++
		} else if errors.Is(err, hub.ErrConflict) {
			conflicts++
		} else {
			t.Fatal(err)
		}
	}
	task, err := f.hub.Task(f.ctx, f.actor.WorkspaceID, id)
	ok(t, err)
	if winners != 1 || conflicts != 1 || task.ContractVersion != 2 || task.State != "claimed" || countEvents(t, f, "task.amended", id) != 1 || len(amendmentMessages(t, f, f.actor.RoleID)) != 1 {
		t.Fatalf("winners=%d conflicts=%d task=%+v", winners, conflicts, task)
	}
	conflict(t, f.hub.Deliver(f.ctx, f.actor, id, 1, "stale"))
	ok(t, f.hub.Deliver(f.ctx, f.actor, id, 2, "new version"))
}

func TestAmendRacesPreserveNewContractAgainstOldWorkerWrites(t *testing.T) {
	for _, action := range []string{"claim", "deliver"} {
		t.Run(action, func(t *testing.T) {
			f := setup(t)
			state := "open"
			if action == "deliver" {
				state = "claimed"
			}
			id, _ := amendmentTask(t, f, state)
			next := nextOwner(t, f)
			start := make(chan struct{})
			amended := make(chan error, 1)
			worker := make(chan error, 1)
			spec := hub.TaskAmendment{Handoff: json.RawMessage(`{"goal":"new"}`)}
			if action == "claim" {
				spec.OwnerRoleID = &next.RoleID
			}
			go func() { <-start; amended <- f.hub.Amend(f.ctx, f.actor.WorkspaceID, id, 1, spec) }()
			go func() {
				<-start
				if action == "claim" {
					worker <- f.hub.Claim(f.ctx, f.actor, id, 1)
				} else {
					worker <- f.hub.Deliver(f.ctx, f.actor, id, 1, "old artifact")
				}
			}()
			close(start)
			ok(t, <-amended)
			if err := <-worker; err != nil && !errors.Is(err, hub.ErrConflict) {
				t.Fatal(err)
			}
			task, err := f.hub.Task(f.ctx, f.actor.WorkspaceID, id)
			ok(t, err)
			if task.ContractVersion != 2 || task.DeliveryRef.Valid || task.ReviewerRoleID != 0 {
				t.Fatal(task)
			}
			conflict(t, f.hub.Deliver(f.ctx, f.actor, id, 1, "late old artifact"))
			if action == "claim" {
				if task.OwnerRoleID != next.RoleID || task.State != "open" || task.ClaimGeneration.Valid {
					t.Fatal(task)
				}
				conflict(t, f.hub.Claim(f.ctx, f.actor, id, 2))
				ok(t, f.hub.Claim(f.ctx, next, id, 2))
			} else {
				if task.State != "open" && task.State != "claimed" {
					t.Fatal(task)
				}
				if task.State == "open" {
					ok(t, f.hub.Claim(f.ctx, f.actor, id, 2))
				}
				ok(t, f.hub.Deliver(f.ctx, f.actor, id, 2, "new artifact"))
			}
		})
	}
}

func TestAmendNotificationFailureRollsBackTaskDependenciesAndEvents(t *testing.T) {
	f := setup(t)
	id, _ := amendmentTask(t, f, "delivered")
	dependent := f.task(t, id)
	next := nextOwner(t, f)
	watcher, err := f.hub.CreateRole(f.ctx, f.actor.WorkspaceID, "watcher", "codex", "")
	ok(t, err)
	role, err := f.hub.Role(f.ctx, f.actor.WorkspaceID, watcher)
	ok(t, err)
	role.Subscriptions = json.RawMessage(`{"events":["task.amended"]}`)
	_, err = f.hub.PutRole(f.ctx, role)
	ok(t, err)
	before, err := f.hub.Task(f.ctx, f.actor.WorkspaceID, id)
	ok(t, err)
	ok(t, f.store.Write(f.ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(f.ctx, fmt.Sprintf(`CREATE TRIGGER fail_amend_notice BEFORE INSERT ON messages WHEN NEW.recipient_role_id=%d AND json_extract(NEW.payload_json,'$.type')='task.amended' AND json_extract(NEW.payload_json,'$.body') IS NOT NULL BEGIN SELECT RAISE(ABORT,'fixture notice failure'); END`, f.actor.RoleID))
		return err
	}))
	err = f.hub.Amend(f.ctx, f.actor.WorkspaceID, id, 1, hub.TaskAmendment{OwnerRoleID: &next.RoleID, Handoff: json.RawMessage(`{"goal":"new"}`)})
	if err == nil {
		t.Fatal("failed notification committed amendment")
	}
	after, err := f.hub.Task(f.ctx, f.actor.WorkspaceID, id)
	ok(t, err)
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("task changed after rollback %+v -> %+v", before, after)
	}
	child, err := f.hub.Task(f.ctx, f.actor.WorkspaceID, dependent)
	ok(t, err)
	if child.State != "open" || child.BlockedBy.Valid {
		t.Fatalf("dependency changed after rollback %+v", child)
	}
	for _, owner := range []int64{f.actor.RoleID, next.RoleID, watcher} {
		if len(amendmentMessages(t, f, owner)) != 0 {
			t.Fatal("notification escaped rollback")
		}
	}
	if countEvents(t, f, "task.amended", id) != 0 || countEvents(t, f, "task.dependencies_waiting", dependent) != 0 {
		t.Fatal("audit escaped rollback")
	}
}

func TestAmendReassignmentSelectsNewOwnerPolicyAndPreservesSameOwnerSnapshot(t *testing.T) {
	f := setup(t)
	workspace, err := f.hub.Workspace(f.ctx, f.actor.WorkspaceID)
	ok(t, err)
	rules := filepath.Join(workspace.Root, "rules.md")
	ok(t, os.WriteFile(rules, []byte("version one"), 0600))
	workspace.Config = json.RawMessage(`{"policy_files":["rules.md"]}`)
	_, err = f.hub.PutWorkspace(f.ctx, workspace)
	ok(t, err)
	deadline := time.Now().Add(time.Hour)
	id, err := f.hub.CreateTask(f.ctx, workspace.ID, hub.TaskSpec{OwnerRoleID: f.actor.RoleID, Handoff: json.RawMessage(`{"goal":"original"}`), Deadline: &deadline})
	ok(t, err)
	original, err := f.hub.Task(f.ctx, workspace.ID, id)
	ok(t, err)
	if original.Policy == nil {
		t.Fatal("missing original policy")
	}
	ok(t, os.WriteFile(rules, []byte("version two"), 0600))
	recorded, _, err := policy.Load(workspace.Root, workspace.Config)
	ok(t, err)
	recorded.Entry = filepath.Join(workspace.Root, "managed.md")
	f.actor, err = f.hub.Activate(f.ctx, f.actor, hub.InstanceSpec{Adapter: "fixture", Launch: hub.LaunchContext{Policy: recorded}}, json.RawMessage(`{}`))
	ok(t, err)
	ok(t, os.Remove(rules))
	ok(t, f.hub.Amend(f.ctx, workspace.ID, id, 1, hub.TaskAmendment{Handoff: json.RawMessage(`{"goal":"same owner revision"}`)}))
	same, err := f.hub.Task(f.ctx, workspace.ID, id)
	ok(t, err)
	if !reflect.DeepEqual(same.Policy, original.Policy) || same.DeadlineAt != original.DeadlineAt {
		t.Fatal(same)
	}
	role, err := f.hub.CreateRole(f.ctx, workspace.ID, "recorded", "codex", "")
	ok(t, err)
	next, err := f.hub.Activate(f.ctx, hub.Actor{WorkspaceID: workspace.ID, RoleID: role}, hub.InstanceSpec{Adapter: "fixture", Launch: hub.LaunchContext{Policy: recorded}}, nil)
	ok(t, err)
	ok(t, f.hub.Amend(f.ctx, workspace.ID, id, 2, hub.TaskAmendment{OwnerRoleID: &next.RoleID}))
	reassigned, err := f.hub.Task(f.ctx, workspace.ID, id)
	ok(t, err)
	if reassigned.Policy == nil || reassigned.Policy.SHA256 != recorded.SHA256 || reassigned.Policy.SHA256 == original.Policy.SHA256 || reassigned.Policy.Entry != "" || reassigned.DeadlineAt != original.DeadlineAt {
		t.Fatal(reassigned)
	}
	messages := amendmentMessages(t, f, next.RoleID)
	if len(messages) != 1 || !strings.Contains(string(messages[0].TaskPolicy), recorded.SHA256) {
		t.Fatalf("new-owner policy not dispatched %+v", messages)
	}
	fallbackRole, err := f.hub.CreateRole(f.ctx, workspace.ID, "fallback", "codex", "")
	ok(t, err)
	fallbackPath := filepath.Join(workspace.Root, "fallback.md")
	ok(t, os.WriteFile(fallbackPath, []byte("fallback version"), 0600))
	workspace.Config = json.RawMessage(`{"policy_files":["fallback.md"]}`)
	_, err = f.hub.PutWorkspace(f.ctx, workspace)
	ok(t, err)
	fallback, _, err := policy.Load(workspace.Root, workspace.Config)
	ok(t, err)
	ok(t, f.hub.Amend(f.ctx, workspace.ID, id, 3, hub.TaskAmendment{OwnerRoleID: &fallbackRole}))
	selected, err := f.hub.Task(f.ctx, workspace.ID, id)
	ok(t, err)
	if selected.Policy == nil || selected.Policy.SHA256 != fallback.SHA256 || selected.Policy.Entry != "" || selected.DeadlineAt != original.DeadlineAt {
		t.Fatal(selected)
	}
	ok(t, os.Remove(fallbackPath))
	// An explicitly unchanged owner still revises the version without reading
	// fresh policy files or replacing the recorded task snapshot.
	ok(t, f.hub.Amend(f.ctx, workspace.ID, id, 4, hub.TaskAmendment{OwnerRoleID: &fallbackRole}))
	unchanged, err := f.hub.Task(f.ctx, workspace.ID, id)
	ok(t, err)
	if unchanged.ContractVersion != 5 || !reflect.DeepEqual(unchanged.Policy, selected.Policy) || !bytes.Equal(unchanged.Handoff, selected.Handoff) {
		t.Fatal(unchanged)
	}
}

func TestAmendOwnerFieldDoesNotExpandOtherTaskActions(t *testing.T) {
	f := setup(t)
	id, _ := amendmentTask(t, f, "claimed")
	for _, action := range []string{"claim", "block", "unblock", "deliver", "close", "return", "cancel", "request-cancel", "reopen"} {
		response := httptest.NewRecorder()
		hub.NewHTTPHandler(f.hub).ServeHTTP(response, httptest.NewRequest(http.MethodPost, fmt.Sprintf("/v1/workspaces/%d/tasks/%d/%s", f.actor.WorkspaceID, id, action), bytes.NewBufferString(`{"contract_version":1,"owner_role_id":99}`)))
		if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "owner_role_id") {
			t.Fatalf("%s accepted owner field: HTTP%d %s", action, response.Code, response.Body.String())
		}
	}
	response := httptest.NewRecorder()
	hub.NewHTTPHandler(f.hub).ServeHTTP(response, httptest.NewRequest(http.MethodPost, fmt.Sprintf("/v1/workspaces/%d/tasks/%d/amend", f.actor.WorkspaceID, id), bytes.NewBufferString(`{"contract_version":1,"handoff":{},"evidence":"not an amendment field"}`)))
	if response.Code != http.StatusBadRequest {
		t.Fatalf("amend accepted unrelated fields: %d %s", response.Code, response.Body.String())
	}
	task, err := f.hub.Task(f.ctx, f.actor.WorkspaceID, id)
	ok(t, err)
	if task.State != "claimed" || task.ContractVersion != 1 || task.OwnerRoleID != f.actor.RoleID {
		t.Fatal(task)
	}
}
