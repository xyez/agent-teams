package mcp

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"sync/atomic"
	"testing"
)

func TestDynamicMCPDiscoversAdoptionWithoutRestart(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "hub.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	h := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/workspaces/1/mcp/tools":
			_, _ = io.WriteString(w, `{"version":"fixture-v1","tools":[{"name":"opaque"}]}`)
		case "/v1/workspaces/1/events/subscribe":
			w.Header().Set("Content-Type", "text/event-stream")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		default:
			t.Errorf("unexpected proxy query: %s", r.URL)
		}
	})}
	go h.Serve(listener)
	defer h.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	input, send := io.Pipe()
	defer send.Close()
	out, output := io.Pipe()
	defer out.Close()
	var bound atomic.Bool
	done := make(chan error, 1)
	go func() {
		defer output.Close()
		done <- ServeDynamic(ctx, input, output, func(context.Context) (Config, error) {
			if !bound.Load() {
				return Config{}, nil
			}
			return Config{Socket: socket, Workspace: 1, Role: 2, Generation: 3}, nil
		})
	}()
	dec := json.NewDecoder(out)
	exchange := func(data string) map[string]json.RawMessage {
		t.Helper()
		if _, err := io.WriteString(send, data+"\n"); err != nil {
			t.Fatal(err)
		}
		var frame map[string]json.RawMessage
		if err := dec.Decode(&frame); err != nil {
			t.Fatal(err)
		}
		return frame
	}
	_ = exchange(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`)
	if _, err := io.WriteString(send, "{\"jsonrpc\":\"2.0\",\"method\":\"notifications/initialized\"}\n"); err != nil {
		t.Fatal(err)
	}
	list := exchange(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	if string(list["result"]) != `{"tools":[]}` {
		t.Fatalf("ordinary native session gained tools: %s", list["result"])
	}
	bound.Store(true)
	notification := exchange(`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`)
	if string(notification["method"]) != `"notifications/tools/list_changed"` {
		t.Fatalf("missing adoption notification: %v", notification)
	}
	var response struct {
		Result struct {
			Tools []json.RawMessage
		}
	}
	if err := dec.Decode(&response); err != nil || len(response.Result.Tools) != 1 {
		t.Fatalf("adopted MCP tool list missing: %v, %v", response, err)
	}
	bound.Store(false)
	notification = exchange(`{"jsonrpc":"2.0","id":4,"method":"tools/list"}`)
	if string(notification["method"]) != `"notifications/tools/list_changed"` {
		t.Fatalf("missing detach notification: %v", notification)
	}
	if err := dec.Decode(&response); err != nil || len(response.Result.Tools) != 0 {
		t.Fatalf("detached proxy retained tools: %+v %v", response, err)
	}
	_ = send.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
