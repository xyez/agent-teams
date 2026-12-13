package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

type proxyTransport func(*http.Request) (*http.Response, error)

func (f proxyTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestProxyForwardsOpaqueCatalogAndUnknownNewTool(t *testing.T) {
	tools := `[{"name":"brand_new_tool","description":"Hub-owned","inputSchema":{"type":"object","additionalProperties":false}}]`
	toolResult := `{"content":[{"type":"text","text":"opaque"}],"extra":{"preserved":true}}`
	s := server{config: Config{Socket: "/fixture", Workspace: 2, Role: 3, Generation: 4}, http: &http.Client{Transport: proxyTransport(func(r *http.Request) (*http.Response, error) {
		switch r.Method {
		case "GET":
			if r.URL.Path != "/v1/workspaces/2/mcp/tools" || r.URL.Query().Get("role_id") != "3" || r.URL.Query().Get("generation") != "4" {
				t.Fatal(r.URL)
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"version":"opaque-v1","tools":` + tools + `}`))}, nil
		case "POST":
			if r.URL.Path != "/v1/workspaces/2/mcp/call" {
				t.Fatal(r.URL)
			}
			var body struct {
				Role, Generation int64
				Name             string
				Arguments        json.RawMessage
			}
			var raw map[string]json.RawMessage
			if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
				t.Fatal(err)
			}
			_ = json.Unmarshal(raw["role_id"], &body.Role)
			_ = json.Unmarshal(raw["generation"], &body.Generation)
			_ = json.Unmarshal(raw["name"], &body.Name)
			body.Arguments = raw["arguments"]
			if body.Role != 3 || body.Generation != 4 || body.Name != "brand_new_tool" || string(body.Arguments) != `{"novel":{"keep":true}}` {
				t.Fatalf("forwarded %+v", body)
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(toolResult))}, nil
		}
		t.Fatal(r.Method)
		return nil, nil
	})}}
	list, _ := s.handle(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	encoded, _ := json.Marshal(list.Result)
	if list.Error != nil || string(encoded) != `{"tools":`+tools+`}` {
		t.Fatalf("catalog lost opacity: %+v %s", list.Error, encoded)
	}
	called, _ := s.handle(context.Background(), []byte(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"brand_new_tool","arguments":{"novel":{"keep":true}}}}`))
	encoded, _ = json.Marshal(called.Result)
	if called.Error != nil || string(encoded) != toolResult {
		t.Fatalf("tool result lost opacity: %+v %s", called.Error, encoded)
	}
}

func TestProxyPreservesErrorsWithoutRetry(t *testing.T) {
	for _, tc := range []struct {
		name, body   string
		status, want int
		err          error
	}{
		{name: "conflict", status: 409, body: `{"error":"stale generation"}`, want: 409},
		{name: "bad tool response", status: 201, body: "not-json", want: 502},
		{name: "transport", err: io.ErrUnexpectedEOF, want: 502},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			s := server{http: &http.Client{Transport: proxyTransport(func(*http.Request) (*http.Response, error) {
				calls++
				if tc.err != nil {
					return nil, tc.err
				}
				return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})}}
			result := s.call(context.Background(), "opaque", json.RawMessage(`{}`))
			var value struct {
				IsError bool
				Content []struct{ Text string }
			}
			if err := json.Unmarshal(result, &value); err != nil {
				t.Fatal(err)
			}
			if calls != 1 || !value.IsError || !strings.Contains(value.Content[0].Text, fmt.Sprintf(`"status":%d`, tc.want)) {
				t.Fatalf("calls=%d result=%s", calls, result)
			}
		})
	}
}

func TestProxyToolsListReportsHubFailure(t *testing.T) {
	s := server{config: Config{Socket: "/hub"}, http: &http.Client{Transport: proxyTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 409, Body: io.NopCloser(strings.NewReader(`{"error":"stale instance"}`))}, nil
	})}}
	got, _ := s.handle(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	if got.Error == nil || !strings.Contains(got.Error.Message, "stale instance") {
		t.Fatal(got)
	}
}
