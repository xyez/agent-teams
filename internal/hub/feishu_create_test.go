package hub_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"agent-teams/internal/hub"
)

func TestFeishuCreateGroupRequiresConfiguredBot(t *testing.T) {
	f := setup(t)
	response := httptest.NewRecorder()
	hub.NewHTTPHandler(f.hub).ServeHTTP(response, httptest.NewRequest("POST", fmt.Sprintf("/v1/workspaces/%d/feishu/create-group", f.actor.WorkspaceID), strings.NewReader(`{}`)))
	if response.Code != 409 {
		t.Fatalf("HTTP %d: %s", response.Code, response.Body)
	}
}

func TestFeishuCreateGroupSerializesAndReusesBinding(t *testing.T) {
	f := setup(t)
	role, err := f.hub.Role(f.ctx, f.actor.WorkspaceID, f.actor.RoleID)
	ok(t, err)
	role.Policy = json.RawMessage(`{"commander":true}`)
	_, err = f.hub.PutRole(f.ctx, role)
	ok(t, err)
	var calls atomic.Int32
	f.hub = hub.New(f.store, func(_ context.Context, name string) (string, error) {
		calls.Add(1)
		if name != "AGT · room" {
			t.Errorf("default name=%q", name)
		}
		return "oc_created", nil
	})
	type outcome struct {
		result hub.FeishuGroupResult
		err    error
	}
	done := make(chan outcome, 2)
	for range 2 {
		go func() {
			result, err := f.hub.CommanderCreateFeishuGroup(f.ctx, f.actor, "")
			done <- outcome{result, err}
		}()
	}
	created := 0
	for range 2 {
		got := <-done
		ok(t, got.err)
		if got.result.ChatID != "oc_created" {
			t.Fatal(got.result)
		}
		if got.result.Created {
			created++
		}
	}
	if calls.Load() != 1 || created != 1 {
		t.Fatalf("calls=%d created=%d", calls.Load(), created)
	}
	groups, err := f.hub.FeishuGroups(f.ctx)
	ok(t, err)
	if groups[f.actor.WorkspaceID].ChatID != "oc_created" {
		t.Fatal(groups)
	}
	// Operator endpoint returns the existing binding without another external call.
	response := httptest.NewRecorder()
	hub.NewHTTPHandler(f.hub).ServeHTTP(response, httptest.NewRequest("POST", fmt.Sprintf("/v1/workspaces/%d/feishu/create-group", f.actor.WorkspaceID), strings.NewReader(`{}`)))
	if response.Code != 200 || !strings.Contains(response.Body.String(), `"created":false`) {
		t.Fatalf("%d %s", response.Code, response.Body)
	}
}

func TestFeishuCreateGroupRejectsUnauthorizedEvenWhenBound(t *testing.T) {
	for _, old := range []bool{false, true} {
		t.Run(fmt.Sprintf("old=%t", old), func(t *testing.T) {
			f := setup(t)
			if old {
				role, err := f.hub.Role(f.ctx, f.actor.WorkspaceID, f.actor.RoleID)
				ok(t, err)
				role.Policy = json.RawMessage(`{"commander":true}`)
				_, err = f.hub.PutRole(f.ctx, role)
				ok(t, err)
				_, err = f.hub.Activate(f.ctx, f.actor, hub.InstanceSpec{Adapter: "fixture"}, json.RawMessage(`{}`))
				ok(t, err)
			}
			ok(t, f.hub.BindFeishuGroup(f.ctx, f.actor.WorkspaceID, "oc_existing"))
			f.hub = hub.New(f.store, func(context.Context, string) (string, error) { t.Fatal("unauthorized external call"); return "", nil })
			body := fmt.Sprintf(`{"role_id":%d,"generation":%d}`, f.actor.RoleID, f.actor.Generation)
			response := commanderRequest(t, f, "POST", "/feishu/create-group", body, 409)
			if strings.Contains(response, "oc_existing") {
				t.Fatal("unauthorized binding disclosure")
			}
		})
	}
}

func TestFeishuCreateGroupFailuresDoNotBindOrRetry(t *testing.T) {
	for _, bindFailure := range []bool{false, true} {
		t.Run(fmt.Sprintf("bindFailure=%t", bindFailure), func(t *testing.T) {
			f := setup(t)
			if bindFailure {
				ok(t, f.store.Write(f.ctx, func(tx *sql.Tx) error {
					_, err := tx.ExecContext(f.ctx, `CREATE TRIGGER reject_binding BEFORE INSERT ON feishu_bindings BEGIN SELECT RAISE(ABORT,'fixture binding failure'); END`)
					return err
				}))
			}
			calls := 0
			f.hub = hub.New(f.store, func(context.Context, string) (string, error) {
				calls++
				if !bindFailure {
					return "", errors.New("fixture SDK failure")
				}
				return "oc_orphan", nil
			})
			response := httptest.NewRecorder()
			hub.NewHTTPHandler(f.hub).ServeHTTP(response, httptest.NewRequest("POST", fmt.Sprintf("/v1/workspaces/%d/feishu/create-group", f.actor.WorkspaceID), strings.NewReader(`{"name":"custom"}`)))
			if response.Code != 500 || calls != 1 {
				t.Fatalf("calls=%d HTTP %d %s", calls, response.Code, response.Body)
			}
			if bindFailure {
				var payload map[string]string
				ok(t, json.Unmarshal(response.Body.Bytes(), &payload))
				if payload["chat_id"] != "oc_orphan" || !strings.Contains(payload["error"], "oc_orphan") || !strings.Contains(payload["error"], "人工核对") || !strings.Contains(payload["error"], "勿重复创建") {
					t.Fatal(payload)
				}
			}
			if _, err := f.hub.FeishuGroup(f.ctx, f.actor.WorkspaceID); !errors.Is(err, hub.ErrNotFound) {
				t.Fatalf("failed request bound group: %v", err)
			}
		})
	}
}
