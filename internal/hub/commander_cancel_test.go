package hub_test

import (
	"encoding/json"
	"fmt"
	"testing"

	"agent-teams/internal/hub"
)

func cancellationCommander(t *testing.T, f fixture) hub.Actor {
	t.Helper()
	actor := nextOwner(t, f)
	role, err := f.hub.Role(f.ctx, actor.WorkspaceID, actor.RoleID)
	ok(t, err)
	role.Policy = json.RawMessage(`{"commander":true}`)
	_, err = f.hub.PutRole(f.ctx, role)
	ok(t, err)
	return actor
}

func commanderCancelRequest(t *testing.T, f fixture, actor hub.Actor, id, version int64, evidence string, want int) {
	t.Helper()
	body := map[string]any{"role_id": actor.RoleID, "generation": actor.Generation, "contract_version": version}
	if evidence != "" {
		body["evidence"] = evidence
	}
	raw, err := json.Marshal(body)
	ok(t, err)
	commanderRequest(t, f, "POST", fmt.Sprintf("/tasks/%d/cancel", id), string(raw), want)
}

func TestCommanderCancelPreservesUnclaimedAndStopEvidenceWorkflow(t *testing.T) {
	for _, state := range []string{"open", "claimed", "dependency blocked"} {
		t.Run(state, func(t *testing.T) {
			f := setup(t)
			commander := cancellationCommander(t, f)
			id := f.task(t)
			if state == "claimed" {
				ok(t, f.hub.Claim(f.ctx, f.actor, id, 1))
			}
			if state == "dependency blocked" {
				id = f.task(t, id)
			}
			commanderCancelRequest(t, f, commander, id, 1, "", 200)
			if state == "claimed" {
				commanderCancelRequest(t, f, commander, id, 1, "", 200)
				current, err := f.hub.Task(f.ctx, f.actor.WorkspaceID, id)
				ok(t, err)
				if current.State != "claimed" || countEvents(t, f, "task.cancellation_requested", id) != 1 {
					t.Fatalf("request did not remain active/idempotent: %+v", current)
				}
				commanderCancelRequest(t, f, commander, id, 1, "native work stopped", 200)
			} else if countEvents(t, f, "task.cancellation_requested", id) != 0 {
				t.Fatal("unclaimed cancel incorrectly requested stop")
			}
			current, err := f.hub.Task(f.ctx, f.actor.WorkspaceID, id)
			ok(t, err)
			if current.State != "cancelled" || current.ContractVersion != 1 || countEvents(t, f, "task.cancelled", id) != 1 {
				t.Fatalf("cancel failed: %+v", current)
			}
		})
	}
}

func TestCommanderTaskControlsKeepAuthorityVersionAndDependencyGuards(t *testing.T) {
	for _, kind := range []string{"ordinary", "old generation", "wrong version", "dependency unblock", "evidence without request"} {
		t.Run(kind, func(t *testing.T) {
			f := setup(t)
			commander := cancellationCommander(t, f)
			id := blockedTask(t, f)
			version := int64(1)
			switch kind {
			case "ordinary":
				role, err := f.hub.Role(f.ctx, commander.WorkspaceID, commander.RoleID)
				ok(t, err)
				role.Policy = json.RawMessage(`{}`)
				_, err = f.hub.PutRole(f.ctx, role)
				ok(t, err)
			case "old generation":
				_, err := f.hub.Activate(f.ctx, commander, hub.InstanceSpec{Adapter: "fixture"}, json.RawMessage(`{}`))
				ok(t, err)
			case "wrong version":
				version++
			case "dependency unblock":
				id = f.task(t, f.task(t))
			}
			if kind != "evidence without request" {
				conflict(t, f.hub.Unblock(f.ctx, commander, id, version))
			}
			if kind != "dependency unblock" {
				evidence := ""
				if kind == "evidence without request" {
					evidence = "not previously requested"
				}
				commanderCancelRequest(t, f, commander, id, version, evidence, 409)
				if countEvents(t, f, "task.cancellation_requested", id) != 0 {
					t.Fatal("rejected cancellation created a request")
				}
			}
			current, err := f.hub.Task(f.ctx, f.actor.WorkspaceID, id)
			ok(t, err)
			if current.State != "blocked" || current.ContractVersion != 1 {
				t.Fatalf("rejected control mutated task: %+v", current)
			}
		})
	}
}
