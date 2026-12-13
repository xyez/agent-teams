package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"agent-teams/internal/hub"
)

func TestTaskUnblockCLIArgumentsAndRoute(t *testing.T) {
	for _, args := range [][]string{
		{"unblock", "--id", "8", "--version", "3"},
		{"unblock", "--id", "8", "--version", "3", "--role", "4", "--generation", "7"},
	} {
		var calls int
		a := app{workspace: 2, out: io.Discard, client: &client{http: &http.Client{Transport: overviewTestTransport(func(r *http.Request) (*http.Response, error) {
			calls++
			if r.Method != "POST" || r.URL.Path != "/v1/workspaces/2/tasks/8/unblock" {
				t.Fatalf("request = %s %s", r.Method, r.URL.Path)
			}
			var input map[string]int64
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
				t.Fatal(err)
			}
			role, generation := int64(0), int64(0)
			if len(args) > 5 {
				role, generation = 4, 7
			}
			if input["contract_version"] != 3 || input["role_id"] != role || input["generation"] != generation {
				t.Fatalf("bad unblock input: %v", input)
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"ok":true}`))}, nil
		})}}}
		if err := a.task(context.Background(), args); err != nil {
			t.Fatal(err)
		}
		if calls != 1 {
			t.Fatalf("calls = %d, want 1", calls)
		}
	}
}

func TestTaskReopenPreservesHandoffAndUpdatesOnlyExplicitFields(t *testing.T) {
	original := `{"title":"old title","goal":"old goal","acceptance":"old acceptance","unknown":{"n":9007199254740993}}`
	for _, tc := range []struct {
		name, handoff, want string
		args                []string
		wantErr             bool
	}{
		{name: "preserve object", handoff: original, want: original},
		{name: "actor flags preserved", handoff: original, want: original, args: []string{"--role", "4", "--generation", "7"}},
		{name: "partial update", handoff: original, args: []string{"--goal", "new goal"}, want: `{"title":"old title","goal":"new goal","acceptance":"old acceptance","unknown":{"n":9007199254740993}}`},
		{name: "explicit empty", handoff: original, args: []string{"--title=", "--acceptance="}, want: `{"title":"","goal":"old goal","acceptance":"","unknown":{"n":9007199254740993}}`},
		{name: "preserve array", handoff: `[1,"legacy"]`, want: `[1,"legacy"]`},
		{name: "preserve null", handoff: `null`, want: `null`},
		{name: "preserve string", handoff: `"legacy"`, want: `"legacy"`},
		{name: "reject array update", handoff: `[]`, args: []string{"--goal", "new"}, wantErr: true},
		{name: "reject null update", handoff: `null`, args: []string{"--goal", "new"}, wantErr: true},
		{name: "reject string update", handoff: `"legacy"`, args: []string{"--goal", "new"}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			a := app{workspace: 2, out: io.Discard, client: &client{http: &http.Client{Transport: overviewTestTransport(func(r *http.Request) (*http.Response, error) {
				calls = append(calls, r.Method+" "+r.URL.Path)
				body := `{"ok":true}`
				if r.Method == "GET" {
					raw, err := json.Marshal(hub.Task{ID: 8, ContractVersion: 3, Handoff: json.RawMessage(tc.handoff)})
					if err != nil {
						t.Fatal(err)
					}
					body = string(raw)
				} else {
					var input struct {
						commandActor
						Version int64           `json:"contract_version"`
						Handoff json.RawMessage `json:"handoff"`
					}
					if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
						t.Fatal(err)
					}
					role, generation := int64(0), int64(0)
					if tc.name == "actor flags preserved" {
						role, generation = 4, 7
					}
					if input.Version != 3 || input.Role != role || input.Generation != generation {
						t.Fatalf("bad reopen input: %+v", input)
					}
					var got, want any
					decoder := json.NewDecoder(strings.NewReader(string(input.Handoff)))
					decoder.UseNumber()
					if err := decoder.Decode(&got); err != nil {
						t.Fatal(err)
					}
					decoder = json.NewDecoder(strings.NewReader(tc.want))
					decoder.UseNumber()
					if err := decoder.Decode(&want); err != nil {
						t.Fatal(err)
					}
					if !reflect.DeepEqual(got, want) {
						t.Fatalf("handoff = %s, want %s", input.Handoff, tc.want)
					}
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}}}
			err := a.task(context.Background(), append([]string{"reopen", "--id", "8", "--version", "3"}, tc.args...))
			if (err != nil) != tc.wantErr {
				t.Fatalf("error = %v, want error %v", err, tc.wantErr)
			}
			wantCalls := []string{"GET /v1/workspaces/2/tasks/8"}
			if !tc.wantErr {
				wantCalls = append(wantCalls, "POST /v1/workspaces/2/tasks/8/reopen")
			}
			if !reflect.DeepEqual(calls, wantCalls) {
				t.Fatalf("calls = %v, want %v", calls, wantCalls)
			}
		})
	}
}

func TestTaskRecoveryCLIRequiresIDAndVersion(t *testing.T) {
	for _, verb := range []string{"unblock", "reopen"} {
		for _, args := range [][]string{{verb}, {verb, "--id", "8"}, {verb, "--version", "3"}} {
			a := app{}
			err := a.task(context.Background(), args)
			if err == nil || !strings.Contains(err.Error(), "--id and --version are required") {
				t.Fatalf("%v: %v", args, err)
			}
		}
	}
}

func TestTaskReopenKeepsRequestedVersionAndDoesNotRetry(t *testing.T) {
	calls := 0
	a := app{workspace: 2, out: io.Discard, client: &client{http: &http.Client{Transport: overviewTestTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		status, body := 200, `{"Handoff":{"title":"newer"},"ContractVersion":4}`
		if r.Method == "POST" {
			var input map[string]json.RawMessage
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
				t.Fatal(err)
			}
			if string(input["contract_version"]) != "3" {
				t.Fatalf("version fence changed: %s", input["contract_version"])
			}
			status, body = 409, `{"error":"task contract version changed"}`
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}}}
	err := a.task(context.Background(), []string{"reopen", "--id", "8", "--version", "3"})
	if err == nil || !strings.Contains(err.Error(), "HTTP 409") || calls != 2 {
		t.Fatalf("error=%v, calls=%d", err, calls)
	}
}

func TestTaskAmendCLIPreservesContractAndUsesOwnerRoleFlag(t *testing.T) {
	var calls []string
	a := app{workspace: 2, nativeActor: commandActor{Role: 91, Generation: 7}, out: io.Discard, client: &client{http: &http.Client{Transport: overviewTestTransport(func(r *http.Request) (*http.Response, error) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		if r.Method == "GET" {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"ID":8,"ContractVersion":9,"Handoff":{"title":"old","goal":"keep","acceptance":"keep","unknown":{"n":9007199254740993}}}`))}, nil
		}
		var input map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			t.Fatal(err)
		}
		if string(input["contract_version"]) != "3" || string(input["owner_role_id"]) != "4" || len(input["role_id"]) != 0 || len(input["generation"]) != 0 {
			t.Fatalf("wrong amendment binding: %s", input)
		}
		var handoff map[string]json.RawMessage
		if err := json.Unmarshal(input["handoff"], &handoff); err != nil {
			t.Fatal(err)
		}
		if string(handoff["title"]) != `""` || string(handoff["goal"]) != `"keep"` || string(handoff["unknown"]) != `{"n":9007199254740993}` {
			t.Fatalf("handoff: %s", input["handoff"])
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"ok":true}`))}, nil
	})}}}
	if err := a.task(context.Background(), []string{"amend", "--id", "8", "--version", "3", "--role", "4", "--title="}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(calls, []string{"GET /v1/workspaces/2/tasks/8", "POST /v1/workspaces/2/tasks/8/amend"}) {
		t.Fatal(calls)
	}
}

func TestTaskAmendCLIRequiresExplicitUpdatesAndDoesNotRetry(t *testing.T) {
	for _, tc := range []struct {
		name              string
		args              []string
		status, wantCalls int
		wantError         bool
	}{
		{"owner only", []string{"amend", "--id", "8", "--version", "3", "--role", "4"}, 200, 1, false},
		{"no update", []string{"amend", "--id", "8", "--version", "3"}, 200, 0, true},
		{"invalid owner", []string{"amend", "--id", "8", "--version", "3", "--role", "0"}, 200, 0, true},
		{"missing id", []string{"amend", "--version", "3", "--role", "4"}, 200, 0, true},
		{"missing version", []string{"amend", "--id", "8", "--role", "4"}, 200, 0, true},
		{"no actor generation flag", []string{"amend", "--id", "8", "--version", "3", "--role", "4", "--generation", "7"}, 200, 0, true},
		{"owner conflict no retry", []string{"amend", "--id", "8", "--version", "3", "--role", "4"}, 409, 1, true},
		{"handoff conflict no retry", []string{"amend", "--id", "8", "--version", "3", "--goal", "new"}, 409, 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls int
			a := app{workspace: 2, nativeActor: commandActor{Role: 91, Generation: 7}, out: io.Discard, client: &client{http: &http.Client{Transport: overviewTestTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.Method == "GET" {
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"ID":8,"ContractVersion":9,"Handoff":{"goal":"old"}}`))}, nil
				}
				var input map[string]json.RawMessage
				if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
					t.Fatal(err)
				}
				if string(input["contract_version"]) != "3" || len(input["role_id"]) != 0 || len(input["generation"]) != 0 {
					t.Fatalf("input %v", input)
				}
				if tc.wantCalls == 1 && (len(input["handoff"]) != 0 || string(input["owner_role_id"]) != "4") {
					t.Fatalf("owner-only must preserve handoff at Hub: %v", input)
				}
				return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(`{"error":"conflict"}`))}, nil
			})}}}
			err := a.task(context.Background(), tc.args)
			if (err != nil) != tc.wantError || calls != tc.wantCalls {
				t.Fatalf("calls=%d err=%v", calls, err)
			}
		})
	}
}

func TestTaskAmendCLIRejectsFieldEditsOnNonObjectHandoffs(t *testing.T) {
	for _, handoff := range []string{`[]`, `null`, `"legacy"`} {
		var posts int
		a := app{workspace: 1, out: io.Discard, client: &client{http: &http.Client{Transport: overviewTestTransport(func(r *http.Request) (*http.Response, error) {
			if r.Method != "GET" {
				posts++
			}
			raw, _ := json.Marshal(hub.Task{ID: 1, Handoff: json.RawMessage(handoff)})
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(raw)))}, nil
		})}}}
		err := a.task(context.Background(), []string{"amend", "--id", "1", "--version", "1", "--goal="})
		if err == nil || !strings.Contains(err.Error(), "non-object") || posts != 0 {
			t.Fatalf("handoff=%s posts=%d err=%v", handoff, posts, err)
		}
	}
}

func TestWorkspaceConfigAcceptsOptionalPolicyFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "workspace.json")
	raw, _ := json.Marshal(map[string]any{"key": "memory", "root_path": t.TempDir(), "optional_policy_files": []string{"docs/living/STATUS.md"}})
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	config, err := readWorkspaceConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	roundtrip, err := json.Marshal(config)
	if err != nil || !strings.Contains(string(roundtrip), "optional_policy_files") {
		t.Fatalf("config %s err=%v", roundtrip, err)
	}
}
